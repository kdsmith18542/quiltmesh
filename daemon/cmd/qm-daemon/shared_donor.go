package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/compression"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

const maxSharedDonorConfigBytes = 1 << 20

var sha256HashRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// sharedDonorFile is the strict operator configuration for one production
// Shared-mode donor session over a sharednet HTTPS relay endpoint.
type sharedDonorFile struct {
	Schema   int    `json:"schema"`
	RelayURL string `json:"relay_url"`
	// BackupRelayURLs are used in this order while relay_url does not answer.
	// The donor announces the relay it is on, so they need a tracker.
	BackupRelayURLs      []string `json:"backup_relay_urls,omitempty"`
	RelayTicket          string   `json:"relay_ticket"`
	SessionID            string   `json:"session_id"`
	ModelID              string   `json:"model_id"`
	Manifest             string   `json:"manifest,omitempty"`
	TemplateHash         string   `json:"template_hash"`
	Resource             string   `json:"resource,omitempty"`
	MaxContextTokens     uint64   `json:"max_context_tokens"`
	MaxBatchTokens       uint64   `json:"max_batch_tokens"`
	MaxOutputTokens      uint64   `json:"max_output_tokens"`
	MaxFirstQuantumMs    int64    `json:"max_first_quantum_ms"`
	FirstQuantumMs       int64    `json:"first_quantum_ms"`
	WaitDeadlineMs       int64    `json:"wait_deadline_ms,omitempty"`
	WeightsBytes         uint64   `json:"weights_bytes,omitempty"`
	KVLayers             uint64   `json:"kv_layers"`
	KVHeads              uint64   `json:"kv_heads"`
	KVHeadDim            uint64   `json:"kv_head_dim"`
	KVDtype              string   `json:"kv_dtype"`
	ActivationPeakBytes  uint64   `json:"activation_peak_bytes,omitempty"`
	RuntimeOverheadBytes uint64   `json:"runtime_overhead_bytes,omitempty"`
	MaxBatchOutputTokens int      `json:"max_batch_output_tokens,omitempty"`
	// Stage optionally runs one signed pipeline stage via the ONNX stage
	// executor instead of the whole-model llama-server path.
	Stage string `json:"stage,omitempty"`
	// Mode selects the session kind: "" or "gen" (whole-model chat, default),
	// "embedding" (one pooled embed forward, SPEC §10.4) or "chain" (a range of
	// layers in a Skippy chain). Incompatible with Stage.
	Mode string `json:"mode,omitempty"`
	// LayerStart and LayerEnd name the layers a chain donor holds; both zero
	// means no range.
	LayerStart uint64 `json:"layer_start,omitempty"`
	LayerEnd   uint64 `json:"layer_end,omitempty"`
	// ExecutionProvider optionally pins the stage provider policy; only
	// "cpu" is accepted (GPU/accelerator requests fail closed).
	ExecutionProvider string `json:"execution_provider,omitempty"`
	// Queue optionally enables the bounded donor queue/rate/fairness limiter.
	Queue *sharedDonorQueueFile `json:"queue,omitempty"`
}

type sharedDonorQueueFile struct {
	MaxEntries         int   `json:"max_entries,omitempty"`
	MaxPerSession      int   `json:"max_per_session,omitempty"`
	MaxActive          int   `json:"max_active,omitempty"`
	RateLimit          int   `json:"rate_limit,omitempty"`
	RateWindowMs       int64 `json:"rate_window_ms,omitempty"`
	MaxWaitMs          int64 `json:"max_wait_ms,omitempty"`
	ReadyTimeoutMs     int64 `json:"ready_timeout_ms,omitempty"`
	EstimatedServiceMs int64 `json:"estimated_service_ms,omitempty"`
	PollIntervalMs     int64 `json:"poll_interval_ms,omitempty"`
}

type sharedDonorPlan struct {
	RelayURL             string // the one of Relays in use
	Relays               donorRelays
	RelayTicket          string
	SessionID            string
	ModelID              string
	ModelPath            string
	Manifest             string
	TemplateHash         string
	Resource             governor.ResourceKind
	MaxContextTokens     uint64
	MaxBatchTokens       uint64
	MaxOutputTokens      uint64
	MaxFirstQuantum      time.Duration
	FirstQuantum         time.Duration
	WaitDeadline         time.Duration
	WeightsBytes         uint64
	KV                   governor.KVConfig
	ActivationPeakBytes  uint64
	RuntimeOverheadBytes uint64
	MaxBatchOutputTokens int
	Stage                string
	// Mode is "gen" (default), "embedding" or "chain".
	Mode        string
	Chain       *chainPlan
	Pooling     string
	OutputDim   int
	MaxSeqLen   uint32
	Normalize   bool
	Compression string
	StageRunner *stageexec.Stage
	Queue       *sharednode.QueueController
	Cache       *donorSliceCachePopulator
}

// Close releases the persistent stage helper process (if any) when the
// daemon shuts down. It is nil-safe.
func (p *sharedDonorPlan) Close() {
	if p != nil && p.StageRunner != nil {
		p.StageRunner.Close()
	}
}

// capsClass is the coarse capability class a donor advertises in route
// hints and grants.
func (p *sharedDonorPlan) capsClass() string {
	if p != nil && p.Resource == governor.ResourceGPU {
		return "gpu-small"
	}
	return "cpu-small"
}

func (p *sharedDonorPlan) routeStage() string {
	if p != nil && p.Stage != "" {
		return p.Stage
	}
	if p != nil && p.Mode == "chain" {
		return tracker.ChainStageID
	}
	return "model"
}

func loadSharedDonorConfig(path string, entries []catalog.Entry, st *store.Store, stageCfg stageexec.Config, priorityVerifier sharednode.PriorityVerifier) (*sharedDonorPlan, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("empty shared donor config path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxSharedDonorConfigBytes {
		return nil, errors.New("shared donor config must be a bounded regular JSON file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg sharedDonorFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, errors.New("invalid shared donor config JSON")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing data after shared donor config")
	}
	return buildSharedDonorPlan(cfg, entries, st, stageCfg, priorityVerifier)
}

// hostingConfined refuses to host for others if the governor reports that it
// could not limit this daemon's files or sockets. A daemon that runs without
// the governor has no report, and whoever runs it confines it.
func hostingConfined(report string) error {
	if strings.TrimSpace(report) == "" {
		return nil
	}
	var r supervisor.Report
	if err := json.Unmarshal([]byte(report), &r); err != nil {
		return fmt.Errorf("shared donor: sandbox report: %w", err)
	}
	if missing := r.Unconfined(); missing != "" {
		return fmt.Errorf("shared donor: this system does not enforce %s, so it cannot host for others", missing)
	}
	return nil
}

// buildSharedDonorPlan checks a donor's settings against the catalogue.
func buildSharedDonorPlan(cfg sharedDonorFile, entries []catalog.Entry, st *store.Store, stageCfg stageexec.Config, priorityVerifier sharednode.PriorityVerifier) (*sharedDonorPlan, error) {
	if err := hostingConfined(os.Getenv("QUILTMESH_SANDBOX_REPORT")); err != nil {
		return nil, err
	}
	cfg.Stage = strings.TrimSpace(cfg.Stage)
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Schema != 0 || strings.TrimSpace(cfg.ModelID) == "" {
		return nil, errors.New("invalid shared donor config fields")
	}
	switch cfg.Mode {
	case "", "gen":
		cfg.Mode = "gen"
	case "embedding":
		if cfg.Stage != "" {
			return nil, errors.New("shared donor embedding mode is incompatible with stage")
		}
	case "chain":
		if cfg.Stage != "" {
			return nil, errors.New("shared donor chain mode is incompatible with stage")
		}
	default:
		return nil, errors.New("shared donor mode must be gen, embedding or chain")
	}
	ranged := cfg.LayerStart != 0 || cfg.LayerEnd != 0
	if ranged {
		if cfg.Mode != "chain" {
			return nil, errors.New("shared donor layer_start and layer_end need chain mode")
		}
		if err := chainplan.ValidateRun(cfg.KVLayers, cfg.LayerStart, cfg.LayerEnd); err != nil {
			return nil, errors.New("shared donor layer range must name some of the model's layers, not all of them")
		}
	}
	if cfg.Stage == "" {
		if !sha256HashRE.MatchString(cfg.TemplateHash) {
			return nil, errors.New("invalid shared donor config fields")
		}
	} else if !validStageID(cfg.Stage) || (cfg.TemplateHash != "" && !sha256HashRE.MatchString(cfg.TemplateHash)) {
		return nil, errors.New("invalid shared donor stage config fields")
	}
	for _, relayURL := range append([]string{cfg.RelayURL}, cfg.BackupRelayURLs...) {
		if _, err := sharednet.NewEndpoint(sharednet.EndpointConfig{
			RelayURL: relayURL, RelayTicket: cfg.RelayTicket, SessionID: cfg.SessionID, Role: relaywire.RoleDonor,
		}); err != nil {
			return nil, fmt.Errorf("shared donor relay config: %w", err)
		}
	}
	var entry *catalog.Entry
	for i := range entries {
		if entries[i].ID == cfg.ModelID {
			entry = &entries[i]
			break
		}
	}
	if entry == nil {
		return nil, errors.New("shared donor model is not in the catalogue")
	}
	loop := chainplan.LoopFor(entry.ID)
	if loop != nil && ranged {
		if err := chainplan.ValidateRunLoop(cfg.KVLayers, cfg.LayerStart, cfg.LayerEnd, loop); err != nil {
			return nil, errors.New("shared donor layer range must name some of the model's layers, not all of them")
		}
	}
	local, ok := st.LocalModel(cfg.ModelID)
	var localErr error
	if !ok || strings.TrimSpace(local.Path) == "" {
		localErr = errors.New("shared donor model is not downloaded locally")
	} else if _, usable := usableLocalModel(st, cfg.ModelID); !usable {
		localErr = errors.New("shared donor local model file is unavailable")
	}
	// A chain donor with a layer range can do without the whole model.
	if localErr != nil {
		if !ranged {
			return nil, localErr
		}
		if len(entry.Manifest.Files) != 1 {
			return nil, errors.New("shared donor layer range needs a single-file model")
		}
		if entry.Manifest.Variant.Format != "gguf" {
			return nil, errors.New("shared donor layer range needs a GGUF model")
		}
		local = store.LocalModel{}
	}
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil || !strings.HasPrefix(digest, "man:") {
		return nil, errors.New("shared donor manifest digest unavailable")
	}
	if cfg.Manifest != "" && cfg.Manifest != digest {
		return nil, errors.New("shared donor manifest does not match catalogue model")
	}
	var pooling string
	var outputDim, maxSeqLen int
	var normalize bool
	if cfg.Mode == "embedding" {
		if entry.Manifest.Model.Class != manifest.ClassEmbedding {
			return nil, errors.New("shared donor embedding mode requires a class=embedding model")
		}
		pooling = strings.TrimSpace(entry.Manifest.Model.Pooling)
		switch pooling {
		case manifest.PoolingMean, manifest.PoolingCLS, manifest.PoolingLast, manifest.PoolingMax:
		default:
			return nil, errors.New("shared donor embedding model has no signed pooling")
		}
		if entry.Manifest.Model.OutputDim == 0 || entry.Manifest.Model.MaxSeqLen == 0 {
			return nil, errors.New("shared donor embedding model needs output_dim and max_seq_len")
		}
		outputDim = int(entry.Manifest.Model.OutputDim)
		maxSeqLen = int(entry.Manifest.Model.MaxSeqLen)
		normalize = entry.Manifest.Model.Normalize
	} else if entry.Manifest.Model.Class == manifest.ClassEmbedding {
		return nil, errors.New("shared donor gen mode requires a class=chat model")
	}
	resource := governor.ResourceCPU
	switch strings.ToLower(strings.TrimSpace(cfg.Resource)) {
	case "", "cpu":
		resource = governor.ResourceCPU
	case "gpu":
		resource = governor.ResourceGPU
	default:
		return nil, errors.New("shared donor resource must be cpu or gpu")
	}
	provider, ok := stageexec.NormalizeExecutionProvider(cfg.ExecutionProvider)
	if !ok {
		return nil, errors.New("unsupported shared execution provider")
	}
	cfg.ExecutionProvider = provider
	// A stage donor's governor resource class must match the ONNX provider:
	// CPU stages run under the CPU envelope; accelerator stages declare GPU.
	if cfg.Stage != "" {
		if stageexec.IsAcceleratorProvider(provider) && resource != governor.ResourceGPU {
			return nil, errors.New("shared stage donor with accelerator provider requires gpu resource")
		}
		// GPU stages must be metered by the governor's GPU/VRAM monitor
		// (busy time against the GPU duty cap, kill over the VRAM cap).
		if stageexec.IsAcceleratorProvider(provider) && stageCfg.Tracker == nil {
			return nil, errors.New("shared GPU stage donor requires the governor resource monitor")
		}
		if !stageexec.IsAcceleratorProvider(provider) && resource != governor.ResourceCPU {
			return nil, errors.New("shared stage donor currently requires CPU resource")
		}
	}
	if cfg.MaxContextTokens == 0 || cfg.MaxContextTokens > (1<<24) ||
		cfg.MaxBatchTokens == 0 || cfg.MaxBatchTokens > cfg.MaxContextTokens ||
		cfg.MaxOutputTokens == 0 || cfg.MaxOutputTokens > 8192 ||
		cfg.MaxFirstQuantumMs <= 0 || cfg.FirstQuantumMs <= 0 ||
		cfg.FirstQuantumMs > cfg.MaxFirstQuantumMs || cfg.WaitDeadlineMs < 0 {
		return nil, errors.New("invalid shared donor admission bounds")
	}
	if cfg.KVLayers == 0 || cfg.KVHeads == 0 || cfg.KVHeadDim == 0 {
		return nil, errors.New("invalid shared donor KV dimensions")
	}
	kv := governor.KVConfig{Layers: cfg.KVLayers, KVHeads: cfg.KVHeads, HeadDim: cfg.KVHeadDim, Dtype: cfg.KVDtype}
	if _, err := governor.KVCacheBytes(kv, cfg.MaxContextTokens); err != nil {
		return nil, errors.New("invalid shared donor KV config")
	}
	var stageRunner *stageexec.Stage
	var stageCompression string
	var stageFiles []manifest.File
	if cfg.Stage != "" {
		if entry.Manifest.Pipeline == nil {
			return nil, errors.New("shared stage donor manifest has no pipeline descriptor")
		}
		var stage *pipeline.Stage
		for i := range entry.Manifest.Pipeline.Stages {
			if entry.Manifest.Pipeline.Stages[i].ID == cfg.Stage {
				stage = &entry.Manifest.Pipeline.Stages[i]
				break
			}
		}
		if stage == nil || entry.Manifest.Pipeline.Schema != pipeline.SchemaVersion ||
			uint64(cfg.MaxContextTokens) > uint64(stage.ContextMax) ||
			uint64(cfg.MaxBatchTokens) > uint64(stage.MaxBatch) {
			return nil, errors.New("shared stage donor stage or bounds do not match signed manifest")
		}
		normalizedCompression, cok := compression.Normalize(stage.Compression)
		if !cok {
			return nil, errors.New("shared stage donor unsupported stage compression")
		}
		stageCompression = normalizedCompression
		byPath := make(map[string]manifest.File, len(entry.Manifest.Files))
		for _, f := range entry.Manifest.Files {
			byPath[f.Path] = f
		}
		names := append([]string{stage.GraphFile}, stage.WeightFiles...)
		localPaths, lerr := stageLocalPaths(&entry.Manifest, local, names)
		if lerr != nil {
			return nil, errors.New("shared stage donor files unavailable locally")
		}
		fileMap := make(map[string]stageexec.File, len(names))
		for _, name := range names {
			mf, ok := byPath[name]
			if !ok {
				return nil, errors.New("shared stage donor file missing from manifest")
			}
			path := localPaths[name]
			if path == "" {
				return nil, errors.New("shared stage donor file path unavailable")
			}
			fileMap[name] = stageexec.File{Name: name, Path: path, Size: mf.Size, SHA256: mf.SHA256}
			stageFiles = append(stageFiles, mf)
		}
		if cfg.ExecutionProvider != "" {
			stageCfg.ExecutionProvider = cfg.ExecutionProvider
		}
		runner, serr := stageexec.New(stageCfg, digest, *stage, fileMap)
		if serr != nil {
			return nil, fmt.Errorf("shared stage donor executor: %w", serr)
		}
		stageRunner = runner
	}
	// Weights are measured from the signed manifest's file sizes; a config
	// value may only raise the estimate, never shrink it below the files, so
	// a slice cannot under-report its size to pass the 10% memory ceiling.
	weights := uint64(0)
	{
		if cfg.Stage != "" {
			for _, f := range stageFiles {
				if f.Size > ^uint64(0)-weights {
					return nil, errors.New("shared donor weights size overflow")
				}
				weights += f.Size
			}
		} else {
			for _, f := range entry.Manifest.Files {
				if f.Size > ^uint64(0)-weights {
					return nil, errors.New("shared donor weights size overflow")
				}
				weights += f.Size
			}
		}
	}
	if cfg.WeightsBytes > weights {
		weights = cfg.WeightsBytes
	}
	if weights == 0 {
		return nil, errors.New("shared donor weights size unavailable")
	}
	activation := cfg.ActivationPeakBytes
	if activation == 0 {
		activation = 64 << 20
	}
	runtime := cfg.RuntimeOverheadBytes
	if runtime == 0 {
		runtime = 64 << 20
	}
	batchOut := cfg.MaxBatchOutputTokens
	if batchOut == 0 {
		batchOut = 16
	}
	if batchOut < 1 || batchOut > 256 {
		return nil, errors.New("invalid shared donor output batch size")
	}
	var queueController *sharednode.QueueController
	if cfg.Queue != nil {
		for _, ms := range []int64{cfg.Queue.RateWindowMs, cfg.Queue.MaxWaitMs, cfg.Queue.ReadyTimeoutMs, cfg.Queue.EstimatedServiceMs, cfg.Queue.PollIntervalMs} {
			if ms < 0 {
				return nil, errors.New("invalid shared donor queue timing config")
			}
		}
		controller, qerr := sharednode.NewQueueController(sharednode.QueueConfig{
			MaxEntries: cfg.Queue.MaxEntries, MaxPerSession: cfg.Queue.MaxPerSession,
			MaxActive: cfg.Queue.MaxActive, RateLimit: cfg.Queue.RateLimit,
			RateWindow:       time.Duration(cfg.Queue.RateWindowMs) * time.Millisecond,
			MaxWait:          time.Duration(cfg.Queue.MaxWaitMs) * time.Millisecond,
			ReadyTimeout:     time.Duration(cfg.Queue.ReadyTimeoutMs) * time.Millisecond,
			EstimatedService: time.Duration(cfg.Queue.EstimatedServiceMs) * time.Millisecond,
			PollInterval:     time.Duration(cfg.Queue.PollIntervalMs) * time.Millisecond,
			PriorityVerifier: priorityVerifier,
		})
		if qerr != nil {
			return nil, errors.New("invalid shared donor queue config")
		}
		queueController = controller
	}
	var chain *chainPlan
	if cfg.Mode == "chain" {
		if cfg.KVLayers < 2 {
			return nil, errors.New("shared donor chain mode needs at least two layers")
		}
		// Offers are admitted by their own range; this is the smallest one.
		chain = &chainPlan{TotalWeights: weights, HeldStart: cfg.LayerStart, HeldEnd: cfg.LayerEnd, loop: loop}
		if len(entry.Manifest.Files) == 1 && entry.Manifest.Variant.Format == "gguf" {
			chain.sha256 = entry.Manifest.Files[0].SHA256
			// Kept with the full model too: it can be deleted at any time.
			if ranged {
				chain.file, chain.tiles = entry.Manifest.Files[0].Path, entry.Manifest.Tiles
			}
		}
		weights = max(1, weights/cfg.KVLayers)
		kv.Layers = cfg.KVLayers
	}
	return &sharedDonorPlan{
		Chain:    chain,
		Relays:   newDonorRelays(cfg.RelayURL, cfg.BackupRelayURLs),
		RelayURL: cfg.RelayURL, RelayTicket: cfg.RelayTicket, SessionID: cfg.SessionID,
		ModelID: cfg.ModelID, ModelPath: local.Path, Manifest: digest, TemplateHash: cfg.TemplateHash,
		Resource: resource, MaxContextTokens: cfg.MaxContextTokens, MaxBatchTokens: cfg.MaxBatchTokens,
		MaxOutputTokens: cfg.MaxOutputTokens,
		MaxFirstQuantum: time.Duration(cfg.MaxFirstQuantumMs) * time.Millisecond,
		FirstQuantum:    time.Duration(cfg.FirstQuantumMs) * time.Millisecond,
		WaitDeadline:    time.Duration(cfg.WaitDeadlineMs) * time.Millisecond,
		WeightsBytes:    weights, KV: kv, ActivationPeakBytes: activation, RuntimeOverheadBytes: runtime,
		MaxBatchOutputTokens: batchOut, Stage: cfg.Stage, Mode: cfg.Mode,
		Pooling: pooling, OutputDim: outputDim, MaxSeqLen: uint32(maxSeqLen), Normalize: normalize,
		Compression: stageCompression,
		StageRunner: stageRunner, Queue: queueController,
	}, nil
}

func validStageID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' || c == '/' {
			continue
		}
		return false
	}
	return true
}

func stageLocalPaths(mf *manifest.Manifest, local store.LocalModel, names []string) (map[string]string, error) {
	if mf == nil || len(names) == 0 {
		return nil, stageexec.ErrInvalidConfig
	}
	byBase := make(map[string]string, len(local.Files))
	for _, f := range local.Files {
		if f.Path != "" {
			byBase[filepath.Base(f.Path)] = f.Path
		}
	}
	paths := make(map[string]string, len(names))
	for _, name := range names {
		if path := byBase[name]; path != "" {
			paths[name] = path
			continue
		}
		if len(mf.Files) == 1 && mf.Files[0].Path == name && local.Path != "" {
			paths[name] = local.Path
			continue
		}
		return nil, stageexec.ErrInvalidFile
	}
	return paths, nil
}

// peakMemoryBytes is the plan's worst-case memory (weights + KV + activations
// + runtime) at its maximum context, as the governor admission math counts
// it; 0 when it cannot be computed.
func (p *sharedDonorPlan) peakMemoryBytes() uint64 {
	if p == nil {
		return 0
	}
	est, err := governor.PeakMemory(p.specFor("", p.MaxOutputTokens).Request)
	if err != nil {
		return 0
	}
	return est.PeakBytes
}

func (p *sharedDonorPlan) specFor(leaseID string, maxTokens uint64) infer.SharedSpec {
	return infer.SharedSpec{
		LeaseID: leaseID,
		Request: governor.AdmissionRequest{
			Resource: p.Resource, LeaseID: leaseID, WeightsBytes: p.WeightsBytes, KV: p.KV,
			ContextTokens: p.MaxContextTokens, BatchTokens: p.MaxBatchTokens, MaxOutputTokens: maxTokens,
			ActivationPeakBytes: p.ActivationPeakBytes, RuntimeOverheadBytes: p.RuntimeOverheadBytes,
			FirstQuantum: p.FirstQuantum, WaitDeadline: p.WaitDeadline,
		},
		Limits: governor.AdmissionLimits{
			MaxContextTokens: p.MaxContextTokens, MaxBatchTokens: p.MaxBatchTokens,
			MaxOutputTokens: p.MaxOutputTokens, MaxFirstQuantum: p.MaxFirstQuantum,
		},
	}
}

func runSharedDonorSession(ctx context.Context, plan *sharedDonorPlan, manager *infer.Manager, gov governor.Controller,
	guards func() governor.GuardState, donorKey ed25519.PrivateKey, ledger *reciprocity.Ledger, portable *portableReceipts, httpClient *http.Client) error {
	if ctx == nil || plan == nil || gov == nil || guards == nil || len(donorKey) != ed25519.PrivateKeySize {
		return errors.New("shared donor session misconfigured")
	}
	if plan.StageRunner != nil {
		return runSharedStageDonorSession(ctx, plan, gov, guards, donorKey, ledger, portable, httpClient)
	}
	if plan.Mode == "chain" {
		return runSharedChainDonorSession(ctx, plan, gov, guards, donorKey, ledger, portable, httpClient)
	}
	if plan.Mode == "embedding" {
		return runSharedEmbedDonorSession(ctx, plan, manager, gov, guards, donorKey, ledger, portable, httpClient)
	}
	if manager == nil {
		return errors.New("shared donor session misconfigured")
	}
	peer, err := openSharedDonorPeer(ctx, plan.Relays, sharednet.PeerConfig{
		RelayURL: plan.RelayURL, RelayTicket: plan.RelayTicket, SessionID: plan.SessionID,
		Role: relaywire.RoleDonor, Mode: sharedflow.ModeWhole, HTTP: httpClient,
		IdentityKey: donorKey,
	})
	if err != nil {
		return err
	}
	defer peer.Close()
	_, err = sharednode.ServeWholeDonor(ctx, peer, sharednode.WholeDonor{
		Manifest: plan.Manifest, TemplateHash: plan.TemplateHash,
		Admit: func(offer *sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
			if offer.MaxTokens == 0 {
				return nil, sharedproto.ErrCodeCap
			}
			if err := gov.ReportGuards(guards()); err != nil {
				return nil, sharedproto.ErrCodeNotShared
			}
			lease, err := gov.GrantLease(time.Now())
			if err != nil || lease.ID == "" {
				return nil, sharedproto.ErrCodeBusy
			}
			maxOut := offer.MaxTokens
			if maxOut > plan.MaxOutputTokens {
				maxOut = plan.MaxOutputTokens
			}
			ctxLen := offer.MaxContext
			if ctxLen == 0 || ctxLen > plan.MaxContextTokens {
				ctxLen = plan.MaxContextTokens
			}
			capsClass := "cpu-small"
			if plan.Resource == governor.ResourceGPU {
				capsClass = "gpu-small"
			}
			return &sharednode.DonorGrant{
				LeaseID: lease.ID, MaxTokens: maxOut, ContextLen: ctxLen,
				Budget:         sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250},
				DonorCapsClass: capsClass, ExpiresMs: sharedGrantExpiresMs(),
			}, ""
		},
		Execute: sharednode.TokenStreamExecutorFunc(func(execCtx context.Context, lease string, tokens []uint64, maxTokens uint64, emit func(sharednode.StreamedToken) error) error {
			runCtx, cancel := context.WithCancel(execCtx)
			defer cancel()
			done := make(chan struct{})
			go func() {
				ticker := time.NewTicker(400 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-runCtx.Done():
						return
					case <-done:
						return
					case <-ticker.C:
						if _, err := gov.RenewLease(lease, time.Now()); err != nil {
							cancel()
							return
						}
					}
				}
			}()
			spec := plan.specFor(lease, maxTokens)
			err := manager.ChatSharedTokensStream(runCtx, plan.ModelID, plan.ModelPath, spec, tokens,
				func(id uint64, top []infer.SharedTopToken) error {
					tok := sharednode.StreamedToken{ID: id}
					if len(top) > 0 {
						entry := &sharedproto.TopKEntry{Tokens: make([]uint64, len(top)), Logprobs: make([]int64, len(top))}
						for i, t := range top {
							entry.Tokens[i], entry.Logprobs[i] = t.ID, t.Logprob
						}
						tok.TopK = entry
					}
					return emit(tok)
				})
			close(done)
			gov.RevokeLease(lease)
			return err
		}),
		MaxBatchTokens: plan.MaxBatchOutputTokens,
		TopKWidth:      sharedTopKWidth,
		DonorKey:       donorKey,
		Queue:          plan.Queue,
		OnReceipt: func(sr reciprocity.SignedReceipt) {
			recordServed(ledger, portable, sr, time.Now())
		},
	})
	return err
}

// runSharedEmbedDonorSession serves one embedding donor session (09 §5.3.1):
// one admitted forward, one sealed vector frame, metadata-only receipts.
// Vectors are zeroed after the exchange and never logged.
func runSharedEmbedDonorSession(ctx context.Context, plan *sharedDonorPlan, manager *infer.Manager, gov governor.Controller,
	guards func() governor.GuardState, donorKey ed25519.PrivateKey, ledger *reciprocity.Ledger, portable *portableReceipts, httpClient *http.Client) error {
	if manager == nil {
		return errors.New("shared donor session misconfigured")
	}
	peer, err := openSharedDonorPeer(ctx, plan.Relays, sharednet.PeerConfig{
		RelayURL: plan.RelayURL, RelayTicket: plan.RelayTicket, SessionID: plan.SessionID,
		Role: relaywire.RoleDonor, Mode: sharedflow.ModeWhole, HTTP: httpClient,
		IdentityKey: donorKey,
	})
	if err != nil {
		return err
	}
	defer peer.Close()
	res, err := sharednode.ServeEmbedDonor(ctx, peer, sharednode.EmbedDonor{
		Manifest: plan.Manifest, TemplateHash: plan.TemplateHash,
		OutputDim: plan.OutputDim,
		Admit: func(offer *sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
			if err := gov.ReportGuards(guards()); err != nil {
				return nil, sharedproto.ErrCodeNotShared
			}
			lease, err := gov.GrantLease(time.Now())
			if err != nil || lease.ID == "" {
				return nil, sharedproto.ErrCodeBusy
			}
			ctxLen := offer.MaxContext
			if ctxLen == 0 || ctxLen > plan.MaxContextTokens {
				ctxLen = plan.MaxContextTokens
			}
			capsClass := "cpu-small"
			if plan.Resource == governor.ResourceGPU {
				capsClass = "gpu-small"
			}
			return &sharednode.DonorGrant{
				LeaseID: lease.ID, MaxTokens: 1, ContextLen: ctxLen,
				Budget:         sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250},
				DonorCapsClass: capsClass, ExpiresMs: sharedGrantExpiresMs(),
			}, ""
		},
		Execute: sharednode.EmbedExecutorFunc(func(execCtx context.Context, lease string, tokens []uint64) ([]float32, error) {
			runCtx, cancel := context.WithCancel(execCtx)
			defer cancel()
			done := make(chan struct{})
			go func() {
				ticker := time.NewTicker(400 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-runCtx.Done():
						return
					case <-done:
						return
					case <-ticker.C:
						if _, err := gov.RenewLease(lease, time.Now()); err != nil {
							cancel()
							return
						}
					}
				}
			}()
			spec := plan.specFor(lease, 1)
			vec, err := manager.EmbedSharedTokens(runCtx, plan.ModelID, plan.ModelPath, infer.EmbedSharedRequest{
				Spec: spec, Input: tokens, Pooling: plan.Pooling,
				MaxSeqLen: plan.MaxSeqLen, Normalize: plan.Normalize,
			})
			close(done)
			gov.RevokeLease(lease)
			return vec, err
		}),
		DonorKey: donorKey,
		Queue:    plan.Queue,
		OnReceipt: func(sr reciprocity.SignedReceipt) {
			recordServed(ledger, portable, sr, time.Now())
		},
	})
	if res != nil {
		sharednode.ZeroEmbedVector(res.Vector)
	}
	return err
}

func startSharedDonor(ctx context.Context, plan *sharedDonorPlan, manager *infer.Manager, gov governor.Controller,
	guards func() governor.GuardState, donorKey ed25519.PrivateKey, ledger *reciprocity.Ledger, portable *portableReceipts, httpClient *http.Client,
	trackerURLs []string, operatorTrust *rolecert.RouteVerifier) <-chan struct{} {
	done := make(chan struct{})
	if plan == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		defer func() {
			if plan.Chain != nil && plan.Chain.warm != nil {
				plan.Chain.warm.Close()
			}
		}()
		trackerEnabled := false
		for _, raw := range trackerURLs {
			if strings.TrimSpace(raw) != "" {
				trackerEnabled = true
				break
			}
		}
		waitActive := func() bool {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				if sharedDonorActive(gov.Envelope(), plan) {
					return true
				}
				// A loaded stage may hold what somebody asked.
				if plan.Chain != nil && plan.Chain.warm != nil {
					plan.Chain.warm.Discard()
				}
				select {
				case <-ctx.Done():
					return false
				case <-ticker.C:
				}
			}
		}
		outbox := newRouteOutbox(trackerURLs, httpClient)
		defer outbox.wait()
		// serving are the sessions of chats that go on beside the next one.
		var serving sync.WaitGroup
		defer serving.Wait()
		first, failed := true, false
		backoff := time.Second
		sliceWait := sliceRetryFirst
		for ctx.Err() == nil {
			if !waitActive() {
				return
			}
			if plan.Chain != nil {
				plan.Chain.places.wait(ctx)
			}
			current := plan
			if !first && trackerEnabled {
				sessionID, err := randomDonorSessionID()
				ticket := plan.RelayTicket
				if err == nil && plan.Mode == "chain" {
					ticket, err = randomDonorTicket()
				}
				if err != nil {
					log.Printf("shared donor session id unavailable")
					select {
					case <-ctx.Done():
						return
					case <-time.After(backoff):
					}
					if backoff < 30*time.Second {
						backoff *= 2
					}
					continue
				}
				copyPlan := *plan
				copyPlan.SessionID, copyPlan.RelayTicket = sessionID, ticket
				// Preparing a slice changes the plan, so the next session starts
				// from this one.
				plan, current = &copyPlan, &copyPlan
			}
			// The relay is not checked before every session: a donor that just
			// served should be listed again at once.
			if trackerEnabled && len(plan.Relays.urls) > 1 && (first || failed || plan.RelayURL != plan.Relays.urls[0]) {
				if u := plan.Relays.pick(ctx, httpClient); u != plan.RelayURL {
					log.Printf("shared donor now uses the relay %s", u)
					moved := *plan
					moved.RelayURL = u
					plan, current = &moved, &moved
				}
			}
			first = false
			if current.Chain != nil {
				current.Chain.state.set(phaseFetching)
			}
			sessionCtx, cancel := context.WithCancel(ctx)
			var watcher sync.WaitGroup
			watcher.Add(1)
			go func() {
				defer watcher.Done()
				ticker := time.NewTicker(250 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-sessionCtx.Done():
						return
					case <-ticker.C:
						if !sharedDonorActive(gov.Envelope(), current) {
							cancel()
							return
						}
					}
				}
			}()
			var announcer sync.WaitGroup
			announcer.Add(1)
			announceCtx, stopAnnouncer := context.WithCancel(sessionCtx)
			routeAnnouncer := &sharedRouteAnnouncer{
				plan: current, gov: gov, guards: guards, nodeKey: donorKey,
				trackerURLs: append([]string(nil), trackerURLs...), httpClient: httpClient,
				operator: operatorTrust, outbox: outbox, keepBusy: new(atomic.Bool),
			}
			go func() {
				defer announcer.Done()
				routeAnnouncer.run(announceCtx)
			}()
			log.Printf("shared donor session starting for model %s", current.ModelID)
			ended := make(chan error, 1)
			go func() {
				ended <- runSharedDonorSession(sessionCtx, current, manager, gov, guards, donorKey, ledger, portable, httpClient)
			}()
			var err error
			if trackerEnabled && current.Chain != nil {
				var more bool
				if err, more = endOrMore(ended, current.Chain); more {
					// This chat goes on by itself, and the donor is listed again for
					// another.
					routeAnnouncer.keepBusy.Store(true)
					stopAnnouncer()
					announcer.Wait()
					serving.Add(1)
					go func() {
						defer serving.Done()
						err := <-ended
						cancel()
						watcher.Wait()
						if err != nil && ctx.Err() == nil {
							log.Printf("shared donor session ended: %v", err)
						}
					}()
					failed, backoff, sliceWait = false, time.Second, sliceRetryFirst
					continue
				}
			} else {
				err = <-ended
			}
			failed = err != nil && !errors.Is(err, errSharedDonorIdleSession)
			activeAfter := sharedDonorActive(gov.Envelope(), current)
			if activeAfter && trackerEnabled && err == nil && current.Chain != nil &&
				current.Chain.state.get() == phaseServing {
				routeAnnouncer.keepBusy.Store(true)
			}
			cancel()
			stopAnnouncer()
			watcher.Wait()
			announcer.Wait()
			// Not before the announcer has stopped: it would list the ended
			// session again.
			if current.Chain != nil && current.Chain.state.get() == phaseServing {
				current.Chain.state.set(phaseReady)
			}
			if ctx.Err() != nil {
				return
			}
			// Shared mode/resource was disabled while the session was waiting
			// or serving; the watcher canceled the relay peer. Keep the donor
			// dormant until Shared mode is explicitly enabled again.
			deactivated := !activeAfter
			// A slice that is not ready is tried again, with or without trackers.
			var notReady *slicePrepareError
			if errors.As(err, &notReady) {
				if deactivated {
					continue
				}
				if errors.Is(err, errSlicePaused) {
					log.Printf("shared donor: %v", err)
					if !waitForSliceGuards(ctx, gov, guards, err) {
						return
					}
					continue
				}
				log.Printf("shared donor slice not ready: %v (trying again in %s)", err, sliceWait)
				select {
				case <-ctx.Done():
					return
				case <-time.After(sliceWait):
				}
				sliceWait = min(2*sliceWait, sliceRetryMax)
				continue
			}
			sliceWait = sliceRetryFirst
			if err != nil && !deactivated && !errors.Is(err, errSharedDonorIdleSession) {
				// Errors are metadata/code-only from sharednode/infer; never prompt text.
				log.Printf("shared donor session ended: %v", err)
			} else if err == nil && !deactivated {
				log.Printf("shared donor session completed")
			}
			if errors.Is(err, errSharedDonorIdleSession) {
				// Refresh the idle session immediately with a fresh id so the
				// relay introduce timestamp stays inside the clock-skew window.
				backoff = time.Second
				continue
			}
			// Without tracker discovery there is no way to publish a rotated
			// session id, so configured non-tracker sessions remain
			// single-session after a completed request; a session stopped by
			// leaving Shared mode is reopened if Shared mode returns.
			if !trackerEnabled {
				if err == nil || !deactivated {
					return
				}
				backoff = time.Second
				continue
			}
			if deactivated {
				backoff = time.Second
				continue
			}
			if err != nil && !errors.Is(err, sharednode.ErrDeclined) {
				wait := backoff
				if wait > 30*time.Second {
					wait = 30 * time.Second
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
				if backoff < 30*time.Second {
					backoff *= 2
				}
			} else {
				backoff = time.Second
			}
		}
	}()
	return done
}

// endOrMore waits until a session has ended or serves a chat while its donor has
// room for another. more is false if it ended.
func endOrMore(ended <-chan error, c *chainPlan) (err error, more bool) {
	for {
		select {
		case err := <-ended:
			return err, false
		case <-c.places.notify():
			if c.state.get() == phaseServing && c.places.free() {
				return nil, true
			}
		}
	}
}

func sharedHTTPClient(caPath string) (*http.Client, error) {
	if strings.TrimSpace(caPath) == "" {
		return sharednet.DefaultTLSClient(), nil
	}
	raw, err := os.ReadFile(caPath)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(raw) {
		return nil, errors.New("invalid PEM CA certificate file")
	}
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: sharednet.RelayTransport(&tls.Config{
			MinVersion: tls.VersionTLS13, RootCAs: pool,
		}),
	}, nil
}

// sharedTopKWidth is the number of top-k alternatives a donor sends per
// output step (the executor asks llama-server for this many).
const sharedTopKWidth = 8

// sharedDonorIdleSessionTTL bounds how long an idle donor waits for a peer
// handshake before rotating to a fresh session id. relaywire rejects
// introduces older than MaxClockSkew (5 min); a long-idle donor route must
// refresh its introduce before that or the first request fails the handshake.
const sharedDonorIdleSessionTTL = 4 * time.Minute

var errSharedDonorIdleSession = errors.New("shared donor idle session refresh")

// openSharedDonorPeer performs the relay introduce handshake, refreshing the
// idle session before its introduce timestamp can go stale. Once the peer is
// established the session itself is not time-limited by this handshake timer.
// A donor on a backup relay stops waiting once the preferred one is back.
func openSharedDonorPeer(ctx context.Context, relays donorRelays, cfg sharednet.PeerConfig) (*sharednet.Peer, error) {
	hsCtx, cancel := context.WithTimeout(ctx, sharedDonorIdleSessionTTL)
	defer cancel()
	var back atomic.Bool
	go func() {
		if relays.waitForFirst(hsCtx, cfg.HTTP, cfg.RelayURL) {
			back.Store(true)
			cancel()
		}
	}()
	cfg.RelayClock = cfg.Now == nil
	peer, err := sharednet.OpenPeer(hsCtx, cfg)
	if err != nil {
		if (back.Load() || errors.Is(hsCtx.Err(), context.DeadlineExceeded)) && ctx.Err() == nil {
			return nil, errSharedDonorIdleSession
		}
		return nil, err
	}
	return peer, nil
}

// sharedProtocolLeaseMs is the lease lifetime a donor grants on the wire
// (expires_ms in gen_accept and stage_accept). The protocol has no renewal
// message, so this bounds the whole session: prompt processing, generation
// and sending the output. It is deliberately not the local governor lease
// (2 s by default): that one is renewed every 400 ms while the executor runs
// and fails the run closed if renewal stops, so liveness does not depend on
// the wire lease. 90 s covers the longest steady output stream (1024 beats
// of 50 ms plus prompt processing) and is the most a peer's sharedflow
// machine accepts by default.
const sharedProtocolLeaseMs = 90_000

// sharedGrantExpiresMs returns the expires_ms a donor puts in its accept.
func sharedGrantExpiresMs() uint64 {
	return sharedProtocolLeaseMs
}
