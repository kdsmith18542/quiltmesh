package transfer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

type Config struct {
	Entries     []catalog.Entry
	Store       *store.Store
	TrackerURLs []string
	SidecarPath string
	UplinkMbps  float64
	RelayURLs   []string
	// P2PPort is the stable UDP port used for seeding endpoints; 0 picks a
	// random port per sidecar process.
	P2PPort int
	// NodeKey signs tracker announcements; if empty a process-ephemeral key
	// is generated (main passes the persistent identity key).
	NodeKey ed25519.PrivateKey
	// OnBattery, OnIdle and OnMetered are optional test hooks; defaults use the OS.
	OnBattery func() bool
	OnIdle    func() bool
	OnMetered func() bool
	Logf      func(format string, args ...any)
	// Now and UploadCapBytes are optional test hooks; production uses
	// time.Now and store.MonthlyUploadLimitBytes (50 GiB per UTC month).
	Now            func() time.Time
	UploadCapBytes uint64
}

type seedState struct {
	seedIDs []uint64
	ticket  json.RawMessage
	pending bool
}

type Service struct {
	entries     map[string]catalog.Entry
	store       *store.Store
	sidecar     *sidecar
	path        string
	trackers    []*tracker.Client
	uplink      float64
	p2pPort     int
	onBattery   func() bool
	userIdle    func() bool
	userMetered func() bool
	nodeKey     ed25519.PrivateKey
	logf        func(format string, args ...any)
	now         func() time.Time

	mu             sync.Mutex
	settings       store.DonationSettings
	seeds          map[string]*seedState
	closed         bool
	reseedAttempt  int
	uploadMonth    string
	uploadBytes    uint64
	uploadCapBytes uint64
	quotaNotified  bool
	guardPaused    bool
	stopWatch      chan struct{}
	stopWatchOnce  sync.Once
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
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	capBytes := cfg.UploadCapBytes
	if capBytes == 0 {
		capBytes = store.MonthlyUploadLimitBytes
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
	s := &Service{
		entries:        map[string]catalog.Entry{},
		store:          cfg.Store,
		trackers:       nil,
		uplink:         u,
		p2pPort:        cfg.P2PPort,
		onBattery:      onBattery,
		userIdle:       userIdle,
		userMetered:    userMetered,
		nodeKey:        nodeKey,
		logf:           logf,
		now:            now,
		seeds:          map[string]*seedState{},
		uploadCapBytes: capBytes,
	}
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
	}
	if cfg.Store != nil {
		s.settings = cfg.Store.Donation()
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
	if pct <= 0 || uplink <= 0 {
		return 0
	}
	if pct > 10 {
		pct = 10
	}
	return uplink * float64(pct) / 100.0
}

func (s *Service) refreshUploadLocked(now time.Time) {
	month := store.MonthKey(now)
	if s.uploadMonth != month {
		s.uploadMonth = month
		s.uploadBytes = 0
		s.quotaNotified = false
	}
}

func (s *Service) onBatteryNow() bool {
	return s.onBattery != nil && s.onBattery()
}

func (s *Service) idleNowLocked() bool {
	if !s.settings.IdleOnly || s.userIdle == nil {
		return true
	}
	return s.userIdle()
}

func (s *Service) meteredNow() bool {
	return s.userMetered != nil && s.userMetered()
}

func (s *Service) shouldSeedLocked() bool {
	return s.shouldSeedLockedWith(s.onBatteryNow(), s.idleNowLocked(), s.meteredNow())
}

func (s *Service) shouldSeedLockedWith(onBattery, idle, metered bool) bool {
	if !s.settings.SharedMode || !s.settings.Seeding || s.settings.Paused || s.settings.UploadCapPct <= 0 || onBattery || metered {
		return false
	}
	if s.settings.IdleOnly && !idle {
		return false
	}
	s.refreshUploadLocked(s.now())
	return s.uploadBytes < s.uploadCapBytes
}

func (s *Service) sharedModeEnabled() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings.SharedMode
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
	reached := s.uploadBytes >= s.uploadCapBytes && !s.quotaNotified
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
	}
}

func (s *Service) watchUploadMonth() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopWatch:
			return
		case <-ticker.C:
			s.guardTick()
		}
	}
}

// checkUploadMonthRollover is kept as a direct entry point for tests.
func (s *Service) checkUploadMonthRollover() { s.guardTick() }

// guardTick enforces battery and idle-only pauses and handles month-rollover
// resume.
func (s *Service) guardTick() {
	now := s.now()
	onBattery := s.onBatteryNow()
	metered := s.meteredNow()
	s.mu.Lock()
	shared := s.settings.SharedMode
	idleOnly := s.settings.IdleOnly
	s.mu.Unlock()
	idle := true
	if idleOnly && s.userIdle != nil {
		idle = s.userIdle()
	}
	s.mu.Lock()
	before := s.uploadMonth
	s.refreshUploadLocked(now)
	monthChanged := s.uploadMonth != before
	wasGuardPaused := s.guardPaused
	paused := !shared || onBattery || metered || (s.settings.IdleOnly && !idle)
	s.guardPaused = shared && paused
	active := len(s.seeds) > 0
	should := s.shouldSeedLockedWith(onBattery, idle, metered)
	s.mu.Unlock()
	if paused {
		if active {
			switch {
			case !shared:
				s.logf("transfer: Shared mode disabled; stopping seeding")
			case metered:
				s.logf("transfer: metered connection; pausing seeding")
			case onBattery:
				s.logf("transfer: on battery power; pausing seeding")
			default:
				s.logf("transfer: user active (idle-only); pausing seeding")
			}
			s.stopAllSeeds()
		}
		return
	}
	if should && (wasGuardPaused || monthChanged) {
		switch {
		case wasGuardPaused:
			s.logf("transfer: machine idle/on AC again; resuming seeding")
		case monthChanged:
			s.logf("transfer: new upload quota month; resuming seeding")
		}
		s.startMissingSeeds()
	}
}

// canSeed enforces the redistribution license rule: v1 seeds only manifests
// whose license allows redistribution (SPEC §5 step 5, 06 #10).
func canSeed(e catalog.Entry) bool {
	return e.Manifest.License.Redistribute
}

// ApplySettings starts/stops seeding and updates the upload cap according to
// the user's opt-in settings. It is safe to call at startup and on every PUT.
func (s *Service) ApplySettings(settings store.DonationSettings) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.settings = settings
	shared := settings.SharedMode
	onBattery := s.onBatteryNow()
	idle := s.idleNowLocked()
	metered := s.meteredNow()
	paused := shared && (onBattery || metered || (settings.IdleOnly && !idle))
	s.guardPaused = paused
	should := s.shouldSeedLockedWith(onBattery, idle, metered)
	s.mu.Unlock()
	if s.sidecar == nil {
		return
	}
	if !shared {
		// Local inference: stop all Shared mode work and the sidecar
		// (seeding, P2P fetch, listeners and port mappings) immediately.
		// Do not start or talk to the sidecar in this mode.
		s.stopAllSeeds()
		s.sidecar.Stop()
		return
	}
	// Always push the current rate, even while a guard condition holds seeds
	// stopped: the rate persists in the sidecar and is restored when seeding
	// resumes (or if the sidecar restarts). 0 when sharing is off/paused.
	ratePct := settings.UploadCapPct
	if !settings.Seeding || settings.Paused {
		ratePct = 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := s.sidecar.SetRate(ctx, uploadRateMbit(ratePct, s.uplink))
	cancel()
	if err != nil {
		s.logf("transfer: set_rate failed: %v", err)
	}
	if !should {
		s.stopAllSeeds()
		return
	}
	s.startMissingSeeds()
}

func (s *Service) startMissingSeeds() {
	if !s.sharedModeEnabled() {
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
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		seed, err := s.sidecar.Seed(ctx, sf.path, sf.tiles, digest, s.seedBind())
		cancel()
		if err != nil {
			stopStarted()
			s.dropSeed(lm.ID, st)
			s.logf("transfer: seed %s failed: %v", lm.ID, err)
			return
		}
		if len(ticket) == 0 {
			ticket = seed.Ticket
		}
		seedIDs = append(seedIDs, seed.SeedID)
	}
	s.mu.Lock()
	current, ok := s.seeds[lm.ID]
	should := s.shouldSeedLocked()
	if !ok || current != st || !should {
		s.mu.Unlock()
		stopStarted()
		return
	}
	st.pending = false
	st.seedIDs = seedIDs
	st.ticket = append(json.RawMessage(nil), ticket...)
	s.reseedAttempt = 0
	s.mu.Unlock()

	s.announceSeed(lm.ID, digest, ticket)
	s.logf("transfer: seeding %s (%d file(s), %d seeder(s))", lm.ID, len(filesToSeed), len(seedIDs))
}

func (s *Service) dropSeed(modelID string, st *seedState) {
	s.mu.Lock()
	if cur, ok := s.seeds[modelID]; ok && cur == st {
		delete(s.seeds, modelID)
	}
	s.mu.Unlock()
}

func (s *Service) announceSeed(modelID, digest string, ticket json.RawMessage) {
	for _, tr := range s.trackers {
		req, err := tracker.SignAnnounce(tracker.AnnounceRequest{
			Man:    digest,
			Have:   "all",
			Ticket: ticket,
		}, s.nodeKey, s.now())
		if err != nil {
			s.logf("transfer: tracker announce %s: sign: %v", modelID, err)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err = tr.Announce(ctx, req)
		cancel()
		if err != nil {
			s.logf("transfer: tracker announce %s: %v", modelID, err)
		}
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

// DiscoverPeers queries configured trackers and falls back to LAN mDNS through
// the sidecar when the tracker returns no peers.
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
	if len(peers) == 0 && s.sidecar != nil {
		lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		lan, err := s.sidecar.Discover(lctx, manDigest, 700)
		cancel()
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				s.logf("transfer: LAN discovery: %v", err)
			}
		}
		for _, ticket := range lan {
			key := string(ticket)
			if !seen[key] {
				seen[key] = true
				peers = append(peers, ticket)
			}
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
	// Small pieces keep every peer busy (including on models with few tiles)
	// and shorten the tail when a peer is slow or drops.
	missing, err := s.sidecar.Fetch(ctx, out, tiles, peers, 4, 256, s.seedBind(), onTile, onProgress)
	if err != nil {
		s.logf("transfer: peer fetch ended: %v", err)
		return err
	}
	if len(missing) > 0 {
		s.logf("transfer: peer fetch incomplete: %d tile(s) missing", len(missing))
		return fmt.Errorf("%d tiles still missing via peers", len(missing))
	}
	return nil
}

func (s *Service) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	if s.stopWatch != nil {
		s.stopWatchOnce.Do(func() { close(s.stopWatch) })
	}
	if s.sidecar != nil {
		s.stopAllSeeds()
		s.sidecar.Close()
	}
}
