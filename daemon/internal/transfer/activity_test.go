package transfer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/fakesidecar"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func TestTransferRecordsMetadataActivityForQuotaAndFetch(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	actLog, err := activity.Open(filepath.Join(dir, "activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := fakeSidecar(t, dir, fakesidecar.Config{})
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	svc := mustNew(t, Config{
		OnMetered:      func() bool { return false },
		OnIdle:         func() bool { return true },
		Store:          st,
		SidecarPath:    scriptPath,
		UploadCapBytes: 100,
		Activity:       actLog,
		Now:            func() time.Time { return now },
		Logf:           func(string, ...any) {},
	})
	defer svc.Close()
	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	svc.ApplySettings(settings)

	// Hitting the monthly upload cap records a metadata-only seed pause.
	svc.handleUploadBytes(101)
	events := actLog.List(10)
	if len(events) == 0 || events[0].Kind != "seed" || events[0].Outcome != "paused" || events[0].Reason != "monthly_quota" || events[0].Bytes != 100 {
		t.Fatalf("quota activity = %+v", events)
	}

	// A completed peer fetch records started/completed with manifest/tile
	// counts and a duration, never peer addresses or file content.
	man := "man:" + strings.Repeat("ab", 32)
	now = now.Add(50 * time.Millisecond)
	if err := svc.FetchTilesShared(context.Background(), filepath.Join(dir, "out.gguf"), man, nil, []json.RawMessage{json.RawMessage(`{"id":"peer"}`)}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	events = actLog.List(10)
	var started, completed *activity.Event
	for i := range events {
		if events[i].Kind == "fetch" && events[i].Manifest == man {
			if events[i].Outcome == "started" {
				started = &events[i]
			}
			if events[i].Outcome == "completed" {
				completed = &events[i]
			}
		}
	}
	if started == nil || completed == nil || completed.Tiles != 0 || completed.DurationMs < 0 {
		t.Fatalf("fetch activity = %+v", events)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(actLog.Path()); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("activity file mode = %v err=%v", st.Mode().Perm(), err)
		}
	}
}
