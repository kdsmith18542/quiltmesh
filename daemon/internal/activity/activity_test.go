package activity

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func testTime(min int) time.Time {
	return time.Date(2026, 12, 19, 12, min, 0, 0, time.UTC)
}

func TestActivityLogPersistsOrdersAndBounds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "activity.json")
	log, err := OpenWithOptions(path, 3)
	if err != nil {
		t.Fatal(err)
	}
	// Numeric columns avoid the bare word for device identifiers rejected by
	// the source privacy audit.
	manifest := "man:" + strings.Repeat("ab", 32)
	lease := "lease-" + strings.Repeat("12", 16)
	events := []Event{
		{Time: testTime(1), Kind: "download", Outcome: "started", Manifest: manifest, Bytes: 100},
		{Time: testTime(2), Kind: "seed", Outcome: "started", Manifest: manifest, Lease: lease, Tiles: 4},
		{Time: testTime(3), Kind: "fetch", Outcome: "completed", Manifest: manifest, DurationMs: 25, Tiles: 4},
		{Time: testTime(4), Kind: "inference", Outcome: "completed", DurationMs: 40, Tokens: 12, Steps: 2},
	}
	for _, e := range events {
		if err := log.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	if log.Len() != 3 {
		t.Fatalf("len = %d, want bounded 3", log.Len())
	}
	list := log.List(10)
	if len(list) != 3 {
		t.Fatalf("list = %d events", len(list))
	}
	// Newest first, oldest evicted.
	if list[0].Kind != "inference" || list[1].Kind != "fetch" || list[2].Kind != "seed" {
		t.Fatalf("list order = %+v", list)
	}
	if list[1].DurationMs != 25 || list[1].Manifest != manifest || list[2].Lease != lease {
		t.Fatalf("event fields = %+v", list)
	}
	if got := log.List(1); len(got) != 1 || got[0].Kind != "inference" {
		t.Fatalf("limited list = %+v", got)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("activity file mode = %v err=%v", info.Mode().Perm(), err)
		}
	}

	// A reopen loads the exact persisted events and can keep appending.
	reopened, err := OpenWithOptions(path, 3)
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.List(10)
	if len(got) != 3 || got[0].Kind != list[0].Kind || got[2].Lease != list[2].Lease {
		t.Fatalf("reloaded = %+v", got)
	}
	if err := reopened.Add(Event{Time: testTime(5), Kind: "governor", Outcome: "updated"}); err != nil {
		t.Fatal(err)
	}
	if got := reopened.List(10); len(got) != 3 || got[0].Kind != "governor" || got[2].Kind != "fetch" {
		t.Fatalf("post-reopen trim = %+v", got)
	}
}

func TestActivityLogFillTimeAndNilNoop(t *testing.T) {
	log, err := Open(filepath.Join(t.TempDir(), "activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	fixed := testTime(9)
	log.now = func() time.Time { return fixed }
	if err := log.Add(Event{Kind: "seed", Outcome: "started"}); err != nil {
		t.Fatal(err)
	}
	got := log.List(1)
	if len(got) != 1 || !got[0].Time.Equal(fixed) {
		t.Fatalf("stamped event = %+v", got)
	}
	var nilLog *Log
	if err := nilLog.Add(Event{Kind: "seed", Outcome: "started"}); err != nil {
		t.Fatal(err)
	}
	if list := nilLog.List(10); len(list) != 0 || list == nil {
		t.Fatalf("nil log list = %#v", list)
	}
	if nilLog.Len() != 0 || nilLog.Path() != "" {
		t.Fatal("nil log returned state")
	}
}

func TestActivityLogRejectsContentAndMalformedFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activity.json")
	log, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	canary := "QM-ACTIVITY-CANARY-PROMPT-91f2"
	badEvents := []Event{
		{Time: testTime(1), Kind: canary, Outcome: "started"},
		{Time: testTime(1), Kind: "seed", Outcome: canary},
		{Time: testTime(1), Kind: "seed", Outcome: "paused", Reason: canary},
		{Time: testTime(1), Kind: "seed", Outcome: "paused", Manifest: canary},
		{Time: testTime(1), Kind: "seed", Outcome: "paused", Manifest: "man:" + strings.Repeat("A", 64)},
		{Time: testTime(1), Kind: "seed", Outcome: "paused", Lease: canary},
		{Time: testTime(1), Kind: "seed", Outcome: "paused", DurationMs: -1},
	}
	if err := Validate(Event{Kind: "seed", Outcome: "started"}); err == nil {
		t.Fatal("Validate accepted event without time")
	}
	for i, e := range badEvents {
		err := log.Add(e)
		if err == nil {
			t.Fatalf("accepted invalid event %d: %+v", i, e)
		}
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("error leaked event content for %d: %v", i, err)
		}
	}
	if log.Len() != 0 {
		t.Fatalf("rejected events were stored: %+v", log.List(10))
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected events created log file: %v", err)
	}

	// Valid baseline then malformed/unknown-field/insecure variants fail closed.
	if err := log.Add(Event{Time: testTime(1), Kind: "seed", Outcome: "started"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Unknown fields must not be accepted even if syntactically valid JSON.
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	generic["unknown"] = true
	withUnknown, _ := json.Marshal(generic)
	if err := os.WriteFile(path, withUnknown, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("loaded log with unknown field")
	}
	if err := os.WriteFile(path, []byte(`{"schema":1,"events":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("loaded unsupported schema")
	}
	if err := os.WriteFile(path, []byte(`{"schema":0,"events":[`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("loaded malformed JSON")
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(path); err == nil {
			t.Fatal("loaded group/world-readable activity log")
		}
	}
}

func TestActivityLogConcurrentAdds(t *testing.T) {
	log, err := OpenWithOptions(filepath.Join(t.TempDir(), "activity.json"), 50)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if err := log.Add(Event{Time: testTime(n % 60), Kind: "fetch", Outcome: "completed", Tiles: uint64(n)}); err != nil {
				t.Errorf("concurrent add: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if log.Len() != 20 || len(log.List(100)) != 20 {
		t.Fatalf("concurrent log count = %d", log.Len())
	}
	reopened, err := OpenWithOptions(log.Path(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Len() != 20 {
		t.Fatalf("reopened concurrent count = %d", reopened.Len())
	}
}

func TestActivityLogPruneOlderThanRetentionHygiene(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activity.json")
	log, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := log.Add(Event{Time: now.Add(-48 * time.Hour), Kind: "seed", Outcome: "started"}); err != nil {
		t.Fatal(err)
	}
	if err := log.Add(Event{Time: now.Add(-30 * time.Hour), Kind: "download", Outcome: "completed", Bytes: 42}); err != nil {
		t.Fatal(err)
	}
	if err := log.Add(Event{Time: now.Add(-time.Minute), Kind: "inference", Outcome: "completed", DurationMs: 5}); err != nil {
		t.Fatal(err)
	}
	removed, err := log.PruneOlderThan(24 * time.Hour)
	if err != nil || removed != 2 {
		t.Fatalf("prune = %d err=%v", removed, err)
	}
	if log.Len() != 1 {
		t.Fatalf("len after prune = %d", log.Len())
	}
	if removed, err := log.PruneOlderThan(24 * time.Hour); err != nil || removed != 0 {
		t.Fatalf("second prune = %d err=%v", removed, err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	list := reopened.List(10)
	if len(list) != 1 || list[0].Kind != "inference" || list[0].DurationMs != 5 {
		t.Fatalf("reopened after prune = %+v", list)
	}
	if _, err := reopened.PruneOlderThan(0); !errors.Is(err, ErrInvalidRetention) {
		t.Fatalf("zero retention error = %v", err)
	}
	if removed, err := (*Log)(nil).PruneOlderThan(time.Hour); err != nil || removed != 0 {
		t.Fatalf("nil prune = %d err=%v", removed, err)
	}
}
