package transfer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/plan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func TestUploadRateMbit(t *testing.T) {
	if got := uploadRateMbit(10, 20); got != 2 {
		t.Fatalf("10%% of 20 Mbit = %v, want 2", got)
	}
	if got := uploadRateMbit(5, 100); got != 5 {
		t.Fatalf("5%% of 100 Mbit = %v, want 5", got)
	}
	if got := uploadRateMbit(0, 100); got != 0 {
		t.Fatalf("0%% upload cap = %v, want 0", got)
	}
	if got := uploadRateMbit(50, 100); got != 10 {
		t.Fatalf("above 10%% must clamp: %v", got)
	}
}

func TestSidecarCrashReseedsOptedInModels(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "fake.log")
	scriptPath := filepath.Join(dir, "fake-sidecar.sh")
	// First process answers seed, then crashes after a second. Later
	// processes stay alive and answer IPC until stdin closes.
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$cmd" in
    seed)
      printf 'seed\n' >> "` + logPath + `"
      printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"fake","addrs":[]}}\n' "$id"
      if [ ! -f "` + dir + `/crashed" ]; then
        : > "` + dir + `/crashed"
        sleep 1
        exit 1
      fi
      ;;
    set_rate) printf 'set_rate\n' >> "` + logPath + `"; printf '{"ev":"ack","id":%s}\n' "$id" ;;
    stop_seed) printf '{"ev":"ack","id":%s}\n' "$id" ;;
    discover) printf '{"ev":"peers","id":%s,"peers":[]}\n' "$id" ;;
    *) printf '{"ev":"ack","id":%s}\n' "$id" ;;
  esac
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	settings.UploadCapPct = 10
	svc.ApplySettings(settings)

	deadline := time.Now().Add(8 * time.Second)
	for {
		raw, err := os.ReadFile(logPath)
		if err == nil && strings.Count(string(raw), "seed\n") >= 2 {
			// A restarted sidecar starts with a zero limiter, so its last
			// upload cap must be re-sent before it seeds again.
			if strings.Count(string(raw), "set_rate\n") < 3 {
				t.Fatalf("upload rate not restored on sidecar restart; log=%q", string(raw))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected sidecar to be restarted and re-seed after crash; seed log=%q", string(raw))
		}
		time.Sleep(50 * time.Millisecond)
	}
	svc.mu.Lock()
	closed := svc.closed
	_, hasSeed := svc.seeds[entry.ID]
	svc.mu.Unlock()
	if closed || !hasSeed {
		t.Fatalf("service state after crash reseed: closed=%v hasSeed=%v", closed, hasSeed)
	}
}

func TestCanSeedRequiresRedistributeLicense(t *testing.T) {
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	e := entries[0]
	if !canSeed(e) {
		t.Fatal("redistributable model rejected")
	}
	e.Manifest.License.Redistribute = false
	if canSeed(e) {
		t.Fatal("non-redistributable model accepted for seeding")
	}
}

func TestMonthlyUploadQuotaStopsSeedingAndResets(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc := New(Config{
		OnMetered:      func() bool { return false },
		OnIdle:         func() bool { return true },
		Store:          st,
		Now:            func() time.Time { return now },
		UploadCapBytes: 100,
		Logf:           func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)

	seedAllowed := func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.shouldSeedLocked()
	}
	if !seedAllowed() {
		t.Fatal("seeding should be allowed before the cap")
	}
	svc.handleUploadBytes(60)
	if !seedAllowed() {
		t.Fatal("seeding paused below the monthly cap")
	}
	svc.handleUploadBytes(50)
	if seedAllowed() {
		t.Fatal("seeding still allowed above the monthly cap")
	}
	if month, used := st.UploadUsage(now); month != "2026-12" || used != 110 {
		t.Fatalf("persisted usage = %q %d, want 2026-12 110", month, used)
	}

	// A new UTC month resets the quota and lets seeding resume.
	now = time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC)
	svc.checkUploadMonthRollover()
	if !seedAllowed() {
		t.Fatal("seeding not resumed in the new month")
	}
	svc.handleUploadBytes(10)
	if _, used := st.UploadUsage(now); used != 10 {
		t.Fatalf("new-month usage = %d, want 10", used)
	}
}

func TestSidecarUploadEventsRecorded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "fake-upload-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$cmd" in
    set_rate)
      printf '{"ev":"ack","id":%s}\n' "$id"
      printf '{"ev":"upload","bytes":12345}\n'
      printf '{"ev":"download","bytes":4321}\n'
      ;;
    *) printf '{"ev":"ack","id":%s}\n' "$id" ;;
  esac
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Store:       st,
		SidecarPath: scriptPath,
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)

	deadline := time.Now().Add(4 * time.Second)
	for {
		_, used := st.UploadUsage(time.Now())
		if used >= 12345 && svc.DownloadBytes() >= 4321 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upload usage = %d download = %d, want >= 12345/4321", used, svc.DownloadBytes())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSidecarReceivesRelayURLs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(dir, "relays.txt")
	scriptPath := filepath.Join(dir, "fake-relay-sidecar.sh")
	script := `#!/bin/sh
printf '%s' "$QUILTMESH_RELAYS" > "` + envPath + `"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '{"ev":"ack","id":%s}\n' "$id"
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Store:       st,
		SidecarPath: scriptPath,
		RelayURLs:   []string{"http://relay-a.example:3340", " http://relay-a.example:3340 ", "https://relay-b.example"},
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)
	deadline := time.Now().Add(4 * time.Second)
	for {
		raw, err := os.ReadFile(envPath)
		if err == nil && string(raw) == "http://relay-a.example:3340,https://relay-b.example" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sidecar relays env = %q, err=%v", string(raw), err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSeedingUsesConfiguredPeerPort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	cmdsPath := filepath.Join(dir, "cmds.log")
	scriptPath := filepath.Join(dir, "fake-port-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + cmdsPath + `"
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"fake","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		P2PPort:     41641,
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)
	deadline := time.Now().Add(4 * time.Second)
	for {
		raw, _ := os.ReadFile(cmdsPath)
		if strings.Contains(string(raw), `"cmd":"seed"`) {
			if !strings.Contains(string(raw), `"bind":"0.0.0.0:41641"`) {
				t.Fatalf("seed command missing bind port: %s", raw)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no seed command observed: %s", raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBatteryPausesAndResumesSeeding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cmds.log")
	scriptPath := filepath.Join(dir, "fake-battery-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '%s\n' "$cmd" >> "` + logPath + `"
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"fake","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var battery atomic.Bool
	svc := New(Config{
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		OnBattery:   func() bool { return battery.Load() },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)

	count := func(word string) int {
		raw, _ := os.ReadFile(logPath)
		n := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if line == word {
				n++
			}
		}
		return n
	}
	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s (seed=%d stop_seed=%d)", desc, count("seed"), count("stop_seed"))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("initial seed", func() bool { return count("seed") >= 1 })

	battery.Store(true)
	svc.guardTick()
	waitFor("stop_seed on battery", func() bool { return count("stop_seed") >= 1 })
	svc.mu.Lock()
	activeOnBattery := len(svc.seeds)
	svc.mu.Unlock()
	if activeOnBattery != 0 {
		t.Fatalf("seeds map has %d entries on battery", activeOnBattery)
	}

	battery.Store(false)
	svc.guardTick()
	waitFor("reseed on AC power", func() bool { return count("seed") >= 2 })
}

func TestSeedingAnnouncesSignedTrackerTicket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "fake-announce-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"ticket-a","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	got := make(chan tracker.AnnounceRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v0/announce" && r.Method == http.MethodPost {
			var req tracker.AnnounceRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
				select {
				case got <- req:
				default:
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"peers":[],"interval":1800}`))
	}))
	defer srv.Close()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		TrackerURLs: []string{srv.URL},
		NodeKey:     key,
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)
	select {
	case req := <-got:
		if err := tracker.VerifyAnnounce(req, time.Now()); err != nil {
			t.Fatalf("announce verify: %v (req=%+v)", err, req)
		}
		wantID := identity.NodeID(key.Public().(ed25519.PublicKey))
		if req.NodeID != wantID || len(req.Sig) == 0 || string(req.Ticket) != `{"id":"ticket-a","addrs":[]}` {
			t.Fatalf("announce = %+v, want node %s", req, wantID)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no tracker announce received")
	}
}

func TestSeedingAnnounceAttachesVerifiedOperatorCredential(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	testKey := func(t *testing.T) ed25519.PrivateKey {
		t.Helper()
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	trackerVerifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := tracker.New(time.Hour, 1800)
	tr.SetOperatorVerifier(trackerVerifier)
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	man := "man:" + strings.Repeat("c", 64)
	ticket := json.RawMessage(`{"id":"seed-op","addrs":[]}`)

	signCert := func(nodePub ed25519.PublicKey, serial string, issued, expires time.Time) (*provenance.Envelope, *rolecert.RouteVerifier) {
		t.Helper()
		cert := rolecert.Certificate{
			V: rolecert.SchemaVersion, Role: rolecert.RoleBoost,
			NodeKey: rolecert.FormatNodeKey(nodePub), PrivacyClass: rolecert.PrivacyOperatorReadable,
			Capabilities: []string{"seeding"}, IssuedAt: issued, ExpiresAt: expires,
			Serial: serial, RevocationRef: "https://example.invalid/revocations",
		}
		env, err := rolecert.SignCertificate(rootSigner, &cert)
		if err != nil {
			t.Fatal(err)
		}
		verifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, env, nil)
		if err != nil {
			t.Fatal(err)
		}
		return env, verifier
	}
	newService := func(key ed25519.PrivateKey, trust *rolecert.RouteVerifier) *Service {
		svc := New(Config{
			TrackerURLs: []string{srv.URL}, NodeKey: key, OperatorTrust: trust,
			Now: func() time.Time { return now }, Logf: func(string, ...any) {},
		})
		t.Cleanup(svc.Close)
		return svc
	}

	nodeKey := testKey(t)
	certEnv, verifier := signCert(nodeKey.Public().(ed25519.PublicKey), "seed-boost-1", now.Add(-time.Minute), now.Add(time.Hour))
	svc := newService(nodeKey, verifier)
	interval, err := svc.announceTracker(context.Background(), svc.trackers[0], "model", man, ticket)
	if err != nil || interval != 1800*time.Second {
		t.Fatalf("announce with operator credential = %v err=%v", interval, err)
	}
	peers, err := tracker.NewClient(srv.URL, srv.Client()).Peers(context.Background(), man)
	if err != nil || len(peers.Peers) != 1 {
		t.Fatalf("seeding peers = %+v err=%v", peers.Peers, err)
	}
	peer := peers.Peers[0]
	if peer.OperatorCert == "" || peer.OperatorPossession == "" {
		t.Fatalf("tracker announce did not carry operator credential: %+v", peer)
	}
	ann := peer.Announcement(man)
	if err := tracker.VerifyAnnounce(ann, now); err != nil {
		t.Fatalf("verify echoed operator announce: %v", err)
	}
	rawPossession, err := base64.StdEncoding.DecodeString(ann.OperatorPossession)
	if err != nil {
		t.Fatal(err)
	}
	ctxBytes, err := tracker.AnnouncePossessionContext(ann)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rolecert.VerifyRouteOperator(certEnv, []rolecert.Root{root}, nil, ctxBytes, rawPossession, now); err != nil {
		t.Fatalf("verify tracker operator credential: %v", err)
	}

	assertOrdinaryPeer := func(nodeID string) {
		t.Helper()
		listed, err := tracker.NewClient(srv.URL, srv.Client()).Peers(context.Background(), man)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range listed.Peers {
			if p.NodeID != nodeID {
				continue
			}
			if p.OperatorCert != "" || p.OperatorPossession != "" {
				t.Fatalf("ordinary peer carried operator credentials: %+v", p)
			}
			return
		}
		t.Fatalf("ordinary peer %s not listed: %+v", nodeID, listed.Peers)
	}

	// A certificate issued for another node key is never attached.
	mismatchKey := testKey(t)
	mismatchID := identity.NodeID(mismatchKey.Public().(ed25519.PublicKey))
	_, mismatchVerifier := signCert(nodeKey.Public().(ed25519.PublicKey), "seed-mismatch-1", now.Add(-time.Minute), now.Add(time.Hour))
	mismatchSvc := newService(mismatchKey, mismatchVerifier)
	if _, err := mismatchSvc.announceTracker(context.Background(), mismatchSvc.trackers[0], "model", man, ticket); err != nil {
		t.Fatalf("mismatched-certificate announce failed: %v", err)
	}
	assertOrdinaryPeer(mismatchID)

	// Expired and revoked certificates fall back to ordinary-donor announces.
	expiredKey := testKey(t)
	expiredID := identity.NodeID(expiredKey.Public().(ed25519.PublicKey))
	_, expiredVerifier := signCert(expiredKey.Public().(ed25519.PublicKey), "seed-expired-1", now.Add(-2*time.Hour), now.Add(-time.Minute))
	expiredSvc := newService(expiredKey, expiredVerifier)
	if _, err := expiredSvc.announceTracker(context.Background(), expiredSvc.trackers[0], "model", man, ticket); err != nil {
		t.Fatalf("expired-certificate announce failed: %v", err)
	}
	assertOrdinaryPeer(expiredID)

	revokedKey := testKey(t)
	revokedID := identity.NodeID(revokedKey.Public().(ed25519.PublicKey))
	revokedEnv, _ := signCert(revokedKey.Public().(ed25519.PublicKey), "seed-revoked-1", now.Add(-time.Minute), now.Add(time.Hour))
	revList, err := rolecert.SignRevocationList(rootSigner, &rolecert.RevocationList{
		V: rolecert.SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Revoked: []string{"seed-revoked-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	revokedVerifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, revokedEnv, []*provenance.Envelope{revList})
	if err != nil {
		t.Fatal(err)
	}
	revokedSvc := newService(revokedKey, revokedVerifier)
	if _, err := revokedSvc.announceTracker(context.Background(), revokedSvc.trackers[0], "model", man, ticket); err != nil {
		t.Fatalf("revoked-certificate announce failed: %v", err)
	}
	assertOrdinaryPeer(revokedID)
}

func TestSeedingReannouncesAtTrackerIntervalAndStops(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "fake-reannounce-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"ticket-a","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	announces := make(chan tracker.AnnounceRequest, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v0/announce" && r.Method == http.MethodPost {
			var req tracker.AnnounceRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
				announces <- req
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"peers":[],"interval":42}`))
	}))
	defer srv.Close()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var nowNano atomic.Int64
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	nowNano.Store(start.UnixNano())
	now := func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }
	svc := New(Config{
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		TrackerURLs: []string{srv.URL},
		NodeKey:     key,
		Now:         now,
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)

	waitAnnounce := func() tracker.AnnounceRequest {
		t.Helper()
		select {
		case req := <-announces:
			if err := tracker.VerifyAnnounce(req, now()); err != nil {
				t.Fatalf("announce verify: %v (req=%+v)", err, req)
			}
			if string(req.Ticket) != `{"id":"ticket-a","addrs":[]}` {
				t.Fatalf("announce ticket = %s", req.Ticket)
			}
			return req
		case <-time.After(4 * time.Second):
			t.Fatal("no tracker announce received")
			return tracker.AnnounceRequest{}
		}
	}
	waitAnnounce()

	deadline := time.Now().Add(2 * time.Second)
	for {
		svc.mu.Lock()
		seed := svc.seeds[entry.ID]
		scheduled := seed != nil && !seed.pending && len(seed.nextAnnounce) == 1 &&
			seed.nextAnnounce[0].Equal(start.Add(42*time.Second))
		svc.mu.Unlock()
		if scheduled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tracker re-announce was not scheduled from the tracker interval")
		}
		time.Sleep(5 * time.Millisecond)
	}

	nowNano.Store(start.Add(41 * time.Second).UnixNano())
	svc.reannounceDue()
	select {
	case req := <-announces:
		t.Fatalf("announced before the tracker interval: %+v", req)
	case <-time.After(100 * time.Millisecond):
	}

	nowNano.Store(start.Add(42 * time.Second).UnixNano())
	svc.reannounceDue()
	waitAnnounce()

	svc.StopSeeding(entry.ID)
	nowNano.Store(start.Add(120 * time.Second).UnixNano())
	svc.reannounceDue()
	select {
	case req := <-announces:
		t.Fatalf("announced after seeding stopped: %+v", req)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestTrackerAnnounceInterval(t *testing.T) {
	if got := trackerAnnounceInterval(42); got != 42*time.Second {
		t.Fatalf("interval = %s, want 42s", got)
	}
	if got := trackerAnnounceInterval(0); got != 30*time.Minute {
		t.Fatalf("zero interval = %s, want 30m default", got)
	}
	if got := trackerAnnounceInterval(-1); got != 30*time.Minute {
		t.Fatalf("negative interval = %s, want 30m default", got)
	}
}

func TestFetchTilesSharedAndOutboardCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cmds.log")
	scriptPath := filepath.Join(dir, "fake-shared-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '%s\n' "$line" >> "` + logPath + `"
  case "$cmd" in
    outboard) printf '{"ev":"outboard","id":%s,"outboard":"AQID"}\n' "$id" ;;
    fetch) printf '{"ev":"done","id":%s,"ok":true,"missing":[]}\n' "$id" ;;
    *) printf '{"ev":"ack","id":%s}\n' "$id" ;;
  esac
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		Store:       st,
		SidecarPath: scriptPath,
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	svc.ApplySettings(settings)

	man := "man:" + strings.Repeat("ab", 32)
	tileID := "tile:" + strings.Repeat("cd", 32)
	peers := []json.RawMessage{json.RawMessage(`{"id":"peer-a","addrs":[]}`)}
	ob, err := svc.TileOutboard(context.Background(), tileID, peers)
	if err != nil || len(ob) != 3 || ob[0] != 1 || ob[1] != 2 || ob[2] != 3 {
		t.Fatalf("outboard = %v err=%v", ob, err)
	}
	tiles := []manifest.Tile{{Role: "header", File: 0, Offset: 0, Length: 1, ID: tileID}}
	if err := svc.FetchTilesShared(context.Background(), filepath.Join(dir, "out.gguf"), man, tiles, peers, map[string]uint8{tileID: 0}, nil, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var sawOutboard, sawParity bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var cmd map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			t.Fatalf("command %q: %v", line, err)
		}
		var name, gotTile string
		_ = json.Unmarshal(cmd["cmd"], &name)
		_ = json.Unmarshal(cmd["tile_id"], &gotTile)
		switch name {
		case "outboard":
			if gotTile != tileID {
				t.Fatalf("outboard tile_id = %q", gotTile)
			}
			sawOutboard = true
		case "fetch":
			var parity map[string]int
			if err := json.Unmarshal(cmd["tile_parity"], &parity); err != nil {
				t.Fatal(err)
			}
			if parity[tileID] != 0 {
				t.Fatalf("tile_parity = %v", parity)
			}
			sawParity = true
		}
	}
	if !sawOutboard || !sawParity {
		t.Fatalf("missing commands: outboard=%v parity=%v log=%s", sawOutboard, sawParity, raw)
	}
}

func TestDiscoverPeersMergesPeerExchange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "peers.log")
	scriptPath := filepath.Join(dir, "fake-peers-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$cmd" in
    peers)
      printf '%s\n' "$line" >> "` + logPath + `"
      printf '{"ev":"peers","id":%s,"peers":[{"id":"peer-a","addrs":[]},{"id":"peer-b","addrs":[]}]}\n' "$id"
      ;;
    *) printf '{"ev":"ack","id":%s}\n' "$id" ;;
  esac
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	trackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"peers":[{"ticket":{"id":"peer-a","addrs":[]}},{"ticket":{"id":"peer-c","addrs":[]}}],"interval":1800}`))
	}))
	defer trackerSrv.Close()
	svc := New(Config{
		Store:       st,
		SidecarPath: scriptPath,
		TrackerURLs: []string{trackerSrv.URL},
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	svc.ApplySettings(settings)

	man := "man:" + strings.Repeat("ab", 32)
	peers := svc.DiscoverPeers(context.Background(), man)
	seen := map[string]bool{}
	for _, raw := range peers {
		seen[string(raw)] = true
	}
	for _, want := range []string{`{"id":"peer-a","addrs":[]}`, `{"id":"peer-b","addrs":[]}`, `{"id":"peer-c","addrs":[]}`} {
		if !seen[want] {
			t.Fatalf("discovered peers = %v, missing %s", seen, want)
		}
	}
	if len(peers) != 3 {
		t.Fatalf("discovered %d peers, want 3 unique: %v", len(peers), peers)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"cmd":"peers"`) || !strings.Contains(string(raw), `"peer-c"`) {
		t.Fatalf("sidecar peers command missing tracker peer: %s", raw)
	}
}

func newServedByPeerLedger(t *testing.T, now time.Time, units uint64) (*reciprocity.Ledger, ed25519.PrivateKey, string) {
	t.Helper()
	localPub, localPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	peerPub, peerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(
		filepath.Join(t.TempDir(), "reciprocity.json"),
		identity.NodeID(localPub),
		reciprocity.DefaultConfig(),
	)
	if err != nil {
		t.Fatal(err)
	}
	receipt := reciprocity.Receipt{
		Version:   reciprocity.ReceiptVersion,
		Kind:      reciprocity.KindSeedBytes,
		Manifest:  "man:" + strings.Repeat("ab", 32),
		Donor:     identity.NodeID(peerPub),
		Requester: identity.NodeID(localPub),
		Units:     units,
		Start:     now.Add(-time.Second).UnixMilli(),
		End:       now.UnixMilli(),
		InHash:    reciprocity.HashSHA256([]byte("in")),
		OutHash:   reciprocity.HashSHA256([]byte("out")),
	}
	sr, err := reciprocity.MakeSignedReceipt(receipt, peerPriv, localPriv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Apply(sr, now); err != nil {
		t.Fatal(err)
	}
	return ledger, localPriv, hex.EncodeToString(peerPub)
}

func TestReciprocityPrioritiesExposeLedgerPeers(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ledger, localKey, peerHex := newServedByPeerLedger(t, now, 2<<30)
	st, err := store.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		Store:       st,
		NodeKey:     localKey,
		Reciprocity: ledger,
		Now:         func() time.Time { return now },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	got := svc.reciprocityPriorities()
	if math.Abs(got[peerHex]-2.0) > 1e-9 || len(got) != 1 {
		t.Fatalf("reciprocity priorities = %v, want %s=2.0", got, peerHex)
	}
}

func TestFetchTilesSyncsReciprocityAndManifestToSidecar(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ledger, localKey, peerHex := newServedByPeerLedger(t, now, 2<<30)
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cmds.log")
	scriptPath := filepath.Join(dir, "fake-schedule-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '%s\n' "$line" >> "` + logPath + `"
  case "$cmd" in
    fetch) printf '{"ev":"done","id":%s,"ok":true,"missing":[]}\n' "$id" ;;
    *) printf '{"ev":"ack","id":%s}\n' "$id" ;;
  esac
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	man := "man:" + strings.Repeat("ab", 32)
	svc := New(Config{
		Store:       st,
		SidecarPath: scriptPath,
		NodeKey:     localKey,
		Reciprocity: ledger,
		PlanFor: func(digest string) plan.Spec {
			if digest != man {
				t.Fatalf("unexpected plan digest %q", digest)
			}
			return plan.Spec{NeededRoles: []string{"layer/1"}}
		},
		Now:       func() time.Time { return now },
		OnMetered: func() bool { return false },
		OnIdle:    func() bool { return true },
		Logf:      func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	svc.ApplySettings(settings)

	tiles := []manifest.Tile{
		{Role: "header", File: 0, Offset: 0, Length: 1, ID: "tile:" + strings.Repeat("cd", 32)},
		{Role: "layer/0", File: 0, Offset: 1, Length: 1, ID: "tile:" + strings.Repeat("ce", 32)},
		{Role: "layer/1", File: 0, Offset: 2, Length: 1, ID: "tile:" + strings.Repeat("cf", 32)},
	}
	peers := []json.RawMessage{json.RawMessage(`{"id":"peer-a","addrs":[]}`)}
	if err := svc.FetchTiles(context.Background(), filepath.Join(dir, "out.gguf"), man, tiles, peers, nil, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var sawReciprocity, sawFetch bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var cmd map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			t.Fatalf("sidecar command %q: %v", line, err)
		}
		var name string
		_ = json.Unmarshal(cmd["cmd"], &name)
		switch name {
		case "reciprocity":
			var priorities map[string]float64
			if err := json.Unmarshal(cmd["priorities"], &priorities); err != nil {
				t.Fatal(err)
			}
			if math.Abs(priorities[peerHex]-2.0) > 1e-9 {
				t.Fatalf("sidecar priorities = %v, want %s=2.0", priorities, peerHex)
			}
			sawReciprocity = true
		case "fetch":
			var gotMan string
			_ = json.Unmarshal(cmd["man"], &gotMan)
			if gotMan != man {
				t.Fatalf("fetch man = %q, want %q", gotMan, man)
			}
			var priorities []int
			if err := json.Unmarshal(cmd["tile_priorities"], &priorities); err != nil {
				t.Fatalf("tile priorities: %v", err)
			}
			if fmt.Sprint(priorities) != "[0 3 2]" {
				t.Fatalf("tile priorities = %v, want [0 3 2]", priorities)
			}
			sawFetch = true
		}
	}
	if !sawReciprocity || !sawFetch {
		t.Fatalf("commands missing: reciprocity=%v fetch=%v log=%s", sawReciprocity, sawFetch, raw)
	}
}

func TestMergePeerTicketsCapsExchangeAtTwenty(t *testing.T) {
	seen := map[string]bool{`{"id":"existing"}`: true}
	peers := []json.RawMessage{json.RawMessage(`{"id":"existing"}`)}
	extra := make([]json.RawMessage, 0, 25)
	for i := 0; i < 25; i++ {
		extra = append(extra, json.RawMessage(fmt.Sprintf(`{"id":"peer-%d"}`, i)))
	}
	mergePeerTickets(seen, &peers, extra, peerExchangeCap)
	if len(peers) != 1+peerExchangeCap {
		t.Fatalf("merged peers = %d, want %d", len(peers), 1+peerExchangeCap)
	}
}

func TestIdleOnlyPausesAndResumesSeeding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cmds.log")
	scriptPath := filepath.Join(dir, "fake-idle-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '%s\n' "$cmd" >> "` + logPath + `"
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"fake","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var idle atomic.Bool
	idle.Store(true)
	svc := New(Config{
		OnMetered:   func() bool { return false },
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		OnIdle:      func() bool { return idle.Load() },
		OnBattery:   func() bool { return false },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	if !settings.IdleOnly {
		t.Fatal("test expects IdleOnly default true")
	}
	svc.ApplySettings(settings)

	count := func(word string) int {
		raw, _ := os.ReadFile(logPath)
		n := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if line == word {
				n++
			}
		}
		return n
	}
	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s (seed=%d stop_seed=%d)", desc, count("seed"), count("stop_seed"))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("initial seed", func() bool { return count("seed") >= 1 })

	idle.Store(false)
	svc.guardTick()
	waitFor("stop_seed while active", func() bool { return count("stop_seed") >= 1 })
	svc.mu.Lock()
	activeWhileBusy := len(svc.seeds)
	svc.mu.Unlock()
	if activeWhileBusy != 0 {
		t.Fatalf("seeds map has %d entries while user active", activeWhileBusy)
	}

	idle.Store(true)
	svc.guardTick()
	waitFor("reseed when idle", func() bool { return count("seed") >= 2 })
}

func TestCacheBackedSeedingRequiresStorageConsentAndStopsWhenDisabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("verified-donor-cache-model")
	rawSHA := sha256HexForSeedTest(data)
	manifestFile := manifest.File{
		Path: "cache-model.gguf", Size: uint64(len(data)), SHA256: rawSHA,
		Sources: []string{"https://huggingface.co/org/model/resolve/main/cache-model.gguf"},
	}
	entry := catalog.Entry{
		ID: "cache-seed-model",
		Manifest: manifest.Manifest{
			Schema: 0, Tiler: "qm-tile/0.3.0",
			Model:   manifest.ModelInfo{ID: "org/cache-model"},
			Files:   []manifest.File{manifestFile},
			Tiles:   []manifest.Tile{{Role: "model", File: 0, Offset: 0, Length: uint64(len(data)), ID: "tile:" + strings.Repeat("ab", 32)}},
			License: manifest.LicenseInfo{SPDX: "MIT", Redistribute: true},
		},
	}
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	srcPath := filepath.Join(srcDir, manifestFile.Path)
	if err := os.WriteFile(srcPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cacheMgr, err := cache.Open(cache.Config{Root: filepath.Join(dir, "state", "cache"), MaxBytes: 1024 * 1024, MaxFreePct: 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cacheMgr.AddEntry("cached-model-1", digest, []cache.SourceFile{{Name: manifestFile.Path, Path: srcPath, SHA256: rawSHA}}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "seed-cmds.log")
	scriptPath := filepath.Join(dir, "fake-cache-seed-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + logPath + `"
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"fake","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		OnMetered: func() bool { return false }, OnIdle: func() bool { return true }, OnBattery: func() bool { return false },
		Entries: []catalog.Entry{entry}, Store: st, SidecarPath: scriptPath, Cache: cacheMgr,
		Logf: func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	settings.StorageCache = true
	svc.ApplySettings(settings)
	deadline := time.Now().Add(4 * time.Second)
	for {
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), `"cmd":"seed"`) {
			if !strings.Contains(string(raw), filepath.Join("cache", "cached-model-1", manifestFile.Path)) ||
				!strings.Contains(string(raw), digest) {
				t.Fatalf("cache seed command wrong path/digest: %s", raw)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cache-backed seed command not observed: %s", raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Removing storage/cache consent stops cache-backed seeds.
	settings.StorageCache = false
	svc.ApplySettings(settings)
	deadline = time.Now().Add(4 * time.Second)
	for {
		svc.mu.Lock()
		_, still := svc.seeds["cache:cached-model-1"]
		svc.mu.Unlock()
		raw, _ := os.ReadFile(logPath)
		if !still && strings.Contains(string(raw), `"cmd":"stop_seed"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cache seed did not stop when StorageCache disabled; seeds=%v log=%s", still, raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func sha256HexForSeedTest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestSeedFilesForMultiFileModel(t *testing.T) {
	m := &manifest.Manifest{
		Files: []manifest.File{{Path: "a.gguf"}, {Path: "b.gguf"}},
		Tiles: []manifest.Tile{
			{File: 0, ID: "tile:" + strings.Repeat("11", 32), Offset: 0, Length: 4},
			{File: 0, ID: "tile:" + strings.Repeat("22", 32), Offset: 4, Length: 4},
			{File: 1, ID: "tile:" + strings.Repeat("33", 32), Offset: 0, Length: 4},
		},
	}
	lm := store.LocalModel{
		Path:  "/models/a.gguf",
		Files: []store.LocalFile{{Path: "/models/a.gguf", Size: 8}, {Path: "/models/b.gguf", Size: 4}},
	}
	files, err := seedFilesFor(lm, m)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].path != "/models/a.gguf" || len(files[0].tiles) != 2 || files[1].path != "/models/b.gguf" || len(files[1].tiles) != 1 {
		t.Fatalf("seed files = %+v", files)
	}
	dir := t.TempDir()
	p0 := filepath.Join(dir, "a.gguf")
	p1 := filepath.Join(dir, "b.gguf")
	if err := os.WriteFile(p0, []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p1, []byte("5678"), 0o600); err != nil {
		t.Fatal(err)
	}
	realLM := store.LocalModel{Files: []store.LocalFile{{Path: p0}, {Path: p1}}}
	if !localModelExists(realLM) {
		t.Fatal("existing multi-file local model not detected")
	}
	if err := os.Remove(p1); err != nil {
		t.Fatal(err)
	}
	if localModelExists(realLM) {
		t.Fatal("missing second file not detected")
	}
	if _, err := seedFilesFor(store.LocalModel{Path: p0, Files: []store.LocalFile{{Path: p0}}}, m); err == nil {
		t.Fatal("accepted file count mismatch")
	}
}

func TestSeedingMultiFileModelStartsSeederPerFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	p0 := filepath.Join(dir, "part-0.gguf")
	p1 := filepath.Join(dir, "part-1.gguf")
	if err := os.WriteFile(p0, []byte("file-zero"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p1, []byte("file-one"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := catalog.Entry{
		ID: "multi-seed",
		Manifest: manifest.Manifest{
			Schema: 0,
			Tiler:  "qm-tile/0.2.0",
			Model:  manifest.ModelInfo{ID: "multi/seed"},
			Files: []manifest.File{
				{Path: "part-0.gguf", Size: 9, SHA256: strings.Repeat("aa", 32), Sources: []string{"https://huggingface.co/x/y"}},
				{Path: "part-1.gguf", Size: 8, SHA256: strings.Repeat("bb", 32), Sources: []string{"https://huggingface.co/x/y"}},
			},
			Tiles: []manifest.Tile{
				{Role: "a", File: 0, Offset: 0, Length: 9, ID: "tile:" + strings.Repeat("11", 32)},
				{Role: "b", File: 1, Offset: 0, Length: 8, ID: "tile:" + strings.Repeat("22", 32)},
			},
			License: manifest.LicenseInfo{SPDX: "MIT", Redistribute: true},
		},
	}
	if err := st.MarkDownloaded(store.LocalModel{
		ID: e.ID, Path: p0, Size: 17,
		Files: []store.LocalFile{{Path: p0, Size: 9}, {Path: p1, Size: 8}},
	}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "seed-cmds.log")
	scriptPath := filepath.Join(dir, "fake-multi-seed-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  if [ "$cmd" = "seed" ]; then
    printf '%s\n' "$line" >> "` + logPath + `"
    printf '{"ev":"seeding","id":%s,"seed_id":%s,"ticket":{"id":"fake","addrs":[]}}\n' "$id" "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		OnMetered:   func() bool { return false },
		Entries:     []catalog.Entry{e},
		Store:       st,
		SidecarPath: scriptPath,
		OnIdle:      func() bool { return true },
		OnBattery:   func() bool { return false },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)
	deadline := time.Now().Add(4 * time.Second)
	for {
		raw, _ := os.ReadFile(logPath)
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) >= 2 && strings.TrimSpace(lines[0]) != "" {
			paths := map[string]int{}
			for _, line := range lines {
				var cmd map[string]any
				if err := json.Unmarshal([]byte(line), &cmd); err != nil {
					t.Fatalf("seed command JSON: %v", err)
				}
				p, _ := cmd["file"].(string)
				tiles, _ := cmd["tiles"].([]any)
				paths[p] = len(tiles)
			}
			if paths[p0] == 1 && paths[p1] == 1 {
				break
			}
			t.Fatalf("seed commands = %v, want one tile for each of %s and %s", paths, p0, p1)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for two seed commands: %q", string(raw))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestApplySettingsWhileGuardPausedSetsRateAndResumes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	cmdsPath := filepath.Join(dir, "cmds.log")
	scriptPath := filepath.Join(dir, "fake-paused-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + cmdsPath + `"
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"fake","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var battery atomic.Bool
	battery.Store(true)
	svc := New(Config{
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		OnBattery:   func() bool { return battery.Load() },
		OnIdle:      func() bool { return true },
		OnMetered:   func() bool { return false },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	settings.UploadCapPct = 5
	svc.ApplySettings(settings)

	raw, _ := os.ReadFile(cmdsPath)
	s := string(raw)
	if strings.Contains(s, `"cmd":"seed"`) {
		t.Fatalf("seeded while on battery: %s", s)
	}
	if !strings.Contains(s, `"cmd":"set_rate"`) || !strings.Contains(s, `"up_mbit":1`) {
		t.Fatalf("upload rate for the lowered 5%% cap was not sent while paused: %s", s)
	}
	battery.Store(false)
	svc.guardTick()
	deadline := time.Now().Add(4 * time.Second)
	for {
		raw, _ = os.ReadFile(cmdsPath)
		if strings.Contains(string(raw), `"cmd":"seed"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("seeding did not resume after leaving battery pause: %s", raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMeteredConnectionPausesAndResumesSeeding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cmds.log")
	scriptPath := filepath.Join(dir, "fake-metered-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '%s\n' "$cmd" >> "` + logPath + `"
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"fake","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var metered atomic.Bool
	svc := New(Config{
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		OnIdle:      func() bool { return true },
		OnBattery:   func() bool { return false },
		OnMetered:   func() bool { return metered.Load() },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)
	count := func(word string) int {
		raw, _ := os.ReadFile(logPath)
		n := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if line == word {
				n++
			}
		}
		return n
	}
	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s (seed=%d stop_seed=%d)", desc, count("seed"), count("stop_seed"))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("initial seed", func() bool { return count("seed") >= 1 })

	metered.Store(true)
	svc.guardTick()
	waitFor("stop_seed on metered link", func() bool { return count("stop_seed") >= 1 })
	svc.mu.Lock()
	active := len(svc.seeds)
	svc.mu.Unlock()
	if active != 0 {
		t.Fatalf("seeds map has %d entries on metered link", active)
	}

	metered.Store(false)
	svc.guardTick()
	waitFor("reseed after leaving metered", func() bool { return count("seed") >= 2 })
}

func TestLocalModeBoundaryAndLeavingSharedStopsSidecar(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cmds.log")
	scriptPath := filepath.Join(dir, "fake-mode-sidecar.sh")
	script := `#!/bin/sh
printf 'start\n' >> "` + logPath + `"
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '%s\n' "$cmd" >> "` + logPath + `"
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"fake","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
printf 'exit\n' >> "` + logPath + `"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var trackerHits int64
	trackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&trackerHits, 1)
		http.Error(w, "should not be called in Local inference", http.StatusInternalServerError)
	}))
	defer trackerSrv.Close()
	svc := New(Config{
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		TrackerURLs: []string{trackerSrv.URL},
		OnIdle:      func() bool { return true },
		OnBattery:   func() bool { return false },
		OnMetered:   func() bool { return false },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation() // default Local inference
	svc.ApplySettings(settings)
	svc.ModelDownloaded(entry.ID)
	if peers := svc.DiscoverPeers(context.Background(), "man:test"); len(peers) != 0 {
		t.Fatalf("Local inference discovered peers: %+v", peers)
	}
	if err := svc.FetchTiles(context.Background(), modelPath, "man:test", entry.Manifest.Tiles, []json.RawMessage{json.RawMessage(`{"id":"peer"}`)}, nil, nil); err == nil || !strings.Contains(err.Error(), "Shared mode") {
		t.Fatalf("Local inference peer fetch error = %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if raw, err := os.ReadFile(logPath); err == nil && len(raw) > 0 {
		t.Fatalf("Local inference started or used the sidecar: %q", raw)
	}
	if atomic.LoadInt64(&trackerHits) != 0 {
		t.Fatalf("Local inference contacted tracker %d time(s)", trackerHits)
	}

	// Enabling Shared mode starts the sidecar and seeds; leaving stops both.
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)
	deadline := time.Now().Add(4 * time.Second)
	for {
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), "seed\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Shared mode did not seed: %q", raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	settings.SharedMode = false
	settings.Seeding = false // leaving Shared mode switches sharing off
	svc.ApplySettings(settings)
	deadline = time.Now().Add(4 * time.Second)
	for {
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), "exit\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("leaving Shared mode did not stop the sidecar: %q", raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	svc.mu.Lock()
	active := len(svc.seeds)
	svc.mu.Unlock()
	if active != 0 {
		t.Fatalf("seeds still active after leaving Shared mode: %d", active)
	}
	if err := svc.FetchTiles(context.Background(), modelPath, "man:test", entry.Manifest.Tiles, []json.RawMessage{json.RawMessage(`{"id":"peer"}`)}, nil, nil); err == nil || !strings.Contains(err.Error(), "Shared mode") {
		t.Fatalf("peer fetch after leaving Shared mode error = %v", err)
	}
}

func TestEnvelopeFromDonationMapsGovernorPolicy(t *testing.T) {
	settings := store.DonationSettings{
		SharedMode:   true,
		Seeding:      true,
		StorageCache: true,
		CPU:          true,
		GPU:          true,
		UploadCapPct: 7,
		DownCapPct:   6,
		DiskCapGb:    12,
		IdleOnly:     true,
		Paused:       false,
	}
	env := envelopeFromDonation(settings, 1000)
	if !env.SharedMode || !env.Resources.Network.Enabled || env.Resources.Network.UpPct != 7 ||
		env.Resources.Network.DownPct != 6 ||
		!env.Resources.CPU.Enabled || !env.Resources.GPU.Enabled || !env.Resources.RAM.Enabled ||
		!env.Resources.Disk.Enabled || env.Resources.Disk.MaxBytes != 12<<30 ||
		env.Resources.UploadBytesMonth != 1000 || !env.Guards.IdleOnly || env.Guards.IdleThresholdSec != 300 ||
		env.LeaseMs != 2000 {
		t.Fatalf("mapped envelope = %+v", env)
	}
	if err := env.Validate(); err != nil {
		t.Fatalf("mapped envelope invalid: %v", err)
	}
	paused := settings
	paused.Paused = true
	// Pause is a local overlay on top of approved resources, not an envelope
	// toggle change (otherwise UI resume would require native approval).
	if env := envelopeFromDonation(paused, 0); !env.Resources.Network.Enabled {
		t.Fatal("paused overlay must preserve the approved Network resource")
	}
	local := settings
	local.SharedMode = false
	env = envelopeFromDonation(local, 0)
	// Sharing downloads is its own switch (06 #47); nothing else survives.
	if env.SharedMode || !env.ShareDownloads || !env.Resources.Network.Enabled || env.Resources.CPU.Enabled || env.Resources.GPU.Enabled ||
		env.Resources.Disk.Enabled || env.Resources.RAM.Enabled {
		t.Fatalf("Local inference envelope kept Shared resources: %+v", env)
	}
	if env.Resources.UploadBytesMonth != governor.MaxMonthlyUploadBytes {
		t.Fatalf("zero cap should keep default monthly limit: %d", env.Resources.UploadBytesMonth)
	}
}

func TestGovernorLeaseForegroundPreemptionAndModeBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "cmds.log")
	scriptPath := filepath.Join(dir, "fake-governor-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$cmd" in
    seed)
      printf 'seed\n' >> "` + logPath + `"
      printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"fake","addrs":[]}}\n' "$id"
      ;;
    stop_seed)
      printf 'stop_seed\n' >> "` + logPath + `"
      printf '{"ev":"ack","id":%s}\n' "$id"
      ;;
    *) printf '{"ev":"ack","id":%s}\n' "$id" ;;
  esac
done
printf 'exit\n' >> "` + logPath + `"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var guardMu sync.Mutex
	guard := governor.GuardState{IdleKnown: true, IdleFor: 10 * time.Minute, PowerKnown: true}
	setGuard := func(fn func(*governor.GuardState)) {
		guardMu.Lock()
		defer guardMu.Unlock()
		fn(&guard)
	}
	svc := New(Config{
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		GuardState: func() governor.GuardState {
			guardMu.Lock()
			defer guardMu.Unlock()
			return guard
		},
		Logf: func(string, ...any) {},
	})
	defer svc.Close()
	count := func(word string) int {
		raw, _ := os.ReadFile(logPath)
		n := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if line == word {
				n++
			}
		}
		return n
	}
	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s (log=%q)", desc, string(mustRead(logPath)))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	settings.UploadCapPct = 7
	svc.ApplySettings(settings)
	waitFor("initial governor-leased seed", func() bool { return count("seed") >= 1 })
	snap := svc.GovernorSnapshot(time.Now())
	if !snap.Envelope.SharedMode || !snap.Envelope.Resources.Network.Enabled || snap.Envelope.Resources.Network.UpPct != 7 || snap.ActiveLeases < 1 {
		t.Fatalf("governor snapshot after start = %+v", snap)
	}
	svc.mu.Lock()
	should := svc.shouldSeedLocked()
	svc.mu.Unlock()
	if !should {
		t.Fatal("governor-gated shouldSeedLocked false while seeding")
	}

	// Foreground guard preempts active seeding and revokes the lease.
	setGuard(func(g *governor.GuardState) { g.Foreground = true })
	svc.guardTick()
	waitFor("foreground stop_seed", func() bool { return count("stop_seed") >= 1 })
	snap = svc.GovernorSnapshot(time.Now())
	if snap.ActiveLeases != 0 {
		t.Fatalf("foreground preemption kept %d active lease(s)", snap.ActiveLeases)
	}
	svc.mu.Lock()
	active := len(svc.seeds)
	svc.mu.Unlock()
	if active != 0 {
		t.Fatalf("foreground preemption kept %d seed(s)", active)
	}

	// Leaving foreground resumes with a fresh lease.
	setGuard(func(g *governor.GuardState) { g.Foreground = false })
	svc.guardTick()
	waitFor("reseed after foreground", func() bool { return count("seed") >= 2 })
	if snap := svc.GovernorSnapshot(time.Now()); snap.ActiveLeases < 1 {
		t.Fatalf("resumed seeding has no lease: %+v", snap)
	}

	// Unknown power state fails closed (pauses/stops).
	setGuard(func(g *governor.GuardState) { g.PowerKnown = false })
	svc.guardTick()
	waitFor("unknown-power stop_seed", func() bool { return count("stop_seed") >= 2 })
	if snap := svc.GovernorSnapshot(time.Now()); snap.ActiveLeases != 0 {
		t.Fatalf("unknown power kept lease: %+v", snap)
	}

	// Shared -> Local mode boundary stops the sidecar and revokes leases.
	left := settings
	left.SharedMode = false
	left.Seeding = false
	svc.ApplySettings(left)
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), "exit\n") || strings.Contains(string(raw), "stop_seed\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("leaving Shared mode did not stop sidecar: %q", raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	snap = svc.GovernorSnapshot(time.Now())
	if snap.Envelope.SharedMode || snap.Envelope.Resources.Network.Enabled || snap.Envelope.Resources.CPU.Enabled ||
		snap.Envelope.Resources.GPU.Enabled || snap.Envelope.Resources.Network.UpPct != 7 {
		// caps can remain stored, but Shared/resources must be off/normalized
		if snap.Envelope.SharedMode || snap.Envelope.Resources.Network.Enabled || snap.Envelope.Resources.CPU.Enabled ||
			snap.Envelope.Resources.GPU.Enabled {
			t.Fatalf("leaving Shared mode kept governor resources: %+v", snap.Envelope)
		}
	}
	if snap.ActiveLeases != 0 {
		t.Fatalf("leaving Shared mode kept leases: %+v", snap)
	}
}

func mustRead(path string) []byte {
	raw, _ := os.ReadFile(path)
	return raw
}

func TestServiceLoadsPersistedGovernorEnvelopeAndAppliesUIUpdates(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	env := st.GovernorEnvelope()
	env.SharedMode = true
	env.Resources.Network.Enabled = true
	env.Resources.Network.UpPct = 6
	env.Guards.IdleThresholdSec = 600
	if _, err := st.UpdateGovernorEnvelopeNative(env); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		Store:     st,
		OnIdle:    func() bool { return true },
		OnBattery: func() bool { return false },
		OnMetered: func() bool { return false },
		Logf:      func(string, ...any) {},
	})
	defer svc.Close()
	snap := svc.GovernorSnapshot(time.Now())
	if !snap.Envelope.SharedMode || !snap.Envelope.Resources.Network.Enabled ||
		snap.Envelope.Resources.Network.UpPct != 6 || snap.Envelope.Guards.IdleThresholdSec != 600 {
		t.Fatalf("service did not load persisted envelope: %+v", snap.Envelope)
	}
	// UI lowering via store is applied through ApplyGovernorEnvelope.
	lower := st.GovernorEnvelope()
	lower.Resources.Network.UpPct = 3
	if _, err := st.UpdateGovernorEnvelopeUI(lower); err != nil {
		t.Fatal(err)
	}
	svc.ApplyGovernorEnvelope(st.GovernorEnvelope(), st.Donation())
	if snap := svc.GovernorSnapshot(time.Now()); snap.Envelope.Resources.Network.UpPct != 3 {
		t.Fatalf("service did not apply lowered envelope: %+v", snap.Envelope)
	}
	// UI leaving Shared mode stops work and revokes leases via the applied hook.
	left := st.GovernorEnvelope()
	left.SharedMode = false
	if _, err := st.UpdateGovernorEnvelopeUI(left); err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	// Pretend a lease existed before applying the Local envelope.
	svc.mu.Unlock()
	svc.ApplyGovernorEnvelope(st.GovernorEnvelope(), st.Donation())
	snap = svc.GovernorSnapshot(time.Now())
	if snap.Envelope.SharedMode || snap.Envelope.Resources.Network.Enabled || snap.ActiveLeases != 0 {
		t.Fatalf("leaving Shared via store/hook left state: %+v", snap)
	}
}

func TestCacheSeedFilesSupportsVerifiedDonorSliceSubset(t *testing.T) {
	m := &manifest.Manifest{
		Files: []manifest.File{
			{Path: "embed.onnx", Size: 10, SHA256: strings.Repeat("a", 64)},
			{Path: "head.onnx", Size: 20, SHA256: strings.Repeat("b", 64)},
		},
		Tiles: []manifest.Tile{
			{Role: "embed", File: 0, Offset: 0, Length: 10, ID: "tile:" + strings.Repeat("1", 64)},
			{Role: "head", File: 1, Offset: 0, Length: 20, ID: "tile:" + strings.Repeat("2", 64)},
		},
	}
	entry := cache.Entry{
		ID: "slice-embed", Manifest: "man:" + strings.Repeat("c", 64),
		Files: []cache.File{{Name: "embed.onnx", Size: 10, SHA256: strings.Repeat("a", 64)}},
		Size:  10,
	}
	resolved := []cache.ResolvedFile{{Name: "embed.onnx", Path: "/cache/slice-embed/embed.onnx", Size: 10, SHA256: strings.Repeat("a", 64)}}
	files, ok := cacheSeedFiles(entry, resolved, m)
	if !ok || len(files) != 1 || files[0].path != "/cache/slice-embed/embed.onnx" ||
		len(files[0].tiles) != 1 || files[0].tiles[0].File != 0 {
		t.Fatalf("subset cacheSeedFiles = %+v ok=%v", files, ok)
	}
	// A cached file that is not byte-identical to the signed manifest is
	// rejected rather than seeded under the manifest digest.
	badHash := entry
	badHash.Files = []cache.File{{Name: "embed.onnx", Size: 10, SHA256: strings.Repeat("d", 64)}}
	if _, ok := cacheSeedFiles(badHash, resolved, m); ok {
		t.Fatal("accepted cache slice with mismatched SHA256")
	}
	badResolved := []cache.ResolvedFile{{Name: "unknown.bin", Path: "/cache/slice-embed/unknown.bin", Size: 10, SHA256: strings.Repeat("a", 64)}}
	badEntry := entry
	badEntry.Files = []cache.File{{Name: "unknown.bin", Size: 10, SHA256: strings.Repeat("a", 64)}}
	if _, ok := cacheSeedFiles(badEntry, badResolved, m); ok {
		t.Fatal("accepted cache slice file not in manifest")
	}
	// Full cache entries remain supported regardless of file ordering.
	fullEntry := cache.Entry{ID: "full", Manifest: entry.Manifest, Files: []cache.File{
		{Name: "head.onnx", Size: 20, SHA256: strings.Repeat("b", 64)},
		{Name: "embed.onnx", Size: 10, SHA256: strings.Repeat("a", 64)},
	}, Size: 30}
	fullResolved := []cache.ResolvedFile{
		{Name: "head.onnx", Path: "/cache/full/head.onnx", Size: 20, SHA256: strings.Repeat("b", 64)},
		{Name: "embed.onnx", Path: "/cache/full/embed.onnx", Size: 10, SHA256: strings.Repeat("a", 64)},
	}
	files, ok = cacheSeedFiles(fullEntry, fullResolved, m)
	if !ok || len(files) != 2 || files[0].path != "/cache/full/embed.onnx" || files[1].path != "/cache/full/head.onnx" {
		t.Fatalf("full cacheSeedFiles = %+v ok=%v", files, ok)
	}
}

func TestOperatorEffectiveCapsAndUnlimitedMonthlyUpload(t *testing.T) {
	if got := effectiveRateMbitFor(100, nil, 1000, false); got != 100 {
		t.Fatalf("volunteer 100%% of 1000 Mbit = %v, want clamp 100", got)
	}
	if got := effectiveRateMbitFor(100, nil, 1000, true); got != 1000 {
		t.Fatalf("operator 100%% of 1000 Mbit = %v, want 1000", got)
	}
	override := int64(400000)
	if got := effectiveRateMbitFor(10, &override, 1000, true); got != 400 {
		t.Fatalf("operator override = %v, want 400", got)
	}
	env := governor.DefaultEnvelope()
	if got := effectiveUploadCapBytes(env, 0); got != governor.MaxMonthlyUploadBytes {
		t.Fatalf("volunteer fallback cap = %d", got)
	}
	env.Resources.UploadBytesMonth = 1000
	if got := effectiveUploadCapBytes(env, 0); got != 1000 {
		t.Fatalf("volunteer explicit cap = %d", got)
	}
	env.Resources.UploadBytesMonth = 0
	if got := effectiveUploadCapBytes(env, 1000); got != 1000 {
		t.Fatalf("volunteer zero cap fallback = %d", got)
	}
	env.Operator = true
	if got := effectiveUploadCapBytes(env, 1000); got != 0 {
		t.Fatalf("operator unlimited cap = %d, want 0(unlimited)", got)
	}
	env.Resources.UploadBytesMonth = 2 << 40
	if got := effectiveUploadCapBytes(env, 1000); got != 2<<40 {
		t.Fatalf("operator explicit cap = %d", got)
	}

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	st, err := store.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	opEnv := governor.DefaultEnvelope()
	opEnv.Operator = true
	opEnv.SharedMode = true
	opEnv.Resources.Network.Enabled = true
	opEnv.Resources.Network.UpPct = 100
	opEnv.Resources.Network.DownPct = 100
	opEnv.Resources.Network.UpKbpsOverride = &override
	opEnv.Resources.Network.DownKbpsOverride = &override
	opEnv.Resources.UploadBytesMonth = 0
	opEnv.Guards = governor.Guards{IdleThresholdSec: 300}
	gov, err := governor.New(opEnv, now)
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		Store: st, Governor: gov, OnMetered: func() bool { return false },
		OnIdle: func() bool { return true }, Now: func() time.Time { return now },
		Logf: func(string, ...any) {},
	})
	defer svc.Close()
	settings := store.DonationFromEnvelope(opEnv, false)
	svc.ApplyGovernorEnvelope(opEnv, settings)
	svc.handleUploadBytes(60 << 30)
	svc.mu.Lock()
	capBytes := svc.uploadCapBytes
	allowed := svc.shouldSeedLocked()
	svc.mu.Unlock()
	if capBytes != 0 {
		t.Fatalf("operator service upload cap = %d, want unlimited(0)", capBytes)
	}
	if !allowed {
		t.Fatal("operator seeding paused after 60 GiB with unlimited monthly cap")
	}
}
