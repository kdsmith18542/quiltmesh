package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/fakesidecar"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/slice/slicetest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transfer"
)

type sliceGov struct {
	governor.Controller
	mu      sync.Mutex
	env     governor.Envelope
	metered bool
}

func (g *sliceGov) Envelope() governor.Envelope {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.env
}

func (g *sliceGov) change(edit func(*sliceGov)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	edit(g)
}

func (g *sliceGov) GuardsAllowed(guards governor.GuardState) (bool, governor.DenyReason) {
	return governor.EvaluateGuards(g.Envelope(), guards)
}

func (g *sliceGov) guards() governor.GuardState {
	g.mu.Lock()
	defer g.mu.Unlock()
	return governor.GuardState{IdleKnown: true, IdleFor: time.Hour, PowerKnown: true, MeteredKnown: true, Metered: g.metered}
}

// sliceFixture is a chain donor holding layers 1..3 of a four-layer model that
// a test server offers.
type sliceFixture struct {
	*chainDonorFixture
	data []byte
	man  manifest.Manifest
	plan *sharedDonorPlan
	gov  *sliceGov
	deps sliceDeps

	mu       sync.Mutex
	fetches  [][]manifest.Tile
	requests []string       // byte ranges asked of the server
	planned  int            // planner runs
	hashed   map[uint64]int // full hashes of each tile, by offset
	// onHash, if set, runs before each tile is hashed.
	onHash func()
}

func newSliceFixture(t *testing.T) *sliceFixture {
	t.Helper()
	return newNextNSliceFixture(t, 0)
}

// newNextNSliceFixture is newSliceFixture for a model that also has next-token
// prediction blocks.
func newNextNSliceFixture(t *testing.T, nextn int) *sliceFixture {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("slices are written on Linux and Windows only")
	}
	data, m := slicetest.ModelNextN(4, nextn)
	f := &sliceFixture{data: data, hashed: map[uint64]int{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rng := r.Header.Get("Range"); rng != "" {
			f.mu.Lock()
			f.requests = append(f.requests, rng)
			f.mu.Unlock()
		}
		http.ServeContent(w, r, "model.gguf", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)
	m.Files[0].Sources = []string{srv.URL + "/model.gguf"}

	base := newChainDonorFixture(t)
	base.entries = []catalog.Entry{{ID: "slicetest", Manifest: m}}
	base.cfg["model_id"], base.cfg["kv_layers"] = "slicetest", 4
	base.cfg["layer_start"], base.cfg["layer_end"] = 1, 3
	mgr, err := download.New(download.Config{
		Entries: base.entries, Store: base.st, ModelsDir: filepath.Join(base.dir, "models"),
		Transport: srv.Client().Transport, AllowHost: func(string) bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.Disk.MaxBytes = 1 << 30
	f.chainDonorFixture, f.man, f.gov = base, m, &sliceGov{env: env}
	f.plan, err = base.load(t)
	if err != nil {
		t.Fatal(err)
	}
	base.setup(t, f.plan)
	f.deps = sliceDeps{
		fetch: func(ctx context.Context, id, path string, tiles []manifest.Tile) error {
			f.mu.Lock()
			f.fetches = append(f.fetches, tiles)
			f.mu.Unlock()
			return mgr.FetchSliceTiles(ctx, id, path, tiles)
		},
		tensors: func(_ context.Context, _ skippy.Options, _, start, end uint64) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.planned++
			return tensorsOf(start, end), nil
		},
		verify: func(ctx context.Context, path string, tiles []manifest.Tile) ([]manifest.Tile, error) {
			if f.onHash != nil {
				f.onHash()
			}
			bad, err := download.VerifySliceTiles(ctx, path, tiles)
			if err == nil {
				f.mu.Lock()
				defer f.mu.Unlock()
				for _, tile := range tiles {
					f.hashed[tile.Offset]++
				}
			}
			return bad, err
		},
		gov: f.gov, guards: f.gov.guards,
		disk:       func(string) (uint64, uint64) { return 1 << 40, 1 << 39 },
		localModel: func(id string) (string, bool) { return usableLocalModel(base.st, id) },
	}
	return f
}

func tensorsOf(start, end uint64) []string {
	var out []string
	for i := start; i < end; i++ {
		out = append(out, "blk."+string(rune('0'+i))+".a", "blk."+string(rune('0'+i))+".b")
	}
	return out
}

func (f *sliceFixture) prepare() error {
	return f.plan.prepareSlice(context.Background(), f.deps)
}

func (f *sliceFixture) calls() [][]manifest.Tile {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.fetches)
}

// holds reports whether the slice has the model's bytes for a tile.
func (f *sliceFixture) holds(t *testing.T, tile manifest.Tile) bool {
	t.Helper()
	got, err := os.ReadFile(f.plan.Chain.Slice)
	if err != nil {
		t.Fatal(err)
	}
	end := tile.Offset + tile.Length
	return bytes.Equal(got[tile.Offset:end], f.data[tile.Offset:end])
}

func TestPrepareSliceFetchesHeaderThenItsTiles(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	calls := f.calls()
	if len(calls) != 2 || len(calls[0]) != 1 || calls[0][0].Role != "header" ||
		len(calls[1]) < 2 || len(calls[1]) >= len(f.man.Tiles) {
		t.Fatalf("fetches = %v", calls)
	}
	for _, tile := range calls[1] {
		if !f.holds(t, tile) {
			t.Fatalf("tile %s is not in the slice", tile.ID)
		}
	}
	// Two layers, each a 48 byte and a 96 byte tensor.
	if f.plan.Chain.RangeWeights != 2*(48+96) {
		t.Fatalf("range weights %d", f.plan.Chain.RangeWeights)
	}
}

func TestPreparedSliceIsNotSeeded(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(f.plan.Chain.Slice); err != nil || info.Size() == 0 {
		t.Fatalf("slice file: %v size=%v", err, info)
	}
	if locals := f.st.LocalModels(); len(locals) != 0 {
		t.Fatalf("prepared slice has local-model records: %+v", locals)
	}
	logPath := filepath.Join(f.dir, "cmds.log")
	scriptPath := fakeSidecar(t, f.dir, fakesidecar.Config{NameLog: logPath})
	svc, err := transfer.New(transfer.Config{
		Entries:     f.entries,
		Store:       f.st,
		SidecarPath: scriptPath,
		OnIdle:      func() bool { return true },
		OnMetered:   func() bool { return false },
		OnBattery:   func() bool { return false },
		Logf:        func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	settings := f.st.Donation()
	settings.SharedMode, settings.Seeding, settings.StorageCache = true, true, true
	settings.Paused = false
	settings.UploadCapPct = 10
	svc.ApplySettings(settings)
	deadline := time.Now().Add(4 * time.Second)
	for {
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), "set_rate\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sidecar did not receive set_rate; log=%q", raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	raw, _ := os.ReadFile(logPath)
	if strings.Contains(string(raw), "seed\n") {
		t.Fatalf("prepared slice was seeded: %q", raw)
	}
	if st := svc.SeedStatus(); st.Seeding != 0 || st.Starting != 0 {
		t.Fatalf("prepared slice has seed state: %+v", st)
	}
}

// A table read from disk is fetched with the slice but is not memory.
func TestPrepareSliceLeavesTheTableOutOfTheMemory(t *testing.T) {
	plain := newSliceFixture(t)
	if err := plain.prepare(); err != nil {
		t.Fatal(err)
	}
	f := newSliceFixture(t)
	f.plan.Chain.setTable(chainplan.Model{Table: &chainplan.Table{Tensor: "blk.1.b", Layer: 1}, TableBytes: 96})
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	if got, want := f.plan.Chain.RangeWeights, uint64(2*48+96); got != want {
		t.Errorf("range weights %d, want %d", got, want)
	}
	if got, want := f.plan.Chain.TotalWeights, plain.plan.Chain.TotalWeights-96; got != want {
		t.Errorf("total weights %d, want %d", got, want)
	}
	if got, want := f.calls()[1], plain.calls()[1]; len(got) != len(want) {
		t.Errorf("fetched %d tiles, want %d", len(got), len(want))
	}
}

func TestPrepareSliceRefusesWhenTheDiskLimitIsTooSmall(t *testing.T) {
	f := newSliceFixture(t)
	f.gov.change(func(g *sliceGov) { g.env.Resources.Disk.MaxBytes = 1 })
	err := f.prepare()
	if err == nil || !strings.Contains(err.Error(), "not enough disk space in your Shared mode limit") {
		t.Fatalf("err = %v", err)
	}
	if calls := f.calls(); len(calls) != 1 || len(calls[0]) != 1 || calls[0][0].Role != "header" {
		t.Fatalf("fetches = %v", calls)
	}
}

// Slices of other models use the same limit.
func TestPrepareSliceCountsOtherSlicesAgainstTheLimit(t *testing.T) {
	f := newSliceFixture(t)
	other := filepath.Join(filepath.Dir(filepath.Dir(f.plan.Chain.Slice)), "other", "other.gguf")
	if err := os.MkdirAll(filepath.Dir(other), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, bytes.Repeat([]byte{1}, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	f.gov.change(func(g *sliceGov) { g.env.Resources.Disk.MaxBytes = 1 << 20 })
	if err := f.prepare(); err == nil || !strings.Contains(err.Error(), "not enough disk space") {
		t.Fatalf("err = %v", err)
	}
}

// The disk keeps the share of free space the envelope names, whatever the
// Shared mode limit allows.
func TestPrepareSliceKeepsTheDisksFreeSpaceFloor(t *testing.T) {
	const total, floor = 1 << 20, (1 << 20) / 100 * 10
	f := newSliceFixture(t)
	free := uint64(floor)
	var asked string
	f.deps.disk = func(dir string) (uint64, uint64) {
		asked = dir
		return total, free
	}
	refused := func(fetches int) {
		t.Helper()
		err := f.prepare()
		if err == nil || !strings.Contains(err.Error(), "not enough free space on this disk") ||
			!strings.Contains(err.Error(), "10%") {
			t.Fatalf("err = %v", err)
		}
		if calls := f.calls(); len(calls) != fetches {
			t.Fatalf("fetches = %v", calls)
		}
	}
	refused(0) // not even the header fits
	if _, err := os.Stat(asked); err != nil {
		t.Fatalf("asked about %q: %v", asked, err)
	}
	// Room for the header and nothing more.
	free = floor + f.man.Tiles[0].Length
	fetch := f.deps.fetch
	f.deps.fetch = func(ctx context.Context, id, path string, tiles []manifest.Tile) error {
		defer func() { free = floor + 1 }()
		return fetch(ctx, id, path, tiles)
	}
	refused(1)

	f.deps.fetch = fetch
	free = total
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	// Nothing left to download, so a full disk does not stop serving.
	free = 0
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareSliceStopsOnAMeteredConnection(t *testing.T) {
	f := newSliceFixture(t)
	f.gov.change(func(g *sliceGov) { g.metered = true })
	if err := f.prepare(); !errors.Is(err, errSlicePaused) {
		t.Fatalf("err = %v", err)
	}
	if calls := f.calls(); len(calls) != 0 {
		t.Fatalf("fetches = %v", calls)
	}
}

func TestPrepareSliceCancelsWhenSharedModeIsSwitchedOff(t *testing.T) {
	f := newSliceFixture(t)
	// Sharing downloads keeps the envelope active without Shared mode.
	f.gov.change(func(g *sliceGov) { g.env.ShareDownloads, g.env.Resources.Network.Enabled = true, true })
	f.deps.fetch = func(ctx context.Context, _, _ string, _ []manifest.Tile) error {
		f.gov.change(func(g *sliceGov) { g.env.SharedMode = false })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("the fetch was not cancelled")
		}
	}
	if err := f.prepare(); !errors.Is(err, errSlicePaused) {
		t.Fatalf("err = %v", err)
	}
}

// At 0% nothing is fetched, but a slice that is complete still works.
func TestDownloadLimitOfZeroPausesFetchingOnly(t *testing.T) {
	f := newSliceFixture(t)
	limit := func(pct float64) {
		f.gov.change(func(g *sliceGov) { g.env.Resources.Network.DownPct = pct })
	}
	limit(0)
	err := f.prepare()
	if !errors.Is(err, errSlicePaused) || !errors.Is(err, errDownloadOff) || len(f.calls()) != 0 {
		t.Fatalf("err = %v, fetches = %v", err, f.calls())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if waitForSliceGuards(ctx, f.gov, f.gov.guards, err) {
		t.Fatal("waiting ended at 0%")
	}
	limit(5)
	if !waitForSliceGuards(context.Background(), f.gov, f.gov.guards, err) {
		t.Fatal("waiting did not end")
	}

	fetch := f.deps.fetch
	f.deps.fetch = func(ctx context.Context, _, _ string, _ []manifest.Tile) error {
		limit(0)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("the fetch was not cancelled")
		}
	}
	if err := f.prepare(); !errors.Is(err, errDownloadOff) {
		t.Fatalf("lowered during a fetch: %v", err)
	}

	f.deps.fetch = fetch
	limit(5)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	limit(0)
	if err := f.prepare(); err != nil {
		t.Fatalf("complete slice at 0%%: %v", err)
	}
}

func TestSliceIsRemovedOnceTheFullModelIsDownloaded(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(f.plan.Chain.Slice)
	full := f.download(t)
	if err := f.st.MarkDownloaded(store.LocalModel{ID: "slicetest", Path: full, Size: 10}); err != nil {
		t.Fatal(err)
	}
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	if f.plan.ModelPath != full || f.plan.Chain.options.Model != full || f.plan.Chain.Slice != "" {
		t.Fatalf("model %q, worker model %q, slice %q", f.plan.ModelPath, f.plan.Chain.options.Model, f.plan.Chain.Slice)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("slice directory remains: %v", err)
	}
}

// Deleting the model sends the donor back to a slice, whether it switched to
// the full model while running or started with it.
func TestDeletingTheModelGoesBackToASlice(t *testing.T) {
	for _, startsWithModel := range []bool{false, true} {
		name := "switched to the model"
		if startsWithModel {
			name = "started with the model"
		}
		t.Run(name, func(t *testing.T) {
			f := newSliceFixture(t)
			slicePath := f.plan.Chain.Slice
			full := f.download(t)
			mark := func() {
				t.Helper()
				if err := f.st.MarkDownloaded(store.LocalModel{ID: "slicetest", Path: full, Size: 10}); err != nil {
					t.Fatal(err)
				}
			}
			if startsWithModel {
				mark()
				plan, err := f.load(t)
				if err != nil {
					t.Fatal(err)
				}
				f.setup(t, plan)
				f.plan = plan
			} else {
				if err := f.prepare(); err != nil {
					t.Fatal(err)
				}
				mark()
			}
			if err := f.prepare(); err != nil {
				t.Fatal(err)
			}
			if f.plan.ModelPath != full {
				t.Fatalf("model %q", f.plan.ModelPath)
			}
			if err := f.st.RemoveLocal("slicetest"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(full); err != nil {
				t.Fatal(err)
			}
			if err := f.prepare(); err != nil {
				t.Fatal(err)
			}
			c := f.plan.Chain
			if c.Slice != slicePath || f.plan.ModelPath != slicePath || c.options.Model != slicePath {
				t.Fatalf("slice %q, model %q, worker model %q, want %q", c.Slice, f.plan.ModelPath, c.options.Model, slicePath)
			}
			calls := f.calls()
			for _, tile := range calls[len(calls)-1] {
				if !f.holds(t, tile) {
					t.Fatalf("tile %s is not in the slice", tile.ID)
				}
			}
		})
	}
}

func TestSetupRemovesTheSliceOfADownloadedModel(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(f.plan.Chain.Slice)
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	if err := f.st.MarkDownloaded(store.LocalModel{ID: "slicetest", Path: f.download(t), Size: 10}); err != nil {
		t.Fatal(err)
	}
	plan, err := f.load(t)
	if err != nil {
		t.Fatal(err)
	}
	f.setup(t, plan)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("slice directory remains: %v", err)
	}
}

// A slice of an earlier manifest would count against the disk limit for ever.
func TestSetupRemovesTheSlicesOfOtherManifests(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	current := f.plan.Chain.Slice
	slices := filepath.Dir(filepath.Dir(current))
	state := filepath.Dir(slices)
	old := filepath.Join(slices, "old-manifest", "old.gguf")
	// Neither a file beside the directories nor anything outside is touched.
	beside := filepath.Join(slices, "note")
	outside := filepath.Join(state, "elsewhere", "keep")
	linked := filepath.Join(slices, "link")
	for _, path := range []string{old, beside, outside} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Dir(outside), linked); err != nil {
		t.Fatal(err)
	}
	plan, err := f.load(t)
	if err != nil {
		t.Fatal(err)
	}
	f.setup(t, plan)
	if _, err := os.Stat(filepath.Dir(old)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old slice remains: %v", err)
	}
	for _, path := range []string{current, beside, outside} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRangeChangeDropsTilesNoLongerNeeded(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	old := f.calls()[1]
	leftover := filepath.Join(filepath.Dir(f.plan.Chain.Slice), "leftover")
	if err := os.WriteFile(leftover, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.plan.Chain.HeldStart, f.plan.Chain.HeldEnd = 3, 4
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	calls := f.calls()
	now := calls[len(calls)-1]
	record := download.SliceRecord(f.plan.Chain.Slice)
	if len(record) != len(now) {
		t.Fatalf("record %v, selection %v", record, now)
	}
	dropped := 0
	for _, tile := range old {
		if !slices.Contains(now, tile) {
			dropped++
			if record[tile.ID] || f.holds(t, tile) {
				t.Fatalf("tile %s is still in the slice", tile.ID)
			}
		}
	}
	if dropped == 0 {
		t.Fatal("the two ranges need the same tiles")
	}
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("slice directory was not rebuilt: %v", err)
	}
}

func TestPrepareSliceRefusesAWrongLayerCount(t *testing.T) {
	f := newSliceFixture(t)
	f.plan.KV.Layers = 8
	if err := f.prepare(); err == nil || !strings.Contains(err.Error(), "4 layers") {
		t.Fatalf("err = %v", err)
	}
	if calls := f.calls(); len(calls) != 1 {
		t.Fatalf("fetches = %v", calls)
	}
}

// Next-token prediction blocks are not layers of the chain.
func TestPrepareSliceAllowsNextTokenBlocks(t *testing.T) {
	f := newNextNSliceFixture(t, 1)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
}

func TestChainDonorSliceNeedsAGGUFModel(t *testing.T) {
	f := newSliceFixture(t)
	f.entries[0].Manifest.Variant.Format = "onnx"
	if _, err := f.load(t); err == nil || !strings.Contains(err.Error(), "GGUF") {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionDoesNotJoinWithABadSlice(t *testing.T) {
	f := newSliceFixture(t)
	var joins sync.Map
	relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		joins.Store(r.URL.Path, true)
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer relay.Close()
	f.plan.RelayURL = relay.URL
	fetch := f.deps.fetch
	f.deps.fetch = func(ctx context.Context, id, path string, tiles []manifest.Tile) error {
		if len(tiles) == 1 {
			return fetch(ctx, id, path, tiles)
		}
		// Claim to have the rest without writing it.
		f.mu.Lock()
		defer f.mu.Unlock()
		f.fetches = append(f.fetches, tiles)
		return nil
	}
	f.plan.Chain.deps = f.deps
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = runSharedChainDonorSession(ctx, f.plan, f.gov, f.gov.guards, key, nil, nil, relay.Client())
	if err == nil || !strings.Contains(err.Error(), "failed verification") {
		t.Fatalf("err = %v", err)
	}
	if calls := f.calls(); len(calls) != 3 {
		t.Fatalf("fetches = %v", calls)
	}
	joins.Range(func(path, _ any) bool {
		t.Errorf("joined the relay at %v", path)
		return true
	})
}

// startSliceDonor runs the donor loop on a plan whose fetch only counts, and
// returns the count.
func startSliceDonor(t *testing.T, f *sliceFixture) func() int {
	t.Helper()
	f.plan.ActivationPeakBytes, f.plan.RuntimeOverheadBytes = 1<<20, 1<<20
	f.gov.change(func(g *sliceGov) {
		g.env.SharePct = 50
		g.env.Resources.CPU.Enabled, g.env.Resources.RAM.Enabled = true, true
		g.env.Resources.RAM.MaxBytes = 1 << 34
	})
	if !sharedDonorActive(f.gov.Envelope(), f.plan) {
		t.Skip("machine memory is unmeasured")
	}
	var mu sync.Mutex
	count := 0
	f.deps.fetch = func(context.Context, string, string, []manifest.Tile) error {
		mu.Lock()
		defer mu.Unlock()
		count++
		return errors.New("source unavailable")
	}
	f.plan.Chain.deps = f.deps
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	startSharedDonor(ctx, f.plan, nil, f.gov, f.gov.guards, key, nil, nil, http.DefaultClient, nil, nil)
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

func TestDonorLoopWaitsBeforeRetryingARefusedSlice(t *testing.T) {
	count := startSliceDonor(t, newSliceFixture(t))
	time.Sleep(1500 * time.Millisecond)
	if n := count(); n != 1 {
		t.Fatalf("%d attempts", n)
	}
}

func TestDonorLoopResumesASliceWhenTheGuardsClear(t *testing.T) {
	f := newSliceFixture(t)
	f.gov.change(func(g *sliceGov) { g.metered = true })
	count := startSliceDonor(t, f)
	time.Sleep(500 * time.Millisecond)
	if n := count(); n != 0 {
		t.Fatalf("%d attempts on a metered connection", n)
	}
	f.gov.change(func(g *sliceGov) { g.metered = false })
	for deadline := time.Now().Add(5 * time.Second); count() == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the donor did not try again")
		}
	}
}

// hashedOnce checks that each of the tiles, and nothing else, was hashed once
// since the last call.
func (f *sliceFixture) hashedOnce(t *testing.T, tiles []manifest.Tile) {
	t.Helper()
	f.hashedTimes(t, tiles, 1)
}

// hashedAfterFetch is hashedOnce, except that the header was hashed before it
// was parsed and again once the fetch had written the other tiles.
func (f *sliceFixture) hashedAfterFetch(t *testing.T, tiles []manifest.Tile) {
	t.Helper()
	f.hashedTimes(t, tiles, 2)
}

func (f *sliceFixture) hashedTimes(t *testing.T, tiles []manifest.Tile, header int) {
	t.Helper()
	want := map[uint64]int{}
	for _, tile := range tiles {
		want[tile.Offset] = 1
		if tile.Role == "header" {
			want[tile.Offset] = header
		}
	}
	if !maps.Equal(f.hashed, want) {
		t.Fatalf("hashes by offset = %v, want %v", f.hashed, want)
	}
	f.hashed = map[uint64]int{}
}

// Idle sessions rotate, so a join of an untouched slice must cost nothing.
func TestLaterJoinOfAnUntouchedSliceDoesNotHashIt(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	f.hashedAfterFetch(t, f.calls()[1])
	requests := len(f.requests)
	weights := f.plan.Chain.RangeWeights
	for range 3 {
		if err := f.prepare(); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.hashed) != 0 {
		t.Fatalf("hashes by offset = %v", f.hashed)
	}
	if f.planned != 1 || len(f.requests) != requests || f.plan.Chain.RangeWeights != weights {
		t.Fatalf("%d planner runs, requests %v, range weights %d", f.planned, f.requests[requests:], f.plan.Chain.RangeWeights)
	}
}

func TestChangedSliceFileIsHashedAgain(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, path string, info os.FileInfo){
		"modification time": func(t *testing.T, path string, info os.FileInfo) {
			later := info.ModTime().Add(time.Second)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		},
		"another file of the same size and time": func(t *testing.T, path string, info os.FileInfo) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+".copy", data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path+".copy", info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".copy", path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSliceFixture(t)
			if err := f.prepare(); err != nil {
				t.Fatal(err)
			}
			tiles := f.calls()[1]
			f.hashed = map[uint64]int{}
			info, err := os.Stat(f.plan.Chain.Slice)
			if err != nil {
				t.Fatal(err)
			}
			change(t, f.plan.Chain.Slice, info)
			if err := f.prepare(); err != nil {
				t.Fatal(err)
			}
			f.hashedOnce(t, tiles)
		})
	}
}

// A fetch is followed by a full hash even if the file looks unchanged.
func TestSliceIsHashedAgainAfterAFetch(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	tiles := f.calls()[1]
	f.hashed = map[uint64]int{}
	path := f.plan.Chain.Slice
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Forget one tile, so that the next join fetches it.
	var ids []string
	for _, tile := range tiles[:len(tiles)-1] {
		ids = append(ids, tile.ID)
	}
	record, err := json.Marshal(ids)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".tiles", record, 0o600); err != nil {
		t.Fatal(err)
	}
	fetch := f.deps.fetch
	f.deps.fetch = func(ctx context.Context, id, path string, tiles []manifest.Tile) error {
		err := fetch(ctx, id, path, tiles)
		return errors.Join(err, os.Chtimes(path, info.ModTime(), info.ModTime()))
	}
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	f.hashedOnce(t, tiles)
}

func TestResumeAfterAPauseRedoesNothing(t *testing.T) {
	f := newSliceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hashes := 0
	f.onHash = func() {
		// Stop after the header, twice, and one more tile have been hashed.
		if hashes++; hashes == 4 {
			cancel()
		}
	}
	if err := f.plan.prepareSlice(ctx, f.deps); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(f.hashed) != 2 {
		t.Fatalf("hashes by offset = %v", f.hashed)
	}
	requests := len(f.requests)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	calls := f.calls()
	f.hashedAfterFetch(t, calls[len(calls)-1])
	if f.planned != 1 || len(f.requests) != requests {
		t.Fatalf("%d planner runs, requests %v", f.planned, f.requests[requests:])
	}
}

func TestLaterJoinRefetchesADamagedTile(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	tiles := f.calls()[1]
	victim := tiles[len(tiles)-1]
	file, err := os.OpenFile(f.plan.Chain.Slice, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteAt([]byte{f.data[victim.Offset] ^ 0xff}, int64(victim.Offset))
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	// Windows file timestamps have coarse clock ticks; force a distinct
	// modification time so the join must notice the changed file.
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(f.plan.Chain.Slice, later, later); err != nil {
		t.Fatal(err)
	}
	requests := len(f.requests)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	if got := f.requests[requests:]; len(got) != 1 || !f.holds(t, victim) || f.planned != 1 {
		t.Fatalf("%d planner runs, requests %v", f.planned, got)
	}
}

func TestSliceThatIsGoneIsPlannedAgain(t *testing.T) {
	f := newSliceFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	tiles := f.calls()[1]
	if err := os.Remove(f.plan.Chain.Slice); err != nil {
		t.Fatal(err)
	}
	f.hashed = map[uint64]int{}
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	f.hashedAfterFetch(t, tiles)
	for _, tile := range tiles {
		if !f.holds(t, tile) {
			t.Fatalf("tile %s is not in the slice", tile.ID)
		}
	}
	if f.planned != 2 {
		t.Fatalf("%d planner runs", f.planned)
	}
}
