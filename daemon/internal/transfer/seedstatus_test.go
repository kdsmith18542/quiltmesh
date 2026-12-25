package transfer

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

const fakeSeedSidecar = `#!/bin/sh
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

// newSeedStatusService builds a service with a fake sidecar and the given
// tracker handler; withModel marks one complete catalog model as downloaded.
func newSeedStatusService(t *testing.T, tracker http.HandlerFunc, withModel bool) (*Service, *store.Store) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if withModel {
		var entry catalog.Entry
		for _, e := range entries {
			if len(e.Manifest.Files) == 1 && canSeed(e) {
				entry = e
				break
			}
		}
		if entry.ID == "" {
			t.Fatal("no single-file shareable catalog model")
		}
		modelPath := filepath.Join(dir, entry.Manifest.Files[0].Path)
		if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 16}); err != nil {
			t.Fatal(err)
		}
	}
	scriptPath := filepath.Join(dir, "fake-sidecar.sh")
	if err := os.WriteFile(scriptPath, []byte(fakeSeedSidecar), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(tracker)
	t.Cleanup(srv.Close)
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
	t.Cleanup(svc.Close)
	return svc, st
}

func enableSeeding(svc *Service, st *store.Store) {
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)
}

func waitSeedStatus(t *testing.T, svc *Service, done func(SeedStatus) bool) SeedStatus {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		got := svc.SeedStatus()
		if done(got) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("seed status never settled: %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func okTracker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"peers":[],"interval":1800}`))
}

func TestSeedStatusOffUntilSeeding(t *testing.T) {
	svc, st := newSeedStatusService(t, okTracker, true)
	if got := svc.SeedStatus(); got.State != SeedStateOff || got.Reason != SeedReasonSeedingOff {
		t.Fatalf("default status = %+v, want off/seeding_off", got)
	}
	settings := st.Donation()
	settings.SharedMode = true
	svc.ApplySettings(settings)
	if got := svc.SeedStatus(); got.State != SeedStateOff || got.Reason != SeedReasonSeedingOff {
		t.Fatalf("shared-only status = %+v, want off/seeding_off", got)
	}
}

func TestSeedStatusReportsSeedingAndAnnounce(t *testing.T) {
	svc, st := newSeedStatusService(t, okTracker, true)
	enableSeeding(svc, st)
	got := waitSeedStatus(t, svc, func(s SeedStatus) bool { return s.State == SeedStateSeeding && s.LastAnnounce != nil })
	if got.Seeding != 1 || !got.AnnounceOK || got.AnnounceError != "" || got.Trackers != 1 || got.Reason != "" {
		t.Fatalf("status = %+v, want one seed announced ok", got)
	}
}

func TestSeedStatusReportsFailedAnnounce(t *testing.T) {
	svc, st := newSeedStatusService(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusServiceUnavailable)
	}, true)
	enableSeeding(svc, st)
	got := waitSeedStatus(t, svc, func(s SeedStatus) bool { return s.LastAnnounce != nil })
	if got.AnnounceOK || got.AnnounceError == "" {
		t.Fatalf("status = %+v, want a failed announce with an error", got)
	}
	if !strings.Contains(got.AnnounceError, "tracker announce") {
		t.Fatalf("announce error = %q", got.AnnounceError)
	}
}

func TestSeedStatusWaitingWithoutCompleteModels(t *testing.T) {
	svc, st := newSeedStatusService(t, okTracker, false)
	enableSeeding(svc, st)
	got := svc.SeedStatus()
	if got.State != SeedStateWaiting || got.Reason != SeedReasonNoModels || got.Seeding != 0 {
		t.Fatalf("status = %+v, want waiting/no_complete_models", got)
	}
}

func TestStatusErrorTruncates(t *testing.T) {
	long := strings.Repeat("x", maxStatusErrorLen+50)
	if got := statusError(errString(long)); len([]rune(got)) != maxStatusErrorLen+1 {
		t.Fatalf("truncated length = %d", len([]rune(got)))
	}
	if statusError(nil) != "" {
		t.Fatal("nil error should be empty")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestSharesDownloadsInLocalMode(t *testing.T) {
	svc, st := newSeedStatusService(t, okTracker, true)
	settings := st.Donation()
	settings.Seeding = true
	svc.ApplySettings(settings)
	waitSeedStatus(t, svc, func(s SeedStatus) bool { return s.State == SeedStateSeeding })

	settings.Seeding = false
	svc.ApplySettings(settings)
	waitSeedStatus(t, svc, func(s SeedStatus) bool { return s.State == SeedStateOff && s.Seeding == 0 })
}

func TestSeedStatusNamesTheCheckThatBlocks(t *testing.T) {
	svc, st := newSeedStatusService(t, okTracker, true)
	svc.userIdle = func() bool { return false }
	enableSeeding(svc, st)
	waitSeedStatus(t, svc, func(s SeedStatus) bool {
		return s.State == SeedStateWaiting && s.Reason == string(governor.DenyIdleNotMet)
	})
}
