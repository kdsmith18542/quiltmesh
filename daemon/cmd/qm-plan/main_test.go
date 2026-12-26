package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/plan"
)

func TestRunWritesConsumablePlanAndSummary(t *testing.T) {
	dir := t.TempDir()
	profilePath := filepath.Join(dir, "profile.json")
	raw, err := json.Marshal(hardware.Profile{
		OS:            "linux",
		Arch:          "amd64",
		CPUCores:      8,
		RAMTotalBytes: 16 << 30,
		GPU:           "test-gpu",
		VRAMGb:        8,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profilePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(dir, "plan.json")
	var stdout, stderr bytes.Buffer
	err = run([]string{
		"-profile-json", profilePath,
		"-out", outPath,
		"-model-id", "qwen3-8b-q4km",
		"-context", "4096",
		"-needed-role", "embed",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run: %v stderr=%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "selected: qwen3-8b-q4km") ||
		!strings.Contains(stdout.String(), "draft=qwen3-0.6b-q8") ||
		!strings.Contains(stdout.String(), "wrote "+outPath) {
		t.Fatalf("stdout = %s", stdout.String())
	}
	if _, err := plan.LoadFile(outPath); err != nil {
		t.Fatalf("emitted plan is not consumable by -tile-plan: %v", err)
	}
}

func TestRunRejectsBadInputs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"-version"}, &stdout, &stderr); err != nil || !strings.Contains(stdout.String(), "qm-plan") {
		t.Fatalf("version err=%v out=%q", err, stdout.String())
	}
	if err := run([]string{"-profile-json", filepath.Join(t.TempDir(), "missing.json")}, &stdout, &stderr); err == nil {
		t.Fatal("accepted missing profile")
	}
	if err := run([]string{"extra"}, &stdout, &stderr); err == nil {
		t.Fatal("accepted positional argument")
	}
}
