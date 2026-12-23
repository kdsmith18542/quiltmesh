package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

const (
	sharedRouteTick    = 500 * time.Millisecond
	sharedRouteTTL     = 45 * time.Second
	sharedRouteRefresh = 15 * time.Second
	// sharedRouteLookup is how often a chain donor checks that it is listed.
	sharedRouteLookup = time.Minute

	routeStampFile    = "route-stamp"
	routeStampReserve = 60  // seconds stored ahead of the timestamp signed
	routeStampAhead   = 900 // seconds a last timestamp may be ahead of the clock
)

func randomDonorID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func randomDonorSessionID() (string, error) { return randomDonorID("session-") }

// randomDonorTicket returns a relay ticket for one session. The relay only
// matches the tickets of the two peers.
func randomDonorTicket() (string, error) { return randomDonorID("ticket-") }

// donorPhase is what a chain donor is doing. Only a ready one is listed.
type donorPhase int

const (
	phaseWaiting  donorPhase = iota // has no layers to serve
	phaseFetching                   // downloading or checking its layers
	phaseReady                      // waiting for a requester
	phaseServing                    // serving a reply
)

// donorState is a chain donor's phase and when a tracker last listed it. It
// outlives the donor's sessions.
type donorState struct {
	mu       sync.Mutex
	phase    donorPhase
	seen     time.Time
	lookedUp time.Time
}

func (s *donorState) set(p donorPhase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phase = p
}

func (s *donorState) get() donorPhase {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.phase
}

// lookupDue reports whether the donor may look itself up at now, and counts
// that as a lookup.
func (s *donorState) lookupDue(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lookedUp.IsZero() && !elapsed(s.lookedUp, now, sharedRouteLookup) {
		return false
	}
	s.lookedUp = now
	return true
}

func (s *donorState) setSeen(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = at
}

func (s *donorState) lastSeen() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen
}

// elapsed reports whether d has passed since then. A clock that went back
// counts as passed.
func elapsed(then, now time.Time, d time.Duration) bool {
	since := now.Sub(then)
	return since < 0 || since >= d
}

// routeStamps gives a chain donor's announcements and withdrawals their
// timestamps. The tracker refuses one that is not newer than the last, so they
// always increase, also across a restart and when the clock goes back.
type routeStamps struct {
	path string // where a reserved timestamp is kept; empty keeps none

	mu       sync.Mutex
	loaded   bool
	last     int64 // Unix seconds
	reserved int64 // stored in path; timestamps up to it need no write
}

func (s *routeStamps) next(now time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		s.last, s.loaded = s.load(), true
	}
	// Trackers refuse timestamps this far ahead, so none was accepted.
	if s.last > now.Unix()+routeStampAhead {
		s.last, s.reserved = 0, 0
	}
	s.last = max(now.Unix(), s.last+1)
	if s.last > s.reserved {
		s.reserved = s.last + routeStampReserve
		if s.path != "" && s.store(s.reserved) != nil {
			log.Printf("shared donor: the last route timestamp was not saved")
		}
	}
	return time.Unix(s.last, 0).UTC()
}

// load returns the stored timestamp, or 0 if there is no usable one.
func (s *routeStamps) load() int64 {
	if s.path == "" {
		return 0
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func (s *routeStamps) store(ts int64) error {
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(ts, 10)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// sharedRouteAnnouncer publishes signed metadata-only warm-route hints for a
// configured Shared donor while Shared mode and its resource are enabled. It
// withdraws the hint immediately when the donor session ends or Shared mode is
// disabled. No prompt/request content is ever included.
type sharedRouteAnnouncer struct {
	plan        *sharedDonorPlan
	gov         governor.Controller
	guards      func() governor.GuardState // needed by chain donors only
	nodeKey     ed25519.PrivateKey
	trackerURLs []string
	httpClient  *http.Client
	operator    *rolecert.RouteVerifier
	now         func() time.Time
	tick        time.Duration
	ttl         time.Duration
	refresh     time.Duration
}

// chain returns the plan's chain part, nil for other donors.
func (a *sharedRouteAnnouncer) chain() *chainPlan {
	if a == nil || a.plan == nil || a.plan.Mode != "chain" {
		return nil
	}
	return a.plan.Chain
}

// lastSeen is the last time a tracker listed this chain donor's own hint, zero
// if none has.
func (a *sharedRouteAnnouncer) lastSeen() time.Time {
	if c := a.chain(); c != nil {
		return c.state.lastSeen()
	}
	return time.Time{}
}

// signingTime is the timestamp to sign a message with at now.
func (a *sharedRouteAnnouncer) signingTime(now time.Time) time.Time {
	if c := a.chain(); c != nil {
		return c.stamps.next(now)
	}
	return now
}

// phase returns the donor's phase as far as listing goes: other donors are
// always ready, and a chain donor that a guard stops is waiting.
func (a *sharedRouteAnnouncer) phase() donorPhase {
	c := a.chain()
	if c == nil {
		return phaseReady
	}
	if a.guards == nil {
		return phaseWaiting
	}
	if ok, _ := a.gov.GuardsAllowed(a.guards()); !ok {
		return phaseWaiting
	}
	return c.state.get()
}

func (a *sharedRouteAnnouncer) clock() time.Time {
	if a != nil && a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
}

func (a *sharedRouteAnnouncer) routeTTL() time.Duration {
	if a.ttl > 0 {
		return a.ttl
	}
	return sharedRouteTTL
}

// sharedDonorMemoryAllowance is the memory a Shared donor may advertise and
// use on resource: the envelope limit, never more than 10% of this machine's
// own RAM/VRAM (25% on maintainer nodes, which are CPU-only).
func sharedDonorMemoryAllowance(env governor.Envelope, resource governor.ResourceKind) (uint64, bool) {
	if !env.SharedMode {
		return 0, false
	}
	switch resource {
	case governor.ResourceCPU:
		if !env.Resources.CPU.Enabled || !env.Resources.RAM.Enabled || env.Resources.RAM.MaxBytes == 0 {
			return 0, false
		}
	case governor.ResourceGPU:
		if !env.Resources.GPU.Enabled || env.Resources.GPU.VRAMBytes == 0 {
			return 0, false
		}
	default:
		return 0, false
	}
	ceiling := governor.MemoryCeiling(env, resource, governor.CurrentMachineMemory())
	if ceiling == 0 {
		return 0, false
	}
	return ceiling, true
}

// errWholeModelDonor is returned for a whole-model donor config on a
// volunteer node: volunteers donate only slices of a model, never a whole
// model (whole models run privately in Local mode).
var errWholeModelDonor = errors.New("volunteer Shared donors run model slices (pipeline stages) only; whole-model donating is limited to maintainer nodes")

// sharedDonorPlanAllowed reports whether plan may run under env: Shared mode
// and its resource are on, a whole-model plan is only on a maintainer node,
// and the plan's peak memory fits the memory allowance.
func sharedDonorPlanAllowed(env governor.Envelope, plan *sharedDonorPlan) bool {
	if plan == nil {
		return false
	}
	allowance, ok := sharedDonorMemoryAllowance(env, plan.Resource)
	if !ok {
		return false
	}
	if plan.Stage == "" && plan.Mode != "chain" && !env.Operator {
		return false
	}
	need := plan.peakMemoryBytes()
	return need > 0 && need <= allowance
}

func sharedDonorActive(env governor.Envelope, plan *sharedDonorPlan) bool {
	return sharedDonorPlanAllowed(env, plan)
}

func (a *sharedRouteAnnouncer) routeHint(env governor.Envelope, now time.Time) (tracker.RouteHint, bool) {
	if a == nil || a.plan == nil {
		return tracker.RouteHint{}, false
	}
	if !sharedDonorPlanAllowed(env, a.plan) {
		return tracker.RouteHint{}, false
	}
	memoryCap, ok := sharedDonorMemoryAllowance(env, a.plan.Resource)
	if !ok || a.plan.MaxContextTokens == 0 || a.plan.MaxBatchTokens == 0 {
		return tracker.RouteHint{}, false
	}
	capsClass := a.plan.capsClass()
	ctxMax := a.plan.MaxContextTokens
	if ctxMax > math.MaxUint32 {
		ctxMax = math.MaxUint32
	}
	expires := now.Add(a.routeTTL()).UnixMilli()
	maxBatch := a.plan.MaxBatchTokens
	if maxBatch > (1 << 20) {
		maxBatch = 1 << 20
	}
	hint := tracker.RouteHint{
		Manifest: a.plan.Manifest, Stage: a.plan.routeStage(),
		RelayURL: a.plan.RelayURL, RelayTicket: a.plan.RelayTicket, SessionID: a.plan.SessionID,
		CapsClass: capsClass, Loaded: true, MemoryBytes: memoryCap,
		ContextMax: uint32(ctxMax), MaxBatch: maxBatch,
		LeaseExpiresMs: expires, ExpiresAtMs: expires,
	}
	if c := a.chain(); c != nil {
		if c.HeldStart >= c.HeldEnd || c.HeldEnd > math.MaxUint32 {
			return tracker.RouteHint{}, false
		}
		hint.LayerStart, hint.LayerEnd = uint32(c.HeldStart), uint32(c.HeldEnd)
	}
	if len(a.nodeKey) == ed25519.PrivateKeySize {
		hint.DonorID = identity.NodeID(a.nodeKey.Public().(ed25519.PublicKey))
		if a.operator != nil {
			if certEnv := a.operator.CertificateEnvelope(); certEnv != nil {
				if verified := a.operator.Verified(now); verified != nil && verified.NodeKeyID() == hint.DonorID {
					if rawCert, err := json.Marshal(certEnv); err == nil {
						if sig, err := rolecert.SignPossession(a.nodeKey, tracker.RoutePossessionContext(hint)); err == nil {
							hint.OperatorCert = base64.StdEncoding.EncodeToString(rawCert)
							hint.OperatorPossession = base64.StdEncoding.EncodeToString(sig)
						}
					}
				}
			}
		}
	}
	return hint, true
}

// announce lists hint and reports whether any tracker accepted it.
func (a *sharedRouteAnnouncer) announce(ctx context.Context, hint tracker.RouteHint, now time.Time) bool {
	if a == nil || len(a.nodeKey) != ed25519.PrivateKeySize {
		return false
	}
	ts := a.signingTime(now)
	if ts.After(now) {
		// The hint must not have expired when it is signed.
		hint.ExpiresAtMs = ts.Add(a.routeTTL()).UnixMilli()
		hint.LeaseExpiresMs = hint.ExpiresAtMs
	}
	signed, err := tracker.SignRouteAnnounce(hint, a.nodeKey, ts)
	if err != nil {
		return false
	}
	accepted := false
	for _, raw := range a.trackerURLs {
		base := strings.TrimSpace(raw)
		if base == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := tracker.NewClient(base, a.httpClient).AnnounceRoute(callCtx, signed)
		cancel()
		accepted = accepted || err == nil
	}
	return accepted
}

// listedBy reports whether some tracker's own list holds hint: the same donor,
// run and session.
func (a *sharedRouteAnnouncer) listedBy(ctx context.Context, hint tracker.RouteHint) bool {
	for _, raw := range a.trackerURLs {
		base := strings.TrimSpace(raw)
		if base == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		got, err := tracker.NewClient(base, a.httpClient).Routes(callCtx, hint.Manifest, hint.Stage)
		cancel()
		if err != nil {
			continue
		}
		for _, r := range got.Routes {
			h := r.Hint
			if h.DonorID == hint.DonorID && h.Manifest == hint.Manifest && h.Stage == hint.Stage &&
				h.LayerStart == hint.LayerStart && h.LayerEnd == hint.LayerEnd && h.SessionID == hint.SessionID {
				return true
			}
		}
	}
	return false
}

// withdraw ends the listing. serving says that it ends because the donor serves
// a reply.
func (a *sharedRouteAnnouncer) withdraw(ctx context.Context, now time.Time, serving bool) {
	if a == nil || a.plan == nil || len(a.nodeKey) != ed25519.PrivateKeySize {
		return
	}
	sign := tracker.SignRouteWithdraw
	if serving {
		sign = tracker.SignRouteWithdrawServing
	}
	req, err := sign(a.plan.Manifest, a.plan.routeStage(), a.nodeKey, a.signingTime(now))
	if err != nil {
		return
	}
	for _, raw := range a.trackerURLs {
		base := strings.TrimSpace(raw)
		if base == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, _ = tracker.NewClient(base, a.httpClient).WithdrawRoute(callCtx, req)
		cancel()
	}
}

func (a *sharedRouteAnnouncer) run(ctx context.Context) {
	if a == nil || a.plan == nil || a.gov == nil || len(a.trackerURLs) == 0 {
		return
	}
	tick := a.tick
	if tick <= 0 {
		tick = sharedRouteTick
	}
	refresh := a.refresh
	if refresh <= 0 {
		refresh = sharedRouteRefresh
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	// known is what trackers were last told: nothing or a plain withdrawal
	// (phaseWaiting), an announcement (phaseReady) or a withdrawal to serve
	// (phaseServing).
	known := phaseWaiting
	var lastAnnounce time.Time
	withdraw := func(to donorPhase) {
		if known == phaseWaiting || known == to {
			return
		}
		wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		a.withdraw(wctx, a.clock(), to == phaseServing)
		cancel()
		known = to
		lastAnnounce = time.Time{}
	}
	// A donor that stops while serving withdraws again, so that trackers do not
	// go on counting it as busy.
	defer withdraw(phaseWaiting)
	for {
		now := a.clock()
		hint, active := a.routeHint(a.gov.Envelope(), now)
		phase := phaseWaiting
		if active {
			phase = a.phase()
		}
		switch phase {
		case phaseReady:
			if lastAnnounce.IsZero() || elapsed(lastAnnounce, now, refresh) {
				accepted := a.announce(ctx, hint, now)
				known = phaseReady
				lastAnnounce = now
				if c := a.chain(); c != nil && accepted && c.state.lookupDue(now) && a.listedBy(ctx, hint) {
					c.state.setSeen(now)
				}
			}
		case phaseServing:
			withdraw(phaseServing)
		default:
			withdraw(phaseWaiting)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
