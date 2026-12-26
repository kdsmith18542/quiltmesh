package transfer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/plan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

type Config struct {
	Entries     []catalog.Entry
	Store       *store.Store
	TrackerURLs []string
	SidecarPath string
	UplinkMbps  float64
	// DownlinkMbps is the assumed/measured downlink capacity used for the
	// P2P fetch download cap (pct% of this, default 20 Mbit/s).
	DownlinkMbps float64
	RelayURLs    []string
	// P2PPort is the stable UDP port used for seeding endpoints; 0 picks a
	// random port per sidecar process.
	P2PPort int
	// NodeKey signs tracker announcements; if empty a process-ephemeral key
	// is generated (main passes the persistent identity key).
	NodeKey ed25519.PrivateKey
	// OnBattery, OnIdle, OnMetered and OnForeground are optional test hooks;
	// defaults use the OS (foreground defaults to false unless GuardState is set).
	OnBattery    func() bool
	OnIdle       func() bool
	OnMetered    func() bool
	OnForeground func() bool
	// GuardState, when set, supplies rich fail-closed guard inputs (idle
	// known/seconds, power known, battery, metered, foreground) from the
	// supervisor/hardware trackers. It takes precedence over the bool hooks.
	GuardState func() governor.GuardState
	// Governor is the authoritative controller (external watchdog client in
	// production, or an in-process governor in tests). When nil, transfer
	// creates an embedded governor from the store envelope for compatibility.
	Governor governor.Controller
	Logf     func(format string, args ...any)
	// Now and UploadCapBytes are optional test hooks; production uses
	// time.Now and store.MonthlyUploadLimitBytes (50 GiB per UTC month).
	Now            func() time.Time
	UploadCapBytes uint64
	// Reciprocity is the local metadata-only pairwise ledger used to give
	// peer priority/tit-for-tat weights in the transfer scheduler.
	Reciprocity *reciprocity.Ledger
	// PlanFor supplies optional compiler/session tile priority plans keyed by
	// manifest digest (SPEC §7). Nil or empty specs use manifest defaults.
	PlanFor func(manDigest string) plan.Spec
	// Activity is the optional metadata-only local activity log.
	Activity *activity.Log
	// Cache is the donor-managed verified cache used to seed opted-in cached
	// model files when Shared mode + seeding + storage cache are enabled.
	Cache *cache.Manager
	// OperatorTrust optionally supplies a valid role certificate for tracker
	// seeding announces; certificate and announce-bound possession proof are
	// included only when the cert matches this daemon's node key.
	OperatorTrust *rolecert.RouteVerifier
}

type seedState struct {
	seedIDs      []uint64
	ticket       json.RawMessage
	digest       string
	nextAnnounce map[int]time.Time
	pending      bool
}

type Service struct {
	entries       map[string]catalog.Entry
	store         *store.Store
	sidecar       *sidecar
	path          string
	trackers      []*tracker.Client
	uplink        float64
	downlink      float64
	p2pPort       int
	onBattery     func() bool
	userIdle      func() bool
	userMetered   func() bool
	onForeground  func() bool
	guardState    func() governor.GuardState
	nodeKey       ed25519.PrivateKey
	logf          func(format string, args ...any)
	now           func() time.Time
	gov           governor.Controller
	reciprocity   *reciprocity.Ledger
	planFor       func(manDigest string) plan.Spec
	activity      *activity.Log
	cache         *cache.Manager
	operatorTrust *rolecert.RouteVerifier

	mu                sync.Mutex
	settings          store.DonationSettings
	leaseID           string
	seeds             map[string]*seedState
	closed            bool
	reseedAttempt     int
	uploadMonth       string
	uploadBytes       uint64
	uploadCapBytes    uint64
	uploadCapFallback uint64
	quotaNotified     bool
	guardPaused       bool
	stopWatch         chan struct{}
	stopWatchOnce     sync.Once
	downloadBytes     atomic.Uint64
	lastAnnounceAt    time.Time
	lastAnnounceErr   string
	lastSeedErr       string
}

func findSidecar(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if env := os.Getenv("QUILTMESH_SIDECAR"); env != "" {
		return env
	}
	name := "qm-transfer"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

func New(cfg Config) *Service {
	logf := cfg.Logf
	if logf == nil {
		logf = log.Printf
	}
	u := cfg.UplinkMbps
	if u <= 0 {
		u = 20 // conservative default assumption until a real uplink measurement exists
	}
	d := cfg.DownlinkMbps
	if d <= 0 {
		d = 20 // conservative default assumption until a real downlink measurement exists
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	capBytes := cfg.UploadCapBytes
	if capBytes == 0 {
		capBytes = store.MonthlyUploadLimitBytes
	}
	if capBytes > governor.MaxMonthlyUploadBytes {
		capBytes = governor.MaxMonthlyUploadBytes
	}
	onBattery := cfg.OnBattery
	if onBattery == nil {
		onBattery = hardware.OnBattery
	}
	userIdle := cfg.OnIdle
	if userIdle == nil {
		userIdle = hardware.IsIdle
	}
	userMetered := cfg.OnMetered
	if userMetered == nil {
		userMetered = hardware.IsMetered
	}
	nodeKey := cfg.NodeKey
	if len(nodeKey) != ed25519.PrivateKeySize {
		_, generated, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(fmt.Sprintf("transfer: generate node key: %v", err))
		}
		nodeKey = generated
	}
	settings := store.DefaultDonation()
	if cfg.Store != nil {
		settings = cfg.Store.Donation()
	}
	s := &Service{
		entries:           map[string]catalog.Entry{},
		store:             cfg.Store,
		trackers:          nil,
		uplink:            u,
		downlink:          d,
		p2pPort:           cfg.P2PPort,
		onBattery:         onBattery,
		userIdle:          userIdle,
		userMetered:       userMetered,
		onForeground:      cfg.OnForeground,
		guardState:        cfg.GuardState,
		nodeKey:           nodeKey,
		logf:              logf,
		now:               now,
		reciprocity:       cfg.Reciprocity,
		planFor:           cfg.PlanFor,
		activity:          cfg.Activity,
		cache:             cfg.Cache,
		operatorTrust:     cfg.OperatorTrust,
		settings:          settings,
		seeds:             map[string]*seedState{},
		uploadCapBytes:    capBytes,
		uploadCapFallback: capBytes,
	}
	if cfg.Governor != nil {
		s.gov = cfg.Governor
		env := cfg.Governor.Envelope()
		paused := false
		if cfg.Store != nil {
			paused = cfg.Store.Donation().Paused
		}
		s.settings = store.DonationFromEnvelope(env, paused)
	} else {
		env := envelopeFromDonation(settings, capBytes)
		if cfg.Store != nil {
			env = cfg.Store.GovernorEnvelope()
		}
		gov, govErr := governor.New(env, now())
		if govErr != nil {
			logf("transfer: governor init failed, using Local default: %v", govErr)
			gov, _ = governor.New(governor.DefaultEnvelope(), now())
		}
		s.gov = gov
	}
	s.uploadCapBytes = effectiveUploadCapBytes(s.gov.Envelope(), capBytes)
	for _, e := range cfg.Entries {
		s.entries[e.ID] = e
	}
	for _, u := range cfg.TrackerURLs {
		if u != "" {
			s.trackers = append(s.trackers, tracker.NewClient(u, nil))
		}
	}
	s.path = findSidecar(cfg.SidecarPath)
	if s.path != "" {
		s.sidecar = newSidecar(s.path, cfg.RelayURLs)
		s.sidecar.setOnExit(s.handleSidecarExit)
		s.sidecar.setOnUpload(s.handleUploadBytes)
		s.sidecar.setOnDownload(s.handleDownloadBytes)
		s.sidecar.setOnExternal(s.handleExternalAddr)
	}
	if cfg.Store != nil {
		s.uploadMonth, s.uploadBytes = cfg.Store.UploadUsage(now())
	}
	if s.sidecar != nil {
		s.stopWatch = make(chan struct{})
		go s.watchUploadMonth()
	}
	return s
}

func (s *Service) Enabled() bool { return s != nil && s.sidecar != nil }
func (s *Service) SidecarPath() string {
	if s == nil {
		return ""
	}
	return s.path
}

// uploadRateMbit maps the user's upload percentage to the seeding cap:
// uploadCapPct percent of the assumed/measured uplink capacity (capped at
// the user's 10% ceiling). Real link measurement is a follow-up; the default
// assumption is conservative (20 Mbit/s uplink -> 2 Mbit/s at 10%).
func uploadRateMbit(pct int, uplink float64) float64 {
	return effectiveRateMbit(float64(pct), nil, uplink)
}

// effectiveRateMbit resolves the volunteer envelope's per-direction speed
// cap: an explicit Kbit/s override wins; otherwise pct% of the configured
// link capacity, clamped to the 10% volunteer hard ceiling.
func effectiveRateMbit(pct float64, kbpsOverride *int64, capacityMbit float64) float64 {
	return effectiveRateMbitFor(pct, kbpsOverride, capacityMbit, false)
}

func effectiveRateMbitFor(pct float64, kbpsOverride *int64, capacityMbit float64, operator bool) float64 {
	if kbpsOverride != nil && *kbpsOverride > 0 {
		return float64(*kbpsOverride) / 1000.0
	}
	if pct <= 0 || capacityMbit <= 0 {
		return 0
	}
	maxPct := governor.MaxDutyPct
	if operator {
		maxPct = governor.MaxOperatorDutyPct
	}
	if pct > maxPct {
		pct = maxPct
	}
	return capacityMbit * pct / 100.0
}

// effectiveUploadCapBytes resolves the monthly seeding cap from the
// authoritative envelope. Operator envelopes use their explicit value (0
// means unlimited); volunteer envelopes keep the 50 GiB default when unset.
func effectiveUploadCapBytes(env governor.Envelope, fallback uint64) uint64 {
	if env.Operator {
		return env.Resources.UploadBytesMonth
	}
	if env.Resources.UploadBytesMonth > 0 && env.Resources.UploadBytesMonth <= governor.MaxMonthlyUploadBytes {
		return env.Resources.UploadBytesMonth
	}
	if fallback > 0 && fallback <= governor.MaxMonthlyUploadBytes {
		return fallback
	}
	return store.MonthlyUploadLimitBytes
}

func (s *Service) uploadCapReachedLocked() bool {
	return s.uploadCapBytes > 0 && s.uploadBytes >= s.uploadCapBytes
}

func (s *Service) refreshUploadLocked(now time.Time) {
	month := store.MonthKey(now)
	if s.uploadMonth != month {
		s.uploadMonth = month
		s.uploadBytes = 0
		s.quotaNotified = false
	}
}

// envelopeFromDonation maps the persisted MVP donation settings onto the
// Phase 2 governor envelope. The daemon store remains the persisted source
// for these existing fields; additional per-resource envelope fields use the
// safe defaults until a governor-owned envelope store/UI lands.
func envelopeFromDonation(settings store.DonationSettings, uploadCapBytes uint64) governor.Envelope {
	return store.EnvelopeFromDonation(settings, uploadCapBytes)
}

func (s *Service) guardNow() governor.GuardState {
	if s.guardState != nil {
		return s.guardState()
	}
	guard := governor.GuardState{IdleKnown: true, PowerKnown: true}
	if s.onBattery != nil {
		guard.OnBattery = s.onBattery()
	}
	idle := true
	if s.userIdle != nil {
		idle = s.userIdle()
	}
	if idle {
		guard.IdleFor = hardware.IdleThreshold
	}
	if s.userMetered != nil {
		guard.Metered = s.userMetered()
	}
	if s.onForeground != nil {
		guard.Foreground = s.onForeground()
	}
	return guard
}

func (s *Service) shouldSeedLockedWithGuardLocked(guard governor.GuardState, now time.Time) bool {
	if s.gov == nil {
		return false
	}
	if !s.settings.Seeding || s.settings.Paused || s.settings.UploadCapPct <= 0 {
		return false
	}
	s.refreshUploadLocked(now)
	if s.uploadCapReachedLocked() {
		return false
	}
	if s.leaseID == "" {
		return false
	}
	ok, _ := s.gov.NetworkWorkAllowed(s.leaseID, guard, now)
	return ok
}

func (s *Service) shouldSeedLocked() bool {
	if s == nil || s.gov == nil {
		return false
	}
	return s.shouldSeedLockedWithGuardLocked(s.guardNow(), s.now())
}

func (s *Service) renewOrGrantLeaseLocked(now time.Time, active bool, guard governor.GuardState) bool {
	if s.gov == nil {
		return false
	}
	if err := s.gov.ReportGuards(guard); err != nil {
		s.logf("transfer: governor guard report failed: %v", err)
		s.revokeLeaseLocked()
		return false
	}
	if s.leaseID != "" {
		if _, err := s.gov.RenewLease(s.leaseID, now); err == nil {
			return true
		} else {
			s.logf("transfer: governor lease renewal failed: %v", err)
		}
		s.gov.RevokeLease(s.leaseID)
		s.leaseID = ""
		if active {
			// A lapsed lease stops the active donation immediately; the next
			// tick may grant a fresh lease after re-checking all gates.
			return false
		}
	}
	lease, err := s.gov.GrantLease(now)
	if err != nil {
		return false
	}
	s.leaseID = lease.ID
	return true
}

func (s *Service) revokeLeaseLocked() {
	if s.leaseID != "" && s.gov != nil {
		s.gov.RevokeLease(s.leaseID)
	}
	s.leaseID = ""
}

func (s *Service) pushSidecarRate(settings store.DonationSettings) {
	if s.sidecar == nil {
		return
	}
	upMbit := 0.0
	downMbit := 0.0
	if s.gov != nil {
		env := s.gov.Envelope()
		net := env.Resources.Network
		if env.Active() && net.Enabled {
			if settings.Seeding && !settings.Paused {
				upMbit = effectiveRateMbitFor(net.UpPct, net.UpKbpsOverride, s.uplink, env.Operator)
			}
			// Local downloads are never rate-limited by donation caps.
			if env.SharedMode {
				downMbit = effectiveRateMbitFor(net.DownPct, net.DownKbpsOverride, s.downlink, env.Operator)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := s.sidecar.SetRate(ctx, upMbit, downMbit)
	cancel()
	if err != nil {
		s.logf("transfer: set_rate failed: %v", err)
	}
}

// handleDownloadBytes accumulates peer-fetch bytes delivered by the sidecar
// for the live network meter.
func (s *Service) handleDownloadBytes(n uint64) {
	if s == nil || n == 0 {
		return
	}
	s.downloadBytes.Add(n)
}

// DownloadBytes returns peer-fetch bytes observed in this sidecar session.
func (s *Service) DownloadBytes() uint64 {
	if s == nil {
		return 0
	}
	return s.downloadBytes.Load()
}

// GovernorSnapshot returns metadata-only governor state for daemon status/UI.
func (s *Service) GovernorSnapshot(now time.Time) governor.GovernorSnapshot {
	if s == nil || s.gov == nil {
		return governor.GovernorSnapshot{}
	}
	return s.gov.Snapshot(now)
}

// recordActivity appends one metadata-only event; errors are content-free
// because event fields are fixed tokens/counts only.
func (s *Service) recordActivity(e activity.Event) {
	if s == nil || s.activity == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = s.now().UTC()
	}
	if err := s.activity.Add(e); err != nil && s.logf != nil {
		s.logf("transfer: activity log: %v", err)
	}
}

func manifestBytes(m *manifest.Manifest) uint64 {
	var total uint64
	for _, f := range m.Files {
		total += f.Size
	}
	return total
}

func (s *Service) sharedModeEnabled() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings.SharedMode
}

// sharingEnabled reports whether anything may be served: Shared mode or the
// separate switch for the user's own downloads (06 #47).
func (s *Service) sharingEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings.SharedMode || s.settings.Seeding
}

// handleUploadBytes accumulates seeding upload bytes reported by the
// sidecar, persists them, and stops all seeders at the monthly hard cap.
func (s *Service) handleUploadBytes(n uint64) {
	if s == nil || n == 0 {
		return
	}
	now := s.now()
	s.mu.Lock()
	s.refreshUploadLocked(now)
	if n > ^uint64(0)-s.uploadBytes {
		s.uploadBytes = ^uint64(0)
	} else {
		s.uploadBytes += n
	}
	reached := s.uploadCapReachedLocked() && !s.quotaNotified
	if reached {
		s.quotaNotified = true
	}
	s.mu.Unlock()

	if s.store != nil {
		total, err := s.store.AddUploadBytes(n, now)
		if err != nil {
			s.logf("transfer: persist upload usage: %v", err)
		} else {
			s.mu.Lock()
			if store.MonthKey(now) == s.uploadMonth && total > s.uploadBytes {
				s.uploadBytes = total
			}
			s.mu.Unlock()
		}
	}
	if reached {
		s.logf("transfer: monthly upload quota reached (%d GiB); pausing seeding", s.uploadCapBytes>>30)
		s.stopAllSeeds()
		s.recordActivity(activity.Event{
			Kind:    "seed",
			Outcome: "paused",
			Reason:  "monthly_quota",
			Bytes:   s.uploadCapBytes,
		})
	}
}

func (s *Service) watchUploadMonth() {
	// Poll at 500 ms so the 2 s governor lease is renewed well before expiry
	// and foreground/battery/metered preemption stops seeding promptly.
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopWatch:
			return
		case <-ticker.C:
			s.guardTick()
			// Tracker announces can block for up to 5 s each; run them off the
			// lease-renewal loop so the short governor lease stays fresh.
			go s.reannounceDue()
		}
	}
}

// checkUploadMonthRollover is kept as a direct entry point for tests.
func (s *Service) checkUploadMonthRollover() { s.guardTick() }

// guardTick enforces governor guards/leases, pauses and resumes seeding, and
// handles month-rollover resume.
func (s *Service) guardTick() {
	if s == nil || s.gov == nil {
		return
	}
	now := s.now()
	guard := s.guardNow()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	enabled := s.settings.SharedMode || s.settings.Seeding
	before := s.uploadMonth
	s.refreshUploadLocked(now)
	monthChanged := s.uploadMonth != before
	wasGuardPaused := s.guardPaused
	guardOK := false
	if enabled {
		guardOK, _ = s.gov.GuardsAllowed(guard)
	}
	paused := !enabled || !guardOK
	s.guardPaused = enabled && paused
	active := len(s.seeds) > 0
	if paused {
		s.revokeLeaseLocked()
		s.mu.Unlock()
		if active {
			pauseReason := "guard"
			switch {
			case !enabled:
				pauseReason = "shared_off"
				s.logf("transfer: Shared mode disabled; stopping seeding")
			case guard.Foreground:
				pauseReason = "foreground"
				s.logf("transfer: user foreground; pausing seeding")
			case guard.Metered:
				pauseReason = "metered"
				s.logf("transfer: metered connection; pausing seeding")
			case !guard.PowerKnown || guard.OnBattery:
				pauseReason = "battery"
				s.logf("transfer: on battery/unknown power; pausing seeding")
			case guard.IdleKnown && guard.IdleFor < time.Duration(s.gov.Envelope().Guards.IdleThresholdSec)*time.Second:
				pauseReason = "idle"
				s.logf("transfer: user active (idle-only); pausing seeding")
			default:
				s.logf("transfer: guard paused; stopping seeding")
			}
			s.recordActivity(activity.Event{Kind: "seed", Outcome: "paused", Reason: pauseReason})
			s.stopAllSeeds()
		}
		return
	}
	baseAllowed := s.settings.Seeding && !s.settings.Paused && s.settings.UploadCapPct > 0 &&
		!s.uploadCapReachedLocked()
	if !baseAllowed {
		s.revokeLeaseLocked()
		s.mu.Unlock()
		if active {
			s.stopAllSeeds()
		}
		return
	}
	leaseOK := s.renewOrGrantLeaseLocked(now, active, guard)
	should := leaseOK && s.shouldSeedLockedWithGuardLocked(guard, now)
	if !leaseOK || !should {
		denyReason := ""
		if leaseOK {
			if ok, reason := s.gov.NetworkWorkAllowed(s.leaseID, guard, now); !ok {
				denyReason = string(reason)
			}
		}
		s.revokeLeaseLocked()
		if active {
			s.guardPaused = true
		}
		s.mu.Unlock()
		if active {
			s.logf("transfer: governor lease/duty gate denied (lease_ok=%t reason=%q); stopping seeding", leaseOK, denyReason)
			s.stopAllSeeds()
		}
		return
	}
	s.mu.Unlock()
	if wasGuardPaused || monthChanged {
		resumeReason := "guard_restored"
		switch {
		case wasGuardPaused:
			s.logf("transfer: machine idle/on AC again; resuming seeding")
		case monthChanged:
			resumeReason = "month_rollover"
			s.logf("transfer: new upload quota month; resuming seeding")
		}
		s.recordActivity(activity.Event{Kind: "seed", Outcome: "resumed", Reason: resumeReason})
	}
	// Reconcile local models on every permitted tick, not only on a resume
	// edge: if a short governor lease lapsed between the tick's renew and
	// startMissingSeeds, the missing seeds must still be dispatched once the
	// next lease is granted.
	s.startMissingSeeds()
}

// canSeed enforces the redistribution license rule: v1 seeds only manifests
// whose license allows redistribution (SPEC §5 step 5, 06 #10).
func canSeed(e catalog.Entry) bool {
	return e.Manifest.License.Redistribute
}

// ApplySettings applies donation settings through the derived envelope helper
// (used by tests and compatibility paths). Production daemon updates pass the
// persisted authoritative envelope via ApplyGovernorEnvelope.
func (s *Service) ApplySettings(settings store.DonationSettings) {
	if s == nil {
		return
	}
	s.applySettingsWithEnvelope(settings, envelopeFromDonation(settings, s.uploadCapFallback))
}

// ApplyGovernorEnvelope applies an already-validated persisted envelope
// (lower-only UI or native-approved store update) together with its legacy
// settings projection. The store/API own validation; this method applies the
// policy and side effects (lease revocation, sidecar rate/stop/resume).
func (s *Service) ApplyGovernorEnvelope(env governor.Envelope, settings store.DonationSettings) {
	if s == nil {
		return
	}
	s.applySettingsWithEnvelope(settings, env)
}

func (s *Service) applySettingsWithEnvelope(settings store.DonationSettings, env governor.Envelope) {
	guard := s.guardNow()
	now := s.now()
	s.mu.Lock()
	s.settings = settings
	if err := s.gov.SyncEnvelope(env, now); err != nil {
		s.logf("transfer: governor envelope update failed: %v", err)
	}
	s.uploadCapBytes = effectiveUploadCapBytes(env, s.uploadCapFallback)
	enabled := settings.SharedMode || settings.Seeding
	guardOK := false
	if enabled {
		guardOK, _ = s.gov.GuardsAllowed(guard)
	}
	s.guardPaused = enabled && !guardOK
	s.refreshUploadLocked(now)
	if !enabled {
		s.revokeLeaseLocked()
		s.mu.Unlock()
		// Nothing shared: stop all Shared mode work and the sidecar
		// (seeding, P2P fetch, listeners and port mappings) immediately.
		// Do not start or talk to the sidecar in this state.
		s.stopAllSeeds()
		if s.sidecar != nil {
			s.sidecar.Stop()
		}
		return
	}
	baseAllowed := guardOK && settings.Seeding && !settings.Paused && settings.UploadCapPct > 0 &&
		!s.uploadCapReachedLocked()
	if !baseAllowed {
		s.revokeLeaseLocked()
		s.mu.Unlock()
		s.pushSidecarRate(settings)
		if s.sidecar != nil {
			s.stopAllSeeds()
		}
		return
	}
	if !s.renewOrGrantLeaseLocked(now, false, guard) {
		s.mu.Unlock()
		s.pushSidecarRate(settings)
		if s.sidecar != nil {
			s.stopAllSeeds()
		}
		return
	}
	should := s.shouldSeedLockedWithGuardLocked(guard, now)
	s.mu.Unlock()
	if !settings.StorageCache {
		s.stopCacheSeeds()
	}
	// Always push the current rate, even while a guard condition holds seeds
	// stopped: the rate persists in the sidecar and is restored when seeding
	// resumes (or if the sidecar restarts).
	s.pushSidecarRate(settings)
	if !should {
		if s.sidecar != nil {
			s.stopAllSeeds()
		}
		return
	}
	if s.sidecar != nil {
		s.startMissingSeeds()
	}
}

func (s *Service) startMissingSeeds() {
	if !s.sharingEnabled() {
		return
	}
	locals := s.store.LocalModels()
	for _, lm := range locals {
		e, ok := s.entries[lm.ID]
		if !ok {
			continue
		}
		if !canSeed(e) {
			s.logf("transfer: not seeding %s: license %q does not allow redistribution", lm.ID, e.Manifest.License.SPDX)
			continue
		}
		if !localModelExists(lm) {
			continue
		}
		if !fullFileSet(e, lm) {
			continue
		}
		s.mu.Lock()
		should := s.shouldSeedLocked()
		if !should {
			s.mu.Unlock()
			return
		}
		if _, exists := s.seeds[lm.ID]; exists {
			s.mu.Unlock()
			continue
		}
		st := &seedState{pending: true}
		s.seeds[lm.ID] = st
		s.mu.Unlock()
		go s.startSeed(e, lm, st)
	}
	s.startMissingCacheSeeds()
}

func (s *Service) startMissingCacheSeeds() {
	if s == nil || s.cache == nil {
		return
	}
	s.mu.Lock()
	allowed := s.settings.SharedMode && s.settings.Seeding && s.settings.StorageCache && !s.settings.Paused
	s.mu.Unlock()
	if !allowed {
		return
	}
	digests := map[string]catalog.Entry{}
	for _, e := range s.entries {
		if !canSeed(e) {
			continue
		}
		if digest, err := manifest.Digest(&e.Manifest); err == nil {
			digests[digest] = e
		}
	}
	for _, ce := range s.cache.List() {
		if ce.Manifest == "" {
			continue
		}
		e, ok := digests[ce.Manifest]
		if !ok {
			continue
		}
		entry, resolved, ok := s.cache.Resolve(ce.ID)
		if !ok {
			continue
		}
		key := "cache:" + entry.ID
		filesToSeed, ok := cacheSeedFiles(entry, resolved, &e.Manifest)
		if !ok {
			continue
		}
		s.mu.Lock()
		should := s.shouldSeedLocked()
		if !should {
			s.mu.Unlock()
			return
		}
		if _, exists := s.seeds[key]; exists {
			s.mu.Unlock()
			continue
		}
		st := &seedState{pending: true}
		s.seeds[key] = st
		s.mu.Unlock()
		go s.startCacheSeed(e, key, filesToSeed, st)
	}
}

func cacheSeedFiles(entry cache.Entry, resolved []cache.ResolvedFile, m *manifest.Manifest) ([]seedFile, bool) {
	// A cache entry may hold a full manifest or a verified donor slice subset
	// (for example one pipeline stage's graph/weight files). Every cached file
	// must match a manifest file by name/size/SHA-256; unknown or tampered
	// entries fail closed.
	if len(resolved) == 0 || len(entry.Files) != len(resolved) || len(resolved) > len(m.Files) {
		return nil, false
	}
	byName := map[string]cache.ResolvedFile{}
	for _, f := range resolved {
		if _, dup := byName[f.Name]; dup {
			return nil, false
		}
		byName[f.Name] = f
	}
	metaByName := map[string]cache.File{}
	for _, f := range entry.Files {
		if _, dup := metaByName[f.Name]; dup {
			return nil, false
		}
		metaByName[f.Name] = f
	}
	out := make([]seedFile, 0, len(resolved))
	matched := 0
	for i, mf := range m.Files {
		rf, ok := byName[mf.Path]
		if !ok {
			continue
		}
		ef, ok := metaByName[mf.Path]
		if !ok || ef.Size != mf.Size || ef.SHA256 != mf.SHA256 || rf.Size != mf.Size || rf.SHA256 != mf.SHA256 {
			return nil, false
		}
		matched++
		var tiles []manifest.Tile
		for _, t := range m.Tiles {
			if t.File == i {
				tiles = append(tiles, t)
			}
		}
		if len(tiles) > 0 {
			out = append(out, seedFile{path: rf.Path, tiles: tiles})
		}
	}
	if matched != len(resolved) || len(out) == 0 {
		return nil, false
	}
	return out, true
}

func (s *Service) stopCacheSeeds() {
	if s == nil {
		return
	}
	s.mu.Lock()
	var keys []string
	for key := range s.seeds {
		if strings.HasPrefix(key, "cache:") {
			keys = append(keys, key)
		}
	}
	states := map[string]*seedState{}
	for _, key := range keys {
		states[key] = s.seeds[key]
		delete(s.seeds, key)
	}
	s.mu.Unlock()
	for key, st := range states {
		s.stopSeedState(key, st)
	}
}

func localModelPaths(lm store.LocalModel) []string {
	if len(lm.Files) > 0 {
		out := make([]string, 0, len(lm.Files))
		for _, f := range lm.Files {
			if f.Path != "" {
				out = append(out, f.Path)
			}
		}
		return out
	}
	if lm.Path != "" {
		return []string{lm.Path}
	}
	return nil
}

// fullFileSet reports whether a local model holds the manifest's whole file
// set. Pipeline stage donors keep only their own slice files locally; a
// partial file set cannot be seeded as the full model.
func fullFileSet(e catalog.Entry, lm store.LocalModel) bool {
	if len(lm.Files) > 0 {
		return len(lm.Files) == len(e.Manifest.Files)
	}
	return len(e.Manifest.Files) == 1
}

func localModelExists(lm store.LocalModel) bool {
	paths := localModelPaths(lm)
	if len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}

type seedFile struct {
	path  string
	tiles []manifest.Tile
}

func seedFilesFor(lm store.LocalModel, m *manifest.Manifest) ([]seedFile, error) {
	if len(lm.Files) == 0 {
		if lm.Path == "" {
			return nil, errors.New("local model has no file")
		}
		return []seedFile{{path: lm.Path, tiles: m.Tiles}}, nil
	}
	if len(lm.Files) != len(m.Files) {
		return nil, fmt.Errorf("local model has %d files, manifest has %d", len(lm.Files), len(m.Files))
	}
	out := make([]seedFile, 0, len(lm.Files))
	for fi, lf := range lm.Files {
		var tiles []manifest.Tile
		for _, t := range m.Tiles {
			if t.File == fi {
				tiles = append(tiles, t)
			}
		}
		if len(tiles) > 0 {
			out = append(out, seedFile{path: lf.Path, tiles: tiles})
		}
	}
	if len(out) == 0 {
		return nil, errors.New("manifest has no tiles to seed")
	}
	return out, nil
}

func (s *Service) seedBind() string {
	if s.p2pPort <= 0 || s.p2pPort > 65535 {
		return ""
	}
	return fmt.Sprintf("0.0.0.0:%d", s.p2pPort)
}

func endpointIDFromNodeID(nodeID string) (string, error) {
	pub, err := identity.ParseNodeID(nodeID)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(pub), nil
}

// reciprocityPriorities projects the local ledger into sidecar scheduling
// scores: one 1 GiB-equivalent of decayed peer balance = one priority tier
// (the sidecar clamps the bonus at 3). Peers without credit stay at zero and
// retain fair-use service.
func (s *Service) reciprocityPriorities() map[string]float64 {
	out := map[string]float64{}
	if s == nil || s.reciprocity == nil {
		return out
	}
	for _, peer := range s.reciprocity.Peers(s.now()) {
		if peer.Balance <= 0 {
			continue
		}
		id, err := endpointIDFromNodeID(peer.NodeID)
		if err != nil {
			continue
		}
		out[id] = peer.Balance / float64(1<<30)
	}
	return out
}

func (s *Service) pushReciprocity(ctx context.Context) {
	if s == nil || s.sidecar == nil || s.reciprocity == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.sidecar.SetReciprocity(cctx, s.reciprocityPriorities()); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.logf("transfer: reciprocity sync: %v", err)
		}
	}
}

func (s *Service) startSeed(e catalog.Entry, lm store.LocalModel, st *seedState) {
	if !canSeed(e) {
		s.dropSeed(lm.ID, st)
		return
	}
	digest, err := manifest.Digest(&e.Manifest)
	if err != nil {
		s.dropSeed(lm.ID, st)
		s.logf("transfer: seed %s digest: %v", lm.ID, err)
		return
	}
	filesToSeed, err := seedFilesFor(lm, &e.Manifest)
	if err != nil {
		s.dropSeed(lm.ID, st)
		s.logf("transfer: seed %s files: %v", lm.ID, err)
		return
	}
	s.runSeed(e, lm.ID, digest, filesToSeed, st)
}

func (s *Service) startCacheSeed(e catalog.Entry, key string, filesToSeed []seedFile, st *seedState) {
	if !canSeed(e) {
		s.dropSeed(key, st)
		return
	}
	digest, err := manifest.Digest(&e.Manifest)
	if err != nil {
		s.dropSeed(key, st)
		s.logf("transfer: seed %s digest: %v", key, err)
		return
	}
	s.runSeed(e, key, digest, filesToSeed, st)
}

func (s *Service) runSeed(e catalog.Entry, modelID, digest string, filesToSeed []seedFile, st *seedState) {
	if !canSeed(e) {
		s.dropSeed(modelID, st)
		return
	}
	s.pushReciprocity(context.Background())
	var seedIDs []uint64
	var ticket json.RawMessage
	stopStarted := func() {
		for _, id := range seedIDs {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.sidecar.StopSeed(ctx, id)
			cancel()
		}
	}
	for _, sf := range filesToSeed {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
		seed, err := s.sidecar.Seed(ctx, sf.path, sf.tiles, digest, s.seedBind())
		cancel()
		if err != nil {
			stopStarted()
			s.dropSeed(modelID, st)
			s.logf("transfer: seed %s failed: %v", modelID, err)
			s.mu.Lock()
			s.lastSeedErr = statusError(err)
			s.mu.Unlock()
			return
		}
		if len(ticket) == 0 {
			ticket = seed.Ticket
		}
		seedIDs = append(seedIDs, seed.SeedID)
	}
	s.mu.Lock()
	current, ok := s.seeds[modelID]
	should := s.shouldSeedLocked()
	if !ok || current != st || !should {
		s.mu.Unlock()
		stopStarted()
		return
	}
	st.pending = false
	st.seedIDs = seedIDs
	st.ticket = append(json.RawMessage(nil), ticket...)
	st.digest = digest
	s.reseedAttempt = 0
	s.lastSeedErr = ""
	s.mu.Unlock()

	s.announceSeed(modelID, st)
	s.logf("transfer: seeding %s (%d file(s), %d seeder(s))", modelID, len(filesToSeed), len(seedIDs))
	s.recordActivity(activity.Event{
		Kind:     "seed",
		Outcome:  "started",
		Manifest: digest,
		Bytes:    manifestBytes(&e.Manifest),
		Tiles:    uint64(len(e.Manifest.Tiles)),
	})
}

func (s *Service) dropSeed(modelID string, st *seedState) {
	s.mu.Lock()
	if cur, ok := s.seeds[modelID]; ok && cur == st {
		delete(s.seeds, modelID)
	}
	s.mu.Unlock()
}

const defaultTrackerAnnounceInterval = 30 * time.Minute

func trackerAnnounceInterval(seconds int) time.Duration {
	if seconds > 0 {
		if d := time.Duration(seconds) * time.Second; d > 0 {
			return d
		}
	}
	return defaultTrackerAnnounceInterval
}

// announceTracker signs and sends one announce, returning the interval the
// tracker asked clients to use before the next one.
func (s *Service) announceTracker(ctx context.Context, tr *tracker.Client, modelID, digest string, ticket json.RawMessage) (time.Duration, error) {
	now := s.now()
	ann := tracker.AnnounceRequest{
		Man:    digest,
		Have:   "all",
		Ticket: withExternalAddr(ticket, s.sidecar.externalAddr()),
	}
	if s.operatorTrust != nil && len(s.nodeKey) == ed25519.PrivateKeySize {
		if certEnv := s.operatorTrust.CertificateEnvelope(); certEnv != nil {
			nodeID := identity.NodeID(s.nodeKey.Public().(ed25519.PublicKey))
			if verified := s.operatorTrust.Verified(now); verified != nil && verified.NodeKeyID() == nodeID {
				if raw, err := json.Marshal(certEnv); err == nil {
					ann.OperatorCert = base64.StdEncoding.EncodeToString(raw)
				}
			}
		}
	}
	req, err := tracker.SignAnnounce(ann, s.nodeKey, now)
	if err != nil {
		return defaultTrackerAnnounceInterval, fmt.Errorf("tracker announce %s: sign: %w", modelID, err)
	}
	resp, err := tr.Announce(ctx, req)
	if err != nil {
		return defaultTrackerAnnounceInterval, fmt.Errorf("tracker announce %s: %w", modelID, err)
	}
	return trackerAnnounceInterval(resp.Interval), nil
}

func (s *Service) announceSeed(modelID string, st *seedState) {
	s.mu.Lock()
	digest := st.digest
	ticket := append(json.RawMessage(nil), st.ticket...)
	s.mu.Unlock()
	for i, tr := range s.trackers {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		interval, err := s.announceTracker(ctx, tr, modelID, digest, ticket)
		cancel()
		if err != nil {
			s.logf("transfer: %v", err)
		}
		s.mu.Lock()
		s.recordAnnounceLocked(err)
		if cur, ok := s.seeds[modelID]; ok && cur == st && !cur.pending {
			if cur.nextAnnounce == nil {
				cur.nextAnnounce = map[int]time.Time{}
			}
			cur.nextAnnounce[i] = s.now().Add(interval)
		}
		s.mu.Unlock()
	}
}

// reannounceDue refreshes tracker announces for active seeds at each
// tracker's returned interval (default 30 min). It is called from the
// maintenance loop and directly by tests.
func (s *Service) reannounceDue() {
	if s == nil || len(s.trackers) == 0 {
		return
	}
	type dueAnnounce struct {
		modelID string
		index   int
		client  *tracker.Client
		state   *seedState
		digest  string
		ticket  json.RawMessage
	}
	now := s.now()
	var due []dueAnnounce
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	for modelID, st := range s.seeds {
		if st == nil || st.pending || len(st.ticket) == 0 || len(st.nextAnnounce) == 0 {
			continue
		}
		for i, at := range st.nextAnnounce {
			if i < 0 || i >= len(s.trackers) || at.IsZero() || now.Before(at) {
				continue
			}
			// Hold off another tick while this announce is in flight.
			st.nextAnnounce[i] = now.Add(defaultTrackerAnnounceInterval)
			due = append(due, dueAnnounce{
				modelID: modelID,
				index:   i,
				client:  s.trackers[i],
				state:   st,
				digest:  st.digest,
				ticket:  append(json.RawMessage(nil), st.ticket...),
			})
		}
	}
	s.mu.Unlock()
	for _, item := range due {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		interval, err := s.announceTracker(ctx, item.client, item.modelID, item.digest, item.ticket)
		cancel()
		if err != nil {
			s.logf("transfer: %v", err)
		}
		s.mu.Lock()
		s.recordAnnounceLocked(err)
		if cur, ok := s.seeds[item.modelID]; ok && cur == item.state && !cur.pending {
			if cur.nextAnnounce == nil {
				cur.nextAnnounce = map[int]time.Time{}
			}
			cur.nextAnnounce[item.index] = s.now().Add(interval)
		}
		s.mu.Unlock()
	}
}

func (s *Service) stopAllSeeds() {
	s.mu.Lock()
	seeds := s.seeds
	s.seeds = map[string]*seedState{}
	s.mu.Unlock()
	for id, st := range seeds {
		s.stopSeedState(id, st)
	}
}

func (s *Service) stopSeedState(modelID string, st *seedState) {
	if st == nil || st.pending || len(st.seedIDs) == 0 || s.sidecar == nil {
		return
	}
	for _, id := range st.seedIDs {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = s.sidecar.StopSeed(ctx, id)
		cancel()
	}
	if st.digest != "" {
		s.recordActivity(activity.Event{Kind: "seed", Outcome: "stopped", Manifest: st.digest})
	}
}

// handleSidecarExit is called asynchronously when the supervised sidecar
// process exits without the service closing it. Seed handles from the dead
// process are gone, so drop their state and re-seed opted-in local models
// after a capped backoff to avoid tight crash loops.
func (s *Service) handleSidecarExit() {
	if s == nil || s.sidecar == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.seeds = map[string]*seedState{}
	should := s.shouldSeedLocked()
	if !should {
		s.mu.Unlock()
		return
	}
	attempt := s.reseedAttempt
	if attempt > 5 {
		attempt = 5
	}
	s.reseedAttempt++
	delay := time.Second << attempt
	s.mu.Unlock()
	s.logf("transfer: sidecar exited; reseeding opted-in models in %s", delay)
	time.AfterFunc(delay, s.reseedAfterCrash)
}

func (s *Service) reseedAfterCrash() {
	s.mu.Lock()
	closed := s.closed
	should := s.shouldSeedLocked()
	s.mu.Unlock()
	if closed || !should {
		return
	}
	s.startMissingSeeds()
}

// StopSeeding stops a single model's seeder.
func (s *Service) StopSeeding(modelID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	st := s.seeds[modelID]
	delete(s.seeds, modelID)
	s.mu.Unlock()
	s.stopSeedState(modelID, st)
}

// ModelDownloaded is called by the download manager after a model completes;
// it starts seeding if the user enabled it.
func (s *Service) ModelDownloaded(modelID string) {
	if s == nil || !s.Enabled() || !s.sharedModeEnabled() {
		return
	}
	s.mu.Lock()
	should := s.shouldSeedLocked()
	s.mu.Unlock()
	if should {
		go s.startMissingSeeds()
	}
}

// ModelRemoved is called before local files are deleted.
func (s *Service) ModelRemoved(modelID string) {
	s.StopSeeding(modelID)
}

// peerExchangeCap is SPEC §8's maximum number of peers returned by a peer
// exchange message.
const peerExchangeCap = 20

func mergePeerTickets(seen map[string]bool, peers *[]json.RawMessage, extra []json.RawMessage, limit int) {
	added := 0
	for _, ticket := range extra {
		if len(ticket) == 0 {
			continue
		}
		key := string(ticket)
		if seen[key] {
			continue
		}
		if added >= limit {
			return
		}
		seen[key] = true
		*peers = append(*peers, ticket)
		added++
	}
}

// lanDiscoverMs is how long to look for peers on the local network. A seeder
// answers the same question at most once a second, so a look must outlast that
// and the question asked again after a second.
const lanDiscoverMs = 1500

// DiscoverPeers queries configured trackers, exchanges up to 20 known peer
// tickets through the sidecar, and falls back to LAN mDNS when neither finds
// a peer.
func (s *Service) DiscoverPeers(ctx context.Context, manDigest string) []json.RawMessage {
	if s == nil || !s.sharedModeEnabled() {
		return nil
	}
	seen := map[string]bool{}
	var peers []json.RawMessage
	for _, tr := range s.trackers {
		tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		resp, err := tr.Peers(tctx, manDigest)
		cancel()
		if err != nil {
			s.logf("transfer: tracker lookup: %v", err)
			continue
		}
		for _, p := range resp.Peers {
			if len(p.Ticket) == 0 {
				continue
			}
			key := string(p.Ticket)
			if !seen[key] {
				seen[key] = true
				peers = append(peers, p.Ticket)
			}
		}
	}
	if s.sidecar != nil {
		known := peers
		if len(known) > peerExchangeCap {
			known = known[:peerExchangeCap]
		}
		lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		exchanged, err := s.sidecar.Peers(lctx, manDigest, known)
		cancel()
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				s.logf("transfer: peer exchange: %v", err)
			}
		} else {
			mergePeerTickets(seen, &peers, exchanged, peerExchangeCap)
		}
	}
	if len(peers) == 0 && s.sidecar != nil {
		lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		lan, err := s.sidecar.Discover(lctx, manDigest, lanDiscoverMs)
		cancel()
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				s.logf("transfer: LAN discovery: %v", err)
			}
		}
		mergePeerTickets(seen, &peers, lan, peerExchangeCap)
		if len(lan) > 0 && len(peers) > 0 {
			known := peers
			if len(known) > peerExchangeCap {
				known = known[:peerExchangeCap]
			}
			lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, _ = s.sidecar.Peers(lctx, manDigest, known)
			cancel()
		}
	}
	return peers
}

// FetchTiles pulls the requested tiles from peers through the sidecar. The
// sidecar writes verified pieces straight into out and calls onTile when a
// tile is complete.
func (s *Service) FetchTiles(
	ctx context.Context,
	out, manDigest string,
	tiles []manifest.Tile,
	peers []json.RawMessage,
	onTile func(string) error,
	onProgress func(uint64),
) error {
	return s.FetchTilesShared(ctx, out, manDigest, tiles, peers, nil, onTile, onProgress)
}

// FetchTilesShared pulls the requested tiles from peers through the sidecar,
// optionally restricting shared tiles to one piece parity (0 = even pieces)
// so HTTPS workers can fetch the complementary pieces. The sidecar calls
// onTile when its selected piece subset for a tile completes.
func (s *Service) FetchTilesShared(
	ctx context.Context,
	out, manDigest string,
	tiles []manifest.Tile,
	peers []json.RawMessage,
	tileParity map[string]uint8,
	onTile func(string) error,
	onProgress func(uint64),
) error {
	if s == nil || s.sidecar == nil {
		return errors.New("transfer sidecar unavailable")
	}
	if !s.sharedModeEnabled() {
		return errors.New("Shared mode is disabled")
	}
	if len(peers) == 0 {
		return errors.New("no peers")
	}
	s.logf("transfer: fetching %d tiles from %d peer(s)", len(tiles), len(peers))
	started := s.now()
	s.recordActivity(activity.Event{
		Kind:     "fetch",
		Outcome:  "started",
		Manifest: manDigest,
		Tiles:    uint64(len(tiles)),
	})
	s.pushReciprocity(ctx)
	tilePlan := plan.Spec{}
	if s.planFor != nil {
		tilePlan = s.planFor(manDigest)
	}
	priorities := plan.Uint8(plan.Priorities(tiles, tilePlan))
	// Small pieces keep every peer busy (including on models with few tiles)
	// and shorten the tail when a peer is slow or drops.
	missing, err := s.sidecar.FetchWithParity(ctx, out, manDigest, tiles, priorities, peers, tileParity, 4, 256, s.seedBind(), onTile, onProgress)
	duration := s.now().Sub(started)
	if err != nil {
		s.logf("transfer: peer fetch ended: %v", err)
		s.recordActivity(activity.Event{
			Kind:       "fetch",
			Outcome:    "failed",
			Reason:     "peer_error",
			Manifest:   manDigest,
			Tiles:      uint64(len(tiles)),
			DurationMs: duration.Milliseconds(),
		})
		return err
	}
	if len(missing) > 0 {
		s.logf("transfer: peer fetch incomplete: %d tile(s) missing", len(missing))
		s.recordActivity(activity.Event{
			Kind:       "fetch",
			Outcome:    "incomplete",
			Reason:     "missing_tiles",
			Manifest:   manDigest,
			Tiles:      uint64(len(tiles)),
			DurationMs: duration.Milliseconds(),
		})
		return fmt.Errorf("%d tiles still missing via peers", len(missing))
	}
	s.recordActivity(activity.Event{
		Kind:       "fetch",
		Outcome:    "completed",
		Manifest:   manDigest,
		Tiles:      uint64(len(tiles)),
		DurationMs: duration.Milliseconds(),
	})
	return nil
}

// TileOutboard fetches a tile's Bao outboard proof from a peer through the
// sidecar so HTTPS range pieces can be verified against the signed tile id.
func (s *Service) TileOutboard(ctx context.Context, tileID string, peers []json.RawMessage) ([]byte, error) {
	if s == nil || s.sidecar == nil {
		return nil, errors.New("transfer sidecar unavailable")
	}
	if !s.sharedModeEnabled() {
		return nil, errors.New("Shared mode is disabled")
	}
	if len(peers) == 0 {
		return nil, errors.New("no peers")
	}
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.sidecar.Outboard(lctx, tileID, peers)
}

func (s *Service) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.revokeLeaseLocked()
	s.mu.Unlock()
	if s.gov != nil {
		s.gov.RevokeAllLeases()
	}
	if s.stopWatch != nil {
		s.stopWatchOnce.Do(func() { close(s.stopWatch) })
	}
	if s.sidecar != nil {
		s.stopAllSeeds()
		s.sidecar.Close()
	}
}
