package transfer

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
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
    set_rate) printf '{"ev":"ack","id":%s}\n' "$id" ;;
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
		OnIdle:      func() bool { return true },
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.Seeding = true
	settings.UploadCapPct = 10
	svc.ApplySettings(settings)

	deadline := time.Now().Add(8 * time.Second)
	for {
		raw, err := os.ReadFile(logPath)
		if err == nil && strings.Count(string(raw), "seed\n") >= 2 {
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
		OnIdle:         func() bool { return true },
		Store:          st,
		Now:            func() time.Time { return now },
		UploadCapBytes: 100,
		Logf:           func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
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
      ;;
    *) printf '{"ev":"ack","id":%s}\n' "$id" ;;
  esac
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		OnIdle:      func() bool { return true },
		Store:       st,
		SidecarPath: scriptPath,
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.Seeding = true
	svc.ApplySettings(settings)

	deadline := time.Now().Add(4 * time.Second)
	for {
		_, used := st.UploadUsage(time.Now())
		if used >= 12345 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upload usage = %d, want >= 12345", used)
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
		OnIdle:      func() bool { return true },
		Store:       st,
		SidecarPath: scriptPath,
		RelayURLs:   []string{"http://relay-a.example:3340", " http://relay-a.example:3340 ", "https://relay-b.example"},
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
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
		OnIdle:      func() bool { return true },
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		P2PPort:     41641,
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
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
	battery := false
	svc := New(Config{
		OnIdle:      func() bool { return true },
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		OnBattery:   func() bool { return battery },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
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

	battery = true
	svc.guardTick()
	waitFor("stop_seed on battery", func() bool { return count("stop_seed") >= 1 })
	svc.mu.Lock()
	activeOnBattery := len(svc.seeds)
	svc.mu.Unlock()
	if activeOnBattery != 0 {
		t.Fatalf("seeds map has %d entries on battery", activeOnBattery)
	}

	battery = false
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
	idle := true
	svc := New(Config{
		Entries:     entries,
		Store:       st,
		SidecarPath: scriptPath,
		OnIdle:      func() bool { return idle },
		OnBattery:   func() bool { return false },
		Logf:        func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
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

	idle = false
	svc.guardTick()
	waitFor("stop_seed while active", func() bool { return count("stop_seed") >= 1 })
	svc.mu.Lock()
	activeWhileBusy := len(svc.seeds)
	svc.mu.Unlock()
	if activeWhileBusy != 0 {
		t.Fatalf("seeds map has %d entries while user active", activeWhileBusy)
	}

	idle = true
	svc.guardTick()
	waitFor("reseed when idle", func() bool { return count("seed") >= 2 })
}
