package compiler

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/plan"
)

func testProfile(vramGB, ramGB float64, cores int) hardware.Profile {
	return hardware.Profile{
		OS:            "linux",
		Arch:          "amd64",
		CPUCores:      cores,
		RAMTotalBytes: uint64(ramGB * float64(1<<30)),
		GPU:           "test-gpu",
		VRAMGb:        vramGB,
	}
}

func loadCatalog(t *testing.T) []catalog.Entry {
	t.Helper()
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestCompileSelectsFittingModelDraftAndEmitsPlans(t *testing.T) {
	entries := loadCatalog(t)
	p, err := Compile(testProfile(8, 16, 8), entries, Request{
		ModelID:       "qwen3-8b-q4km",
		ContextTokens: 4096,
		NeededRoles:   []string{"embed", "layer/0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.ModelID != "qwen3-8b-q4km" || p.Estimate.Device != "gpu" || p.Estimate.TokensPerSec <= 0 ||
		p.Estimate.TPOTMs <= 0 || p.Estimate.FirstTokenSeconds <= 0 || p.Estimate.QualityLossPct != 0 {
		t.Fatalf("plan = %+v", p)
	}
	if p.DraftModelID != "qwen3-0.6b-q8" || !p.DraftFirst || p.DraftFirstTokenSeconds <= 0 ||
		p.DraftFirstTokenSeconds >= p.Estimate.FirstTokenSeconds {
		t.Fatalf("draft plan = %+v", p)
	}
	raw, err := json.Marshal(p.TilePlan)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := plan.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var selected, draft catalog.Entry
	for _, e := range entries {
		switch e.ID {
		case p.ModelID:
			selected = e
		case p.DraftModelID:
			draft = e
		}
	}
	selDigest, _ := manifest.Digest(&selected.Manifest)
	draftDigest, _ := manifest.Digest(&draft.Manifest)
	selSpec := loaded.SpecFor(selDigest)
	if len(selSpec.NeededRoles) != 2 || selSpec.Draft {
		t.Fatalf("selected tile plan = %+v", selSpec)
	}
	if draftSpec := loaded.SpecFor(draftDigest); !draftSpec.Draft {
		t.Fatalf("draft tile plan = %+v", draftSpec)
	}
	selP := plan.Priorities(selected.Manifest.Tiles, selSpec)
	needNeeded := false
	for _, p := range selP {
		if p == plan.PriorityNeeded {
			needNeeded = true
		}
	}
	if selP[0] != plan.PriorityHeader || !needNeeded || selP[len(selP)-1] != plan.PriorityRest {
		t.Fatalf("selected priorities = %v", selP)
	}
	draftP := plan.Priorities(draft.Manifest.Tiles, plan.Spec{Draft: true})
	if draftP[0] != plan.PriorityHeader || draftP[1] != plan.PriorityDraft {
		t.Fatalf("draft priorities = %v", draftP)
	}
}

func TestCompileFallsBackWhenLargeModelDoesNotFit(t *testing.T) {
	entries := loadCatalog(t)
	p, err := Compile(testProfile(2, 4, 4), entries, Request{})
	if err != nil {
		t.Fatal(err)
	}
	if p.ModelID != "qwen3-0.6b-q8" || p.Estimate.Device != "gpu" || p.DraftModelID != "" {
		t.Fatalf("fallback plan = %+v", p)
	}
	cpu, err := Compile(testProfile(0, 4, 8), entries, Request{ModelID: "Qwen/Qwen3-0.6B-GGUF"})
	if err != nil {
		t.Fatal(err)
	}
	if cpu.ModelID != "qwen3-0.6b-q8" || cpu.Estimate.Device != "cpu" || cpu.Estimate.TokensPerSec <= 0 {
		t.Fatalf("cpu plan = %+v", cpu)
	}
}

func TestCompileRejectsNoFitBadContextAndQualityLoss(t *testing.T) {
	entries := loadCatalog(t)
	if _, err := Compile(testProfile(0, 1, 2), entries, Request{ModelID: "qwen3-8b-q4km"}); !errors.Is(err, ErrNoEligibleModel) {
		t.Fatalf("too-small hardware error = %v", err)
	}
	if _, err := Compile(testProfile(8, 16, 8), entries, Request{ContextTokens: 1_000_000}); !errors.Is(err, ErrNoEligibleModel) {
		t.Fatalf("oversized context error = %v", err)
	}
	// Force a preview variant's claimed quality far below its reference.
	bad := entries
	for i := range bad {
		bad[i].Manifest.Variant.Quality.Score = 5
		bad[i].Manifest.Variant.Quality.RefScore = 10
	}
	if _, err := Compile(testProfile(16, 32, 16), bad, Request{}); !errors.Is(err, ErrNoEligibleModel) {
		t.Fatalf("quality-loss filter error = %v", err)
	}
	p, err := Compile(testProfile(16, 32, 16), bad, Request{MaxQualityLossPct: 50})
	if err != nil || p.Estimate.QualityLossPct != 50 {
		t.Fatalf("relaxed quality plan = %+v err=%v", p, err)
	}
}

func TestCompilePicksTheLargestModelThatFits(t *testing.T) {
	p, err := Compile(testProfile(8, 16, 8), loadCatalog(t), Request{})
	if err != nil {
		t.Fatal(err)
	}
	if p.ModelID != "qwen3.5-9b-q4km" || p.Estimate.Device != "gpu" || p.DraftModelID != "" {
		t.Fatalf("plan = %+v", p)
	}
}

func TestSummaryIsMetadataOnly(t *testing.T) {
	entries := loadCatalog(t)
	p, err := Compile(testProfile(8, 16, 8), entries, Request{ModelID: "qwen3-8b-q4km"})
	if err != nil {
		t.Fatal(err)
	}
	summary := p.Summary()
	for _, want := range []string{"selected:", "qwen3-8b-q4km", "tokens_per_sec=", "draft=qwen3-0.6b-q8"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary = %q, missing %q", summary, want)
		}
	}
}
