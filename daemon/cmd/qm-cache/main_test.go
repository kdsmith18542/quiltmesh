package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQMCacheCLIWorkflow(t *testing.T) {
	stateDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "slice.bin")
	if err := os.WriteFile(src, []byte("verified cache cli payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := "man:" + strings.Repeat("ab", 32)
	var out bytes.Buffer
	if err := run([]string{"add", "-state-dir", stateDir, "-id", "cli-entry", "-manifest", manifest,
		"-file", "slice.bin=" + src, "-max-free-pct", "0"}, &out); err != nil {
		t.Fatalf("add: %v", err)
	}
	if !strings.Contains(out.String(), `"ID": "cli-entry"`) && !strings.Contains(out.String(), `"id": "cli-entry"`) {
		t.Fatalf("add output = %s", out.String())
	}
	var addResp struct {
		Entry struct {
			ID string `json:"id"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(out.Bytes(), &addResp); err != nil || addResp.Entry.ID != "cli-entry" {
		t.Fatalf("add JSON = %s err=%v", out.String(), err)
	}
	out.Reset()
	if err := run([]string{"list", "-state-dir", stateDir, "-max-free-pct", "0"}, &out); err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out.String(), `"id": "cli-entry"`) || !strings.Contains(out.String(), `"entries": 1`) {
		t.Fatalf("list output = %s", out.String())
	}
	out.Reset()
	if err := run([]string{"stats", "-state-dir", stateDir, "-max-free-pct", "0"}, &out); err != nil {
		t.Fatalf("stats: %v", err)
	}
	if !strings.Contains(out.String(), `"cacheBytes": 26`) && !strings.Contains(out.String(), `"entries": 1`) {
		t.Fatalf("stats output = %s", out.String())
	}
	// Enforce with a tiny quota evicts the entry.
	out.Reset()
	if err := run([]string{"enforce", "-state-dir", stateDir, "-max-bytes", "1", "-max-free-pct", "0"}, &out); err != nil {
		t.Fatalf("enforce: %v", err)
	}
	if !strings.Contains(out.String(), `"id": "cli-entry"`) {
		t.Fatalf("enforce output = %s", out.String())
	}
	// Re-add then explicit remove.
	if err := run([]string{"add", "-state-dir", stateDir, "-id", "cli-entry", "-file", "slice.bin=" + src, "-max-free-pct", "0"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("re-add: %v", err)
	}
	out.Reset()
	if err := run([]string{"remove", "-state-dir", stateDir, "-id", "cli-entry", "-max-free-pct", "0"}, &out); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !strings.Contains(out.String(), `"removed": true`) {
		t.Fatalf("remove output = %s", out.String())
	}
	// Invalid invocations fail closed.
	for _, args := range [][]string{
		nil, {"bogus"}, {"add", "-state-dir", stateDir}, {"remove", "-state-dir", stateDir},
		{"add", "-state-dir", stateDir, "-id", "bad", "-file", "no-equals"},
	} {
		if err := run(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted invalid args %v", args)
		}
	}
}

func TestQMCachePruneCommand(t *testing.T) {
	stateDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "slice.bin")
	if err := os.WriteFile(src, []byte("retention payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"add", "-state-dir", stateDir, "-id", "old-entry", "-file", "slice.bin=" + src, "-max-free-pct", "0"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("add: %v", err)
	}
	var out bytes.Buffer
	if err := run([]string{"prune", "-state-dir", stateDir, "-max-age", "0s", "-max-free-pct", "0"}, &out); err == nil {
		t.Fatal("accepted non-positive prune age")
	}
	// A tiny max-age keeps the fresh entry; a zero duration is rejected above.
	out.Reset()
	if err := run([]string{"prune", "-state-dir", stateDir, "-max-age", "1h", "-max-free-pct", "0"}, &out); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !strings.Contains(out.String(), `"evicted": []`) || !strings.Contains(out.String(), `"entries": 1`) {
		t.Fatalf("prune output = %s", out.String())
	}
}
