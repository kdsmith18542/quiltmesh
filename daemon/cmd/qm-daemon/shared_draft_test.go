package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

// withDraft gives the fixture's plan a draft: the test model again, whole.
func (f *sliceFixture) withDraft() *donorDraft {
	dir := filepath.Join(filepath.Dir(f.plan.Chain.sliceDir), "draft-test")
	d := &donorDraft{
		Draft: chainplan.Draft{ID: "slicetest", Tiles: f.man.Tiles, Disk: uint64(len(f.data)), Memory: 100},
		tiles: tileFile{modelID: "slicetest", dir: dir, path: filepath.Join(dir, "draft.gguf")},
	}
	f.plan.Chain.draft = d
	return d
}

func TestDraftIsFetchedWholeAfterTheSlice(t *testing.T) {
	f := newSliceFixture(t)
	d := f.withDraft()
	if f.plan.Chain.draftPath() != "" {
		t.Fatal("a draft is used before it is fetched")
	}
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(f.plan.Chain.draftPath())
	if err != nil || !bytes.Equal(got, f.data) {
		t.Fatalf("draft of %d bytes, %v; want the %d of the model", len(got), err, len(f.data))
	}
	if f.plan.Chain.Slice == d.tiles.path || f.plan.Chain.RangeWeights == 0 {
		t.Error("the draft took the place of the slice")
	}
	hashed := f.hashed[0]
	if err := f.prepare(); err != nil || f.hashed[0] != hashed {
		t.Errorf("the next join hashed the header %d more times, %v", f.hashed[0]-hashed, err)
	}
}

func TestDonorServesWithoutADraftItCannotFetch(t *testing.T) {
	f := newSliceFixture(t)
	d, fetch := f.withDraft(), f.deps.fetch
	f.deps.fetch = func(ctx context.Context, id, path string, tiles []manifest.Tile) error {
		if path == d.tiles.path {
			return errors.New("no source")
		}
		return fetch(ctx, id, path, tiles)
	}
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	if f.plan.Chain.RangeWeights == 0 || f.plan.Chain.draftPath() != "" || f.plan.Chain.draftMemory() != 0 {
		t.Error("the plan does not serve its layers alone")
	}
}

func TestDraftKeepsToTheDiskLimit(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	d := f.withDraft()
	f.gov.change(func(g *sliceGov) { g.env.Resources.Disk.MaxBytes = d.Disk })
	calls := len(f.calls())
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	if f.plan.Chain.draftPath() != "" || len(f.calls()) != calls+1 { // the slice's own check
		t.Errorf("the draft was fetched over the limit: %d fetches", len(f.calls())-calls)
	}
}

func TestDraftDownloadPauses(t *testing.T) {
	f := newSliceFixture(t)
	d, fetch := f.withDraft(), f.deps.fetch
	f.deps.fetch = func(ctx context.Context, id, path string, tiles []manifest.Tile) error {
		if path == d.tiles.path {
			f.gov.change(func(g *sliceGov) { g.metered = true })
			<-ctx.Done()
			return ctx.Err()
		}
		return fetch(ctx, id, path, tiles)
	}
	if err := f.prepare(); !errors.Is(err, errSlicePaused) {
		t.Fatalf("err = %v", err)
	}
	f.gov.change(func(g *sliceGov) { g.metered = false })
	f.deps.fetch = fetch
	if err := f.prepare(); err != nil || f.plan.Chain.draftPath() == "" {
		t.Fatalf("no draft after the pause: %v", err)
	}
}

func TestSetupDraft(t *testing.T) {
	f := newSliceFixture(t)
	if f.plan.Chain.draft != nil {
		t.Error("a draft is on by default")
	}
	c := &chainPlan{HeldEnd: 18, slicePath: "/x"}
	if err := c.setupDraft("qwen3-8b-q4km", t.TempDir()); err != nil || c.draftMemory() == 0 {
		t.Fatalf("no draft for the first layers: %v", err)
	}
	for name, plan := range map[string]*chainPlan{
		"later layers": {HeldStart: 18, HeldEnd: 36, slicePath: "/x"},
		"no range":     {slicePath: "/x"},
	} {
		if err := plan.setupDraft("qwen3-8b-q4km", t.TempDir()); err != nil || plan.draft != nil {
			t.Errorf("%s: a draft, %v", name, err)
		}
	}
	if err := c.setupDraft("glm-4.7-flash-q4km", t.TempDir()); err != nil || c.draft != nil {
		t.Errorf("a draft for a model without one, %v", err)
	}
}

func TestSetupKeepsTheDraftOfTheModel(t *testing.T) {
	root := t.TempDir()
	current, draft, old := filepath.Join(root, "a"), filepath.Join(root, "draft-b"), filepath.Join(root, "draft-c")
	for _, d := range []string{current, draft, old} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	pruneSlices(current, draft)
	for d, want := range map[string]bool{current: true, draft: true, old: false} {
		if _, err := os.Stat(d); (err == nil) != want {
			t.Errorf("%s kept = %v", filepath.Base(d), err == nil)
		}
	}
}

func TestDraftIsOnlyAdmittedWhereItFits(t *testing.T) {
	c := &chainPlan{draft: &donorDraft{Draft: chainplan.Draft{Memory: 100}}}
	path := "/draft"
	c.draft.path.Store(&path)
	first, later := &sharedproto.Message{LayerEnd: 4}, &sharedproto.Message{StageIndex: 1, LayerStart: 4, LayerEnd: 8}
	for _, tc := range []struct {
		offer *sharedproto.Message
		limit uint64
		draft string
		ok    bool
	}{{first, 1100, path, true}, {first, 1099, "", true}, {first, 999, "", false}, {later, 5000, "", true}} {
		draft, ok := c.admitWithDraft(tc.offer, governor.AdmissionRequest{WeightsBytes: 1000},
			func(r governor.AdmissionRequest) bool { return r.WeightsBytes <= tc.limit })
		if draft != tc.draft || ok != tc.ok {
			t.Errorf("stage %d within %d: %q, %v", tc.offer.StageIndex, tc.limit, draft, ok)
		}
	}
}

// A donor whose share no longer holds the draft starts again without it.
func TestLoweringTheShareDropsTheDraftFirst(t *testing.T) {
	f := newAutoFixture(t)
	need := autoModel.RunCost(0, 4)
	f.mem = need + 100
	build := f.a.build
	drafted := 0
	f.a.build = func(run tracker.AssignRun, m chainplan.Model, res governor.ResourceKind, loaded func(error)) (*sharedDonorPlan, error) {
		p, err := build(run, m, res, loaded)
		if f.mem >= need+100 {
			drafted++
			p.Chain.draft = &donorDraft{Draft: chainplan.Draft{Memory: 100, Disk: 7}}
		}
		return p, err
	}
	f.step()
	if drafted != 1 || f.a.Status().Bytes != autoModel.RunDisk(0, 4)+7 {
		t.Fatalf("drafted %d, status %+v", drafted, f.a.Status())
	}
	f.mem = need
	f.step()
	if _, started, live := f.counts(); started != 2 || live != 1 || drafted != 1 {
		t.Fatalf("started %d, live %d, drafted %d", started, live, drafted)
	}
	f.step()
	if _, started, _ := f.counts(); started != 2 {
		t.Fatalf("started %d times", started)
	}
}
