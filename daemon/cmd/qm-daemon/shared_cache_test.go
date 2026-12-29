package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func cacheTestManifest(t *testing.T, id string, files map[string][]byte) manifest.Manifest {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	// Deterministic order for tiles.
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	m := manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: id, Family: "Test", Arch: "test", Params: 1, ContextMax: 1024},
		Variant: manifest.VariantInfo{Format: "gguf", Name: "test", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		License: manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true}, ContentLabels: []string{"general"},
	}
	for i, name := range names {
		data := files[name]
		sum := sha256.Sum256(data)
		m.Files = append(m.Files, manifest.File{
			Path: name, Size: uint64(len(data)), SHA256: hex.EncodeToString(sum[:]),
			Sources: []string{"https://huggingface.co/example/" + name},
		})
		tileID := "tile:" + strings.Repeat(hex.EncodeToString([]byte{byte('a' + i)}), 32)
		m.Tiles = append(m.Tiles, manifest.Tile{Role: "model", File: i, Offset: 0, Length: uint64(len(data)), ID: tileID})
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatalf("cache test manifest invalid: %v", err)
	}
	return m
}

func TestDonorSliceCachePopulatorPolicyVerificationAndActivity(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := cache.Open(cache.Config{Root: filepath.Join(stateDir, "cache"), MaxBytes: 1 << 20, MaxFreePct: 0})
	if err != nil {
		t.Fatal(err)
	}
	log, err := activity.Open(filepath.Join(stateDir, "activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.Disk.Enabled = true
	gov, err := governor.New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("verified-donor-slice-model")
	m := cacheTestManifest(t, "org/cached-model", map[string][]byte{"model.gguf": data})
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	entry := catalog.Entry{ID: "cached-model", Manifest: m}
	modelPath := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(modelPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: uint64(len(data)), SHA256: hex.EncodeToString(sum[:])}); err != nil {
		t.Fatal(err)
	}
	p := newDonorSliceCachePopulator([]catalog.Entry{entry}, st, mgr, gov, log)
	if err := p.populate(context.Background(), entry.ID); err != nil {
		t.Fatalf("populate cached donor slice: %v", err)
	}
	sliceID := cache.SliceEntryID(digest, "")
	cached, ok := mgr.Lookup(sliceID)
	if !ok || cached.Manifest != digest || len(cached.Files) != 1 || cached.Files[0].Name != "model.gguf" ||
		cached.Files[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("cached slice = %+v ok=%v", cached, ok)
	}
	events := log.List(10)
	if len(events) != 1 || events[0].Kind != "cache" || events[0].Outcome != "populated" ||
		events[0].Manifest != digest || events[0].Bytes != uint64(len(data)) {
		t.Fatalf("cache population events = %+v", events)
	}
	// Repeating is idempotent and touches the entry without duplicating it.
	if err := p.populate(context.Background(), entry.ID); err != nil {
		t.Fatalf("repeat populate: %v", err)
	}
	if len(mgr.List()) != 1 {
		t.Fatalf("repeat populate duplicated entries: %+v", mgr.List())
	}

	// StorageCache/Disk disabled skips population (no new cache entry/event).
	offEnv := env
	offEnv.Resources.Disk.Enabled = false
	if err := gov.SyncEnvelope(offEnv, now); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Remove(sliceID); err != nil {
		t.Fatal(err)
	}
	before := len(log.List(10))
	if err := p.populate(context.Background(), entry.ID); !errors.Is(err, errCachePopulationSkipped) {
		t.Fatalf("disabled disk populate error = %v", err)
	}
	if _, ok := mgr.Lookup(sliceID); ok || len(log.List(10)) != before {
		t.Fatalf("disabled disk populated cache or recorded event")
	}
	if err := gov.SyncEnvelope(env, now); err != nil {
		t.Fatal(err)
	}

	// A tampered local file fails hash verification and records metadata-only
	// failure without storing the bad file.
	badData := []byte("tampered-donor-slice-mod")
	badM := cacheTestManifest(t, "org/bad-model", map[string][]byte{"bad.gguf": badData})
	badEntry := catalog.Entry{ID: "bad-model", Manifest: badM}
	badPath := filepath.Join(dir, "bad.gguf")
	if err := os.WriteFile(badPath, []byte("tampered-donor-slice-xxx"), 0o600); err != nil {
		t.Fatal(err)
	}
	badSum := sha256.Sum256([]byte("tampered-donor-slice-xxx"))
	if err := st.MarkDownloaded(store.LocalModel{ID: badEntry.ID, Path: badPath, Size: uint64(len("tampered-donor-slice-xxx")), SHA256: hex.EncodeToString(badSum[:])}); err != nil {
		t.Fatal(err)
	}
	p.entries[badEntry.ID] = badEntry
	if err := p.populate(context.Background(), badEntry.ID); !errors.Is(err, cache.ErrSliceUnavailable) {
		t.Fatalf("tampered slice error = %v, want ErrSliceUnavailable", err)
	}
	badDigest, _ := manifest.Digest(&badM)
	events = log.List(10)
	foundFail := false
	for _, ev := range events {
		if ev.Kind == "cache" && ev.Outcome == "failed" && ev.Manifest == badDigest && ev.Reason == "verify_failed" {
			foundFail = true
		}
	}
	if !foundFail {
		t.Fatalf("tampered slice failure event missing: %+v", events)
	}
	if _, ok := mgr.Lookup(cache.SliceEntryID(badDigest, "")); ok {
		t.Fatal("tampered slice committed to cache")
	}
}

func TestLocalManifestPathsMapsMultiFileModels(t *testing.T) {
	dir := t.TempDir()
	modelDir := filepath.Join(dir, "models", "multi")
	if err := os.MkdirAll(modelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(modelDir, "part-a.gguf")
	b := filepath.Join(modelDir, "part-b.gguf")
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := &manifest.Manifest{Files: []manifest.File{{Path: "part-a.gguf"}, {Path: "part-b.gguf"}}}
	paths, err := localManifestPaths(m, store.LocalModel{Path: a, Files: []store.LocalFile{{Path: a}, {Path: b}}})
	if err != nil || paths["part-a.gguf"] != a || paths["part-b.gguf"] != b {
		t.Fatalf("multi-file paths = %+v err=%v", paths, err)
	}
	if _, err := localManifestPaths(m, store.LocalModel{Path: a, Files: []store.LocalFile{{Path: a}}}); !errors.Is(err, cache.ErrSliceUnavailable) {
		t.Fatalf("missing file paths error = %v", err)
	}
}

func TestDonorSliceCachePopulatorStageSlice(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := cache.Open(cache.Config{Root: filepath.Join(stateDir, "cache"), MaxBytes: 1 << 20, MaxFreePct: 0})
	if err != nil {
		t.Fatal(err)
	}
	log, err := activity.Open(filepath.Join(stateDir, "activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.Disk.Enabled = true
	gov, err := governor.New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	graph := []byte("verified-stage-graph")
	sum := sha256.Sum256(graph)
	graphSHA := hex.EncodeToString(sum[:])
	m := manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: "example/stage-cache", Family: "Test", Arch: "stage", Params: 1, ContextMax: 64},
		Variant: manifest.VariantInfo{Format: "onnx", Name: "onnx-stage", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files: []manifest.File{{
			Path: "stage.onnx", Size: uint64(len(graph)), SHA256: graphSHA,
			Sources: []string{"https://huggingface.co/example/stage-cache/stage.onnx"},
		}},
		Tiles: []manifest.Tile{{
			Role: "stage", File: 0, Offset: 0, Length: uint64(len(graph)), ID: "tile:" + strings.Repeat("e", 64),
		}},
		License: manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true}, ContentLabels: []string{"general"},
		Tokenizer: &manifest.TokenizerSpec{
			Format: manifest.TokenizerFormatHFBPE, TokenizerPath: "tokenizer.json", TemplatePath: "tokenizer_config.json",
			TemplateHash: manifest.TemplateHashForChatTemplate("{{ messages }}"),
			Files: []manifest.File{
				{Path: "tokenizer.json", Size: 10, SHA256: strings.Repeat("1", 64), Sources: []string{"https://huggingface.co/example/tokenizer.json"}},
				{Path: "tokenizer_config.json", Size: 20, SHA256: strings.Repeat("2", 64), Sources: []string{"https://huggingface.co/example/tokenizer_config.json"}},
			},
		},
		Pipeline: &pipeline.Descriptor{
			Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat, AllowedCompression: []string{"none"},
			Stages: []pipeline.Stage{{
				ID: "embed", GraphFile: "stage.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "x", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
				Outputs: []pipeline.TensorSpec{{Name: "y", DType: "i64", Shape: []pipeline.ShapeDim{{Fixed: 3}}}},
				Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 64,
			}},
		},
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatalf("stage cache manifest invalid: %v", err)
	}
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	entry := catalog.Entry{ID: "stage-cache", Manifest: m}
	graphPath := filepath.Join(dir, "stage.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: graphPath, Size: uint64(len(graph)), SHA256: graphSHA}); err != nil {
		t.Fatal(err)
	}
	p := newDonorSliceCachePopulator([]catalog.Entry{entry}, st, mgr, gov, log)
	if err := p.populateSlice(context.Background(), entry.ID, "embed"); err != nil {
		t.Fatalf("populate stage slice: %v", err)
	}
	stageID := cache.SliceEntryID(digest, "embed")
	cached, ok := mgr.Lookup(stageID)
	if !ok || cached.Manifest != digest || len(cached.Files) != 1 || cached.Files[0].Name != "stage.onnx" ||
		cached.Files[0].SHA256 != graphSHA || cached.Size != uint64(len(graph)) {
		t.Fatalf("cached stage slice = %+v ok=%v", cached, ok)
	}
	events := log.List(10)
	if len(events) != 1 || events[0].Kind != "cache" || events[0].Outcome != "populated" ||
		events[0].Manifest != digest || events[0].Bytes != uint64(len(graph)) {
		t.Fatalf("stage cache events = %+v", events)
	}
	// Unknown stage fails closed and records metadata-only failure.
	if err := p.populateSlice(context.Background(), entry.ID, "missing"); !errors.Is(err, cache.ErrSliceUnavailable) {
		t.Fatalf("missing stage error = %v", err)
	}
	events = log.List(10)
	if len(events) != 2 || events[0].Outcome != "failed" || events[0].Reason != "verify_failed" ||
		events[0].Manifest != digest {
		t.Fatalf("missing stage events = %+v", events)
	}
	// The asynchronous stage completion hook uses the same slice path.
	if _, err := mgr.Remove(stageID); err != nil {
		t.Fatal(err)
	}
	p.onStageComplete(context.Background(), entry.ID, "embed")
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, cached := mgr.Lookup(stageID)
		p.mu.Lock()
		idle := len(p.inflight) == 0
		p.mu.Unlock()
		if cached && idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("onStageComplete did not finish populating stage slice")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
