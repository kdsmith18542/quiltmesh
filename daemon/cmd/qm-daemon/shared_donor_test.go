package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func writeSharedDonorTestConfig(t *testing.T, path string, body map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// chatCatalogEntry returns a class=chat catalogue entry (the built-in list
// may also carry class=embedding models).
func chatCatalogEntry(t *testing.T, entries []catalog.Entry) catalog.Entry {
	t.Helper()
	for _, e := range entries {
		if e.Manifest.Model.Class != manifest.ClassEmbedding {
			return e
		}
	}
	t.Fatal("no class=chat catalogue entry")
	return catalog.Entry{}
}

func TestLoadSharedDonorConfigValidatesAndDefaults(t *testing.T) {
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := chatCatalogEntry(t, entries)
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 10}); err != nil {
		t.Fatal(err)
	}
	base := map[string]any{
		"schema":                  0,
		"relay_url":               "https://relay.example:443",
		"relay_ticket":            "relay-ticket-0123456789",
		"session_id":              "session-donor-0001",
		"model_id":                entry.ID,
		"manifest":                digest,
		"template_hash":           "sha256:" + strings.Repeat("ab", 32),
		"resource":                "gpu",
		"max_context_tokens":      1024,
		"max_batch_tokens":        64,
		"max_output_tokens":       256,
		"max_first_quantum_ms":    50,
		"first_quantum_ms":        2,
		"wait_deadline_ms":        0,
		"kv_layers":               2,
		"kv_heads":                2,
		"kv_head_dim":             32,
		"kv_dtype":                "f16",
		"execution_provider":      "cpu",
		"max_batch_output_tokens": 16,
	}
	cfgPath := filepath.Join(dir, "donor.json")
	writeSharedDonorTestConfig(t, cfgPath, base)
	plan, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantWeights := uint64(0)
	for _, f := range entry.Manifest.Files {
		wantWeights += f.Size
	}
	if plan.Manifest != digest || plan.ModelID != entry.ID || plan.ModelPath != modelPath ||
		plan.Resource != "gpu" || plan.WeightsBytes != wantWeights ||
		plan.ActivationPeakBytes != 64<<20 || plan.RuntimeOverheadBytes != 64<<20 ||
		plan.MaxBatchOutputTokens != 16 || plan.MaxContextTokens != 1024 ||
		plan.MaxFirstQuantum != 50e6 || plan.FirstQuantum != 2e6 {
		t.Fatalf("plan = %+v wantWeights=%d", plan, wantWeights)
	}
	spec := plan.specFor("lease-donor-0001", 32)
	if spec.LeaseID != "lease-donor-0001" || spec.Request.Resource != "gpu" ||
		spec.Request.MaxOutputTokens != 32 || spec.Limits.MaxOutputTokens != 256 || spec.Request.LeaseID != "lease-donor-0001" {
		t.Fatalf("spec = %+v", spec)
	}
	// Strict JSON rejects unknown fields/trailing data and missing model.
	badPath := filepath.Join(dir, "bad.json")
	bad := map[string]any{}
	for k, v := range base {
		bad[k] = v
	}
	bad["prompt"] = "QM-SHARED-DONOR-CANARY"
	writeSharedDonorTestConfig(t, badPath, bad)
	if _, err := loadSharedDonorConfig(badPath, entries, st, stageexec.Config{}, nil); err == nil {
		t.Fatal("accepted unknown shared donor config field")
	}
	raw, _ := json.Marshal(base)
	if err := os.WriteFile(badPath, append(raw, []byte(` {}`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSharedDonorConfig(badPath, entries, st, stageexec.Config{}, nil); err == nil {
		t.Fatal("accepted trailing shared donor config JSON")
	}
	// Plain HTTP relay and mismatched manifest fail closed.
	for name, mutate := range map[string]func(map[string]any){
		"http relay":        func(m map[string]any) { m["relay_url"] = "http://relay.example:443" },
		"missing model":     func(m map[string]any) { m["model_id"] = "missing-model" },
		"mismatched digest": func(m map[string]any) { m["manifest"] = "man:" + strings.Repeat("cd", 32) },
		"bad template":      func(m map[string]any) { m["template_hash"] = "sha256:short" },
		"bad kv":            func(m map[string]any) { m["kv_dtype"] = "f128" },
		"bad batch":         func(m map[string]any) { m["max_batch_tokens"] = 2048 },
		"bad output batch":  func(m map[string]any) { m["max_batch_output_tokens"] = 999 },
		"bad resource":      func(m map[string]any) { m["resource"] = "tpu" },
		"bad provider":      func(m map[string]any) { m["execution_provider"] = "tpu" },
		"bad schema":        func(m map[string]any) { m["schema"] = 1 },
	} {
		bad = map[string]any{}
		for k, v := range base {
			bad[k] = v
		}
		mutate(bad)
		writeSharedDonorTestConfig(t, cfgPath, bad)
		if _, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{}, nil); err == nil {
			t.Fatalf("accepted invalid shared donor config %q", name)
		}
	}
	// Optional queue config creates a bounded per-donor queue controller.
	queued := map[string]any{}
	for k, v := range base {
		queued[k] = v
	}
	queued["queue"] = map[string]any{
		"max_entries": 8, "max_per_session": 2, "max_active": 1,
		"rate_limit": 2, "rate_window_ms": 1000, "max_wait_ms": 5000,
		"ready_timeout_ms": 1000, "estimated_service_ms": 100, "poll_interval_ms": 10,
	}
	writeSharedDonorTestConfig(t, cfgPath, queued)
	priorityCalls := 0
	qplan, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{}, func(proof []byte) (uint64, bool) {
		priorityCalls++
		return 7, len(proof) == 1 && proof[0] == 9
	})
	if err != nil || qplan.Queue == nil || qplan.Queue.Stats().Total != 0 {
		t.Fatalf("queued shared donor plan = %+v err=%v", qplan, err)
	}
	joinMsg := func(req string, proof []byte) *sharedproto.Message {
		return &sharedproto.Message{
			Type: sharedproto.TypeQueueJoin, Man: digest, Req: req, Session: "session-priority-1",
			DeadlineMs: 5000, MaxTokens: 10, PriorityProof: proof,
		}
	}
	if ticket, _, err := qplan.Queue.Join(joinMsg("req-priority-01", []byte{9})); err != nil || ticket == nil || priorityCalls != 1 {
		t.Fatalf("priority queue join ticket=%+v calls=%d err=%v", ticket, priorityCalls, err)
	}
	if _, _, err := qplan.Queue.Join(joinMsg("req-priority-02", []byte{1})); !errors.Is(err, sharednode.ErrQueuePriority) {
		t.Fatalf("bad priority proof error = %v", err)
	}
	for name, qcfg := range map[string]map[string]any{
		"unknown queue field": {"bogus": 1},
		"max entries huge":    {"max_entries": 100000},
		"per session > max":   {"max_entries": 2, "max_per_session": 3},
		"negative wait":       {"max_wait_ms": -1},
		"rate window huge":    {"rate_limit": 1, "rate_window_ms": 1 << 40},
		"poll negative":       {"poll_interval_ms": -1, "estimated_service_ms": 100, "max_wait_ms": 1000},
	} {
		badQueue := map[string]any{}
		for k, v := range base {
			badQueue[k] = v
		}
		badQueue["queue"] = qcfg
		writeSharedDonorTestConfig(t, cfgPath, badQueue)
		if _, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{}, nil); err == nil {
			t.Fatalf("accepted invalid queue config %q", name)
		}
	}
	// Restore base config for the remaining checks.
	writeSharedDonorTestConfig(t, cfgPath, base)
	// Missing/not-downloaded model file fails startup validation.
	if err := os.Remove(modelPath); err != nil {
		t.Fatal(err)
	}
	writeSharedDonorTestConfig(t, cfgPath, base)
	if _, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{}, nil); err == nil {
		t.Fatal("accepted missing shared donor model file")
	}
}

func TestLoadSharedStageDonorConfigBindsSignedStageGraph(t *testing.T) {
	dir := t.TempDir()
	graph, err := onnx.SyntheticAddModel("x", "y", "i64", []int64{3})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(graph)
	graphSHA := hex.EncodeToString(sum[:])
	graphPath := filepath.Join(dir, "stage.onnx")
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{
		ID: "stage-model", Path: graphPath, Size: uint64(len(graph)), SHA256: graphSHA,
		Files: []store.LocalFile{{Path: graphPath, Size: uint64(len(graph)), SHA256: graphSHA}},
	}); err != nil {
		t.Fatal(err)
	}
	shape := []pipeline.ShapeDim{{Fixed: 3}}
	m := manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: "example/stage-unit", Family: "Test", Arch: "stage", Params: 1, ContextMax: 64},
		Variant: manifest.VariantInfo{Format: pipeline.VariantFormat, Name: "onnx", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files: []manifest.File{{Path: "stage.onnx", Size: uint64(len(graph)), SHA256: graphSHA,
			Sources: []string{"https://huggingface.co/example/stage-unit/stage.onnx"}}},
		Tiles:   []manifest.Tile{{Role: "stage", File: 0, Offset: 0, Length: uint64(len(graph)), ID: "tile:" + strings.Repeat("d", 64)}},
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
			Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat, AllowedCompression: []string{"none", "zstd"},
			Stages: []pipeline.Stage{{ID: "embed", GraphFile: "stage.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "x", DType: "i64", Shape: shape}},
				Outputs: []pipeline.TensorSpec{{Name: "y", DType: "i64", Shape: shape}},
				Ops:     []string{"Add"}, Compression: "zstd", MaxBatch: 4, ContextMax: 64}},
		},
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatal(err)
	}
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	entries := []catalog.Entry{{ID: "stage-model", Manifest: m}}
	base := map[string]any{
		"schema": 0, "relay_url": "https://relay.example:443", "relay_ticket": "relay-ticket-stage-001",
		"session_id": "session-stage-0001", "model_id": "stage-model", "manifest": digest, "stage": "embed",
		"resource": "cpu", "max_context_tokens": 16, "max_batch_tokens": 4, "max_output_tokens": 4,
		"max_first_quantum_ms": 50, "first_quantum_ms": 2,
		"kv_layers": 1, "kv_heads": 1, "kv_head_dim": 8, "kv_dtype": "f16",
		"execution_provider": "cpu",
	}
	cfgPath := filepath.Join(dir, "stage-donor.json")
	writeSharedDonorTestConfig(t, cfgPath, base)
	plan, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{ExecutorPath: os.Args[0]}, nil)
	if err != nil {
		t.Fatalf("valid stage config rejected: %v", err)
	}
	if plan.Stage != "embed" || plan.Compression != "zstd" || plan.StageRunner == nil || plan.routeStage() != "embed" ||
		plan.WeightsBytes != uint64(len(graph)) || plan.StageRunner.ID() != "embed" ||
		plan.StageRunner.EchoInput().Name != "x" {
		t.Fatalf("stage plan = %+v", plan)
	}
	for name, mutate := range map[string]func(map[string]any){
		"unknown stage": func(c map[string]any) { c["stage"] = "nope" },
		"bad bounds":    func(c map[string]any) { c["max_context_tokens"] = 128 },
		"gpu resource":  func(c map[string]any) { c["resource"] = "gpu" },
		"bad template":  func(c map[string]any) { c["template_hash"] = "sha256:short" },
		"bad provider":  func(c map[string]any) { c["execution_provider"] = "tpu" },
		"cuda without gpu resource": func(c map[string]any) {
			c["execution_provider"] = "cuda"
		},
	} {
		bad := map[string]any{}
		for k, v := range base {
			bad[k] = v
		}
		mutate(bad)
		writeSharedDonorTestConfig(t, cfgPath, bad)
		if _, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{ExecutorPath: os.Args[0]}, nil); err == nil {
			t.Fatalf("accepted invalid stage donor config %q", name)
		}
	}
	// Missing executor binary fails startup.
	writeSharedDonorTestConfig(t, cfgPath, base)
	if _, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{ExecutorPath: filepath.Join(dir, "missing-helper")}, nil); err == nil {
		t.Fatal("accepted missing stage executor binary")
	}
	// Accelerator stage donors must declare the GPU resource class.
	gpu := map[string]any{}
	for k, v := range base {
		gpu[k] = v
	}
	gpu["execution_provider"] = "cuda"
	gpu["resource"] = "gpu"
	writeSharedDonorTestConfig(t, cfgPath, gpu)
	// ...and are refused without the governor's GPU/VRAM monitor.
	if _, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{ExecutorPath: os.Args[0]}, nil); err == nil {
		t.Fatal("accepted a GPU stage donor with no resource monitor")
	}
	gpuPlan, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{ExecutorPath: os.Args[0], Tracker: nopStageTracker{}}, nil)
	if err != nil {
		t.Fatalf("valid cuda stage donor rejected: %v", err)
	}
	defer gpuPlan.Close()
	if gpuPlan.capsClass() != "gpu-small" || plan.capsClass() != "cpu-small" {
		t.Fatalf("caps classes = %q / %q", gpuPlan.capsClass(), plan.capsClass())
	}
}

type nopStageTracker struct{}

func (nopStageTracker) TrackProcess(string, int) error { return nil }
func (nopStageTracker) UntrackProcess(int)             {}

// chainDonorFixture is a catalogue model, an empty library and a chain donor
// config for a 16-layer model.
type chainDonorFixture struct {
	dir     string
	st      *store.Store
	entries []catalog.Entry
	entry   catalog.Entry
	cfg     map[string]any
}

func newChainDonorFixture(t *testing.T) *chainDonorFixture {
	t.Helper()
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := chatCatalogEntry(t, entries)
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	return &chainDonorFixture{dir: dir, st: st, entries: entries, entry: entry, cfg: map[string]any{
		"schema": 0, "mode": "chain",
		"relay_url": "https://relay.example:443", "relay_ticket": "relay-ticket-0123456789",
		"session_id": "session-donor-0001", "model_id": entry.ID,
		"template_hash":      "sha256:" + strings.Repeat("ab", 32),
		"max_context_tokens": 1024, "max_batch_tokens": 64, "max_output_tokens": 256,
		"max_first_quantum_ms": 50, "first_quantum_ms": 2,
		"kv_layers": 16, "kv_heads": 2, "kv_head_dim": 32, "kv_dtype": "f16",
	}}
}

func (f *chainDonorFixture) download(t *testing.T) string {
	t.Helper()
	path := filepath.Join(f.dir, "model.gguf")
	if err := os.WriteFile(path, []byte("fake model"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.st.MarkDownloaded(store.LocalModel{ID: f.entry.ID, Path: path, Size: 10}); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f *chainDonorFixture) load(t *testing.T) (*sharedDonorPlan, error) {
	t.Helper()
	path := filepath.Join(f.dir, "donor.json")
	writeSharedDonorTestConfig(t, path, f.cfg)
	return loadSharedDonorConfig(path, f.entries, f.st, stageexec.Config{}, nil)
}

func (f *chainDonorFixture) setup(t *testing.T, plan *sharedDonorPlan) {
	t.Helper()
	binary := filepath.Join(f.dir, "skippy")
	if err := os.WriteFile(binary, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	flags := chainFlags{Skippy: binary, Runtime: f.dir, PortBase: 20000}
	if err := plan.setupChain(flags, filepath.Join(f.dir, "state"), nil); err != nil {
		t.Fatal(err)
	}
}

type chainMeterController struct{ governor.Controller }

func (chainMeterController) TrackProcess(string, int) error { return nil }
func (chainMeterController) UntrackProcess(int)             {}

func TestChainDonorUsesGPURuntimeForGPUAssignments(t *testing.T) {
	for name, tc := range map[string]struct {
		resource governor.ResourceKind
		gpuDir   bool
		wantDir  string
		sel      string
	}{
		"cpu uses cpu runtime":                  {governor.ResourceCPU, true, "cpu", "cpu"},
		"gpu uses gpu runtime":                  {governor.ResourceGPU, true, "vulkan", "vulkan"},
		"gpu without gpu runtime keeps default": {governor.ResourceGPU, false, "cpu", "vulkan"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newChainDonorFixture(t)
			f.cfg["layer_start"], f.cfg["layer_end"] = 4, 12
			plan, err := f.load(t)
			if err != nil {
				t.Fatal(err)
			}
			plan.Resource = tc.resource
			binary := filepath.Join(f.dir, "skippy")
			if err := os.WriteFile(binary, nil, 0o700); err != nil {
				t.Fatal(err)
			}
			cpuDir, gpuDir := filepath.Join(f.dir, "cpu"), filepath.Join(f.dir, "vulkan")
			for _, d := range []string{cpuDir, gpuDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			flags := chainFlags{Skippy: binary, Runtime: cpuDir, PortBase: 20000}
			if tc.gpuDir {
				flags.GPURuntime = gpuDir
			}
			if err := plan.setupChain(flags, filepath.Join(f.dir, "state"), chainMeterController{}); err != nil {
				t.Fatal(err)
			}
			o := plan.Chain.options
			wantDir := cpuDir
			if tc.wantDir == "vulkan" {
				wantDir = gpuDir
			}
			if o.RuntimeDir != wantDir || o.Selection != tc.sel {
				t.Fatalf("runtime %q selection %q, want %q / %q", o.RuntimeDir, o.Selection, wantDir, tc.sel)
			}
			// The meter stops what it cannot measure, so only GPU work goes there.
			if metered := plan.Chain.tracker != nil; metered != (tc.resource == governor.ResourceGPU) {
				t.Fatalf("metered = %v", metered)
			}
			if tc.resource == governor.ResourceGPU && (!o.GPU || o.GPULayers != -1) {
				t.Fatalf("GPU options = %+v", o)
			}
		})
	}
}

func TestChainDonorRejectsMissingGPURuntime(t *testing.T) {
	f := newChainDonorFixture(t)
	f.cfg["layer_start"], f.cfg["layer_end"] = 4, 12
	plan, err := f.load(t)
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(f.dir, "skippy")
	if err := os.WriteFile(binary, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	flags := chainFlags{Skippy: binary, Runtime: f.dir, GPURuntime: filepath.Join(f.dir, "missing"), PortBase: 20000}
	if err := plan.setupChain(flags, filepath.Join(f.dir, "state"), nil); err == nil ||
		!strings.Contains(err.Error(), "skippy-gpu-runtime") {
		t.Fatalf("missing GPU runtime error = %v", err)
	}
}

func TestChainDonorWithoutTheModelNeedsARange(t *testing.T) {
	f := newChainDonorFixture(t)
	if _, err := f.load(t); err == nil {
		t.Fatal("accepted a chain donor with neither the model nor a range")
	}
}

func TestChainDonorWithARangeLoadsWithoutTheModel(t *testing.T) {
	f := newChainDonorFixture(t)
	f.cfg["layer_start"], f.cfg["layer_end"] = 4, 12
	plan, err := f.load(t)
	if err != nil {
		t.Fatal(err)
	}
	if plan.ModelPath != "" || plan.Chain.HeldStart != 4 || plan.Chain.HeldEnd != 12 {
		t.Fatalf("plan = %+v chain = %+v", plan, plan.Chain)
	}
	f.setup(t, plan)
	want := filepath.Join(f.dir, "state", "slices", strings.TrimPrefix(plan.Manifest, "man:"), f.entry.Manifest.Files[0].Path)
	if plan.Chain.Slice != want || plan.ModelPath != want || plan.Chain.options.Model != want {
		t.Fatalf("slice %q, model %q, worker model %q, want %q",
			plan.Chain.Slice, plan.ModelPath, plan.Chain.options.Model, want)
	}
	if got := plan.Chain.options.ModelSHA256; got == "" || got != f.entry.Manifest.Files[0].SHA256 {
		t.Fatalf("a slice is planned under digest %q, not the whole model's", got)
	}
}

func TestChainDonorWithTheModelAndARangeServesTheFullFile(t *testing.T) {
	f := newChainDonorFixture(t)
	path := f.download(t)
	f.cfg["layer_start"], f.cfg["layer_end"] = 4, 12
	plan, err := f.load(t)
	if err != nil {
		t.Fatal(err)
	}
	f.setup(t, plan)
	if plan.Chain.Slice != "" || plan.ModelPath != path || plan.Chain.options.Model != path ||
		plan.Chain.HeldStart != 4 || plan.Chain.HeldEnd != 12 {
		t.Fatalf("plan = %+v chain = %+v", plan, plan.Chain)
	}
	if got := plan.Chain.options.ModelSHA256; got == "" || got != f.entry.Manifest.Files[0].SHA256 {
		t.Fatalf("planned under digest %q, not the signed one", got)
	}
	offer := &sharedproto.Message{LayerStart: 0, LayerEnd: 4, ContextLen: 512, MaxSteps: 16}
	if _, code := plan.chainRequest("lease-1", offer); code != sharedproto.ErrCodeUnsupportedOp {
		t.Fatalf("code %q for layers outside the configured range", code)
	}
}

func TestChainDonorRefusesAWholeModelRange(t *testing.T) {
	for name, r := range map[string][2]int{
		"the whole model": {0, 16}, "past the model": {8, 17}, "empty": {8, 8},
		"reversed": {12, 4}, "no end": {4, 0},
	} {
		f := newChainDonorFixture(t)
		f.download(t)
		f.cfg["layer_start"], f.cfg["layer_end"] = r[0], r[1]
		if _, err := f.load(t); err == nil {
			t.Errorf("accepted range %q", name)
		}
	}
}

func TestChainDonorSliceNeedsASingleFileModel(t *testing.T) {
	f := newChainDonorFixture(t)
	f.cfg["layer_start"], f.cfg["layer_end"] = 4, 12
	for i := range f.entries {
		if f.entries[i].ID == f.entry.ID {
			files := f.entries[i].Manifest.Files
			f.entries[i].Manifest.Files = append(files[:len(files):len(files)], files[0])
		}
	}
	if _, err := f.load(t); err == nil {
		t.Fatal("accepted a slice of a model in several files")
	}
}

func TestRangeIsOnlyForChainDonors(t *testing.T) {
	for _, field := range []string{"layer_start", "layer_end"} {
		f := newChainDonorFixture(t)
		f.download(t)
		f.cfg["mode"] = "gen"
		f.cfg[field] = 4
		if _, err := f.load(t); err == nil {
			t.Errorf("accepted %s on a gen donor", field)
		}
	}
}

func TestDonorConfigNamesBackupRelays(t *testing.T) {
	f := newChainDonorFixture(t)
	f.cfg["layer_start"], f.cfg["layer_end"] = 4, 12
	f.cfg["backup_relay_urls"] = []string{"https://backup.example"}
	plan, err := f.load(t)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{plan.RelayURL, "https://backup.example"}; !slices.Equal(plan.Relays.urls, want) {
		t.Fatalf("relays = %v, want %v", plan.Relays.urls, want)
	}
	f.cfg["backup_relay_urls"] = []string{"http://backup.example"}
	if _, err := f.load(t); err == nil {
		t.Fatal("accepted a backup relay without TLS")
	}
}
