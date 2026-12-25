package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

func stageTestProvider() string {
	return strings.TrimSpace(os.Getenv("QM_STAGE_PROVIDER"))
}

// TestRealModelQwen3StatefulDecodeAcrossRelay validates the stateful Qwen3
// 0.6B export (fixed-shape KV-cache states + absolute-position RoPE) through
// the real relay-only multi-donor pipeline across several requester decode
// steps against the S9 greedy-generation reference.
//
//	QM_REAL_MODEL_STATEFUL_ONNX_DIR=... QM_STAGE_EXECUTOR=... \
//	QM_REAL_MODEL_STATEFUL_GENERATION_JSON=... \
//	go test ./cmd/qm-daemon -run TestRealModelQwen3StatefulDecodeAcrossRelay -v
func TestRealModelQwen3StatefulDecodeAcrossRelay(t *testing.T) {
	dir := os.Getenv("QM_REAL_MODEL_STATEFUL_ONNX_DIR")
	if dir == "" {
		t.Skip("QM_REAL_MODEL_STATEFUL_ONNX_DIR not set")
	}
	executor := os.Getenv("QM_STAGE_EXECUTOR")
	if executor == "" {
		t.Skip("QM_STAGE_EXECUTOR not set")
	}
	lib := findDaemonTestOnnxRuntime(t)

	var desc pipeline.Descriptor
	rawDesc, err := os.ReadFile(filepath.Join(dir, "descriptor.json"))
	if err != nil {
		t.Fatalf("read descriptor: %v", err)
	}
	if err := json.Unmarshal(rawDesc, &desc); err != nil {
		t.Fatalf("decode descriptor: %v", err)
	}
	type fileDigest struct {
		Path   string `json:"path"`
		Size   uint64 `json:"size"`
		SHA256 string `json:"sha256"`
	}
	var files []fileDigest
	rawFiles, err := os.ReadFile(filepath.Join(dir, "files.json"))
	if err != nil {
		t.Fatalf("read files.json: %v", err)
	}
	if err := json.Unmarshal(rawFiles, &files); err != nil {
		t.Fatalf("decode files.json: %v", err)
	}
	allowed := make(map[string]uint64, len(files))
	byName := make(map[string]stageexec.File, len(files))
	for _, f := range files {
		allowed[f.Path] = f.Size
		byName[f.Path] = stageexec.File{
			Name: f.Path, Path: filepath.Join(dir, f.Path), Size: f.Size, SHA256: f.SHA256,
		}
	}
	if err := pipeline.Validate(&desc, pipeline.ValidateOptions{AllowedFiles: allowed}); err != nil {
		t.Fatalf("descriptor validation: %v", err)
	}
	statefulStages := 0
	for _, st := range desc.Stages {
		if len(st.States) > 0 {
			statefulStages++
		}
	}
	if statefulStages == 0 {
		t.Fatal("stateful export has no descriptor state bindings")
	}
	stageMemory, err := pipeline.StageFootprints(&desc, allowed)
	if err != nil {
		t.Fatalf("stage footprints: %v", err)
	}

	tokens := []uint64{9707, 198, 9}
	if env := os.Getenv("QM_REAL_MODEL_ONNX_TOKENS"); env != "" {
		tokens = tokens[:0]
		for _, part := range strings.Split(env, ",") {
			v, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64)
			if err != nil {
				t.Fatalf("bad QM_REAL_MODEL_ONNX_TOKENS: %v", err)
			}
			tokens = append(tokens, v)
		}
	}
	decodeSteps := uint64(4)
	if env := os.Getenv("QM_REAL_MODEL_DECODE_STEPS"); env != "" {
		v, err := strconv.ParseUint(strings.TrimSpace(env), 10, 64)
		if err != nil || v == 0 || v > pipeline.MaxDecodeSteps {
			t.Fatalf("bad QM_REAL_MODEL_DECODE_STEPS: %v", err)
		}
		decodeSteps = v
	}
	baseGenerated := []uint64{9707, 9, 2303, 9707}
	if decodeSteps > uint64(len(baseGenerated)) {
		t.Fatalf("decode steps %d need QM_REAL_MODEL_STATEFUL_GENERATION_JSON reference", decodeSteps)
	}
	wantGenerated := append([]uint64(nil), baseGenerated[:decodeSteps]...)
	if refPath := os.Getenv("QM_REAL_MODEL_STATEFUL_GENERATION_JSON"); refPath != "" {
		raw, err := os.ReadFile(refPath)
		if err != nil {
			t.Fatalf("read generation reference: %v", err)
		}
		var ref struct {
			Prompt    []uint64 `json:"prompt"`
			Generated []uint64 `json:"generated"`
		}
		if err := json.Unmarshal(raw, &ref); err != nil {
			t.Fatalf("decode generation reference: %v", err)
		}
		if len(ref.Prompt) != len(tokens) {
			t.Fatalf("reference prompt %v does not match %v", ref.Prompt, tokens)
		}
		for i := range tokens {
			if ref.Prompt[i] != tokens[i] {
				t.Fatalf("reference prompt %v does not match %v", ref.Prompt, tokens)
			}
		}
		if uint64(len(ref.Generated)) < decodeSteps {
			t.Fatalf("reference generated %v shorter than %d steps", ref.Generated, decodeSteps)
		}
		wantGenerated = append([]uint64(nil), ref.Generated[:decodeSteps]...)
	}
	maxContext := uint32(desc.Stages[0].ContextMax)
	for _, st := range desc.Stages {
		if st.ContextMax != 0 && (maxContext == 0 || st.ContextMax < maxContext) {
			maxContext = st.ContextMax
		}
	}
	if maxContext == 0 || uint64(len(tokens))+decodeSteps-1 > uint64(maxContext) {
		t.Fatalf("stateful export context %d too small for %d prompt + %d decode steps", maxContext, len(tokens), decodeSteps)
	}

	descHash := sha256.Sum256(rawDesc)
	manifestDigest := "man:" + hex.EncodeToString(descHash[:])
	templateHash := "sha256:" + strings.Repeat("b", 64)

	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 200 * time.Millisecond})
	defer relay.Close()
	relaySrv := httptest.NewTLSServer(relay.Handler())
	defer relaySrv.Close()
	relayClient := relaySrv.Client()

	type donorStage struct {
		id     string
		runner *stageexec.Stage
		key    ed25519.PrivateKey
		route  warmroute.RouteEntry
	}
	now := time.Now().UTC()
	const relayTicket = "relay-ticket-real-model-state-0001"
	stages := make([]donorStage, 0, len(desc.Stages))
	routes := make([]warmroute.RouteEntry, 0, len(desc.Stages))
	for i, st := range desc.Stages {
		sf := make(map[string]stageexec.File, 1+len(st.WeightFiles))
		sf[st.GraphFile] = byName[st.GraphFile]
		for _, wf := range st.WeightFiles {
			sf[wf] = byName[wf]
		}
		runner, err := stageexec.New(stageexec.Config{
			ExecutorPath: executor, OnnxRuntimePath: lib, Timeout: 120 * time.Second,
			ExecutionProvider: stageTestProvider(),
		}, manifestDigest, st, sf)
		if err != nil {
			t.Fatalf("stage %s init: %v", st.ID, err)
		}
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		route := warmroute.RouteEntry{
			Manifest: manifestDigest, DonorID: identity.NodeID(key.Public().(ed25519.PublicKey)),
			RelayURL: relaySrv.URL, RelayTicket: relayTicket,
			SessionID: fmt.Sprintf("session-real-state-%02d", i),
			Stage:     st.ID, Loaded: true, MemoryBytes: stageMemory[st.ID],
			ContextMax: st.ContextMax, MaxBatch: uint64(st.MaxBatch),
			LeaseExpires: now.Add(4 * time.Minute), ExpiresAt: now.Add(8 * time.Minute),
		}
		stages = append(stages, donorStage{id: st.ID, runner: runner, key: key, route: route})
		routes = append(routes, route)
	}
	defer func() {
		for _, s := range stages {
			if s.runner != nil {
				s.runner.Close()
			}
		}
	}()

	type donorDone struct {
		stage string
		step  uint64
		err   error
	}
	totalSessions := len(stages) * int(decodeSteps)
	doneCh := make(chan donorDone, totalSessions)
	for _, ds := range stages {
		ds := ds
		go func() {
			for step := uint64(1); step <= decodeSteps; step++ {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
					RelayURL: ds.route.RelayURL, RelayTicket: ds.route.RelayTicket, SessionID: ds.route.SessionID,
					Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
					IdentityKey: ds.key,
					HTTP:        relayClient, Wait: 50 * time.Millisecond,
				})
				if err == nil {
					_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
						Manifest: manifestDigest, Stage: ds.id,
						Tensor:         ds.runner.EchoInput(),
						ValidateInput:  ds.runner.ValidateInput,
						ValidateInputs: ds.runner.ValidateInputs,
						MaxBatch:       descStageBatch(&desc, ds.id),
						LeaseTTLMs:     90_000,
						DonorKey:       ds.key,
						ExecuteTensors: sharednode.MultiStageExecutorFunc(func(execCtx context.Context, lease string, inputs []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
							return ds.runner.ExecuteStageTensors(execCtx, lease, inputs)
						}),
					})
					peer.Close()
				}
				cancel()
				doneCh <- donorDone{stage: ds.id, step: step, err: err}
				if err != nil {
					return
				}
			}
		}()
	}

	_, ledgerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "ledger.json"),
		identity.NodeID(ledgerKey.Public().(ed25519.PublicKey)), reciprocity.Config{
			HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1 << 30, DailyCreditCap: 1 << 30,
			DailyDiminishThreshold: 1 << 30, DiminishFactor: 0.5, MaxReceiptsPerPeer: 64,
			Weights: map[string]float64{reciprocity.KindStageSteps: 1},
		})
	if err != nil {
		t.Fatal(err)
	}
	svc := &sharedrequester.Service{Ledger: ledger, HTTP: relayClient}
	start := time.Now()
	resp, err := svc.RequestPipelineShared(context.Background(), sharedrequester.PipelineRequest{
		Manifest: manifestDigest, TemplateHash: templateHash, PromptTokens: tokens,
		Descriptor: &desc, MaxContext: uint64(maxContext), DeadlineMs: 180000,
		StageMemory: stageMemory, Routes: routes, DecodeSteps: decodeSteps,
	})
	elapsed := time.Since(start)
	if err != nil {
		for i := 0; i < totalSessions; i++ {
			select {
			case d := <-doneCh:
				if d.err != nil {
					t.Logf("donor %s step %d: %v", d.stage, d.step, d.err)
				}
			case <-time.After(2 * time.Second):
			}
		}
		t.Fatalf("stateful real model pipeline: %v", err)
	}
	if resp.DecodeSteps != int(decodeSteps) || len(resp.StepOutputs) != int(decodeSteps) {
		t.Fatalf("decode metadata: steps=%d stepOutputs=%v", resp.DecodeSteps, resp.StepOutputs)
	}
	got := make([]uint64, 0, decodeSteps)
	for step, out := range resp.StepOutputs {
		if len(out) != 1 {
			t.Fatalf("step %d output = %v, want one token", step+1, out)
		}
		got = append(got, out[0])
	}
	if len(got) != len(wantGenerated) {
		t.Fatalf("generated tokens = %v, want %v", got, wantGenerated)
	}
	for i := range wantGenerated {
		if got[i] != wantGenerated[i] {
			t.Fatalf("generated tokens = %v, want %v (step %d mismatch)", got, wantGenerated, i+1)
		}
	}
	if len(resp.OutputTokens) != 1 || resp.OutputTokens[0] != wantGenerated[len(wantGenerated)-1] {
		t.Fatalf("final output tokens = %v, want [%d]", resp.OutputTokens, wantGenerated[len(wantGenerated)-1])
	}
	if len(resp.Stages) != len(desc.Stages)*int(decodeSteps) {
		t.Fatalf("stage results = %d, want %d", len(resp.Stages), len(desc.Stages)*int(decodeSteps))
	}
	stageDonors := map[string]string{}
	for i, sr := range resp.Stages {
		wantStep := uint32(i/len(desc.Stages) + 1)
		wantStage := desc.Stages[i%len(desc.Stages)].ID
		if sr.Stage != wantStage || sr.Step != wantStep {
			t.Fatalf("stage result %d = stage %s step %d, want %s step %d", i, sr.Stage, sr.Step, wantStage, wantStep)
		}
		if sr.Receipt == nil || sr.LeaseID == "" || sr.ReceiptID == "" {
			t.Fatalf("stage %s step %d missing receipt: %+v", sr.Stage, sr.Step, sr)
		}
		if prev, ok := stageDonors[sr.Stage]; ok && prev != sr.DonorID {
			t.Fatalf("stage %s changed donor across steps", sr.Stage)
		}
		stageDonors[sr.Stage] = sr.DonorID
	}
	seenDonors := map[string]bool{}
	for _, id := range stageDonors {
		if seenDonors[id] {
			t.Fatalf("stage donors were not distinct: %s", id)
		}
		seenDonors[id] = true
	}
	for i := 0; i < totalSessions; i++ {
		select {
		case d := <-doneCh:
			if d.err != nil {
				t.Fatalf("stage donor %s step %d: %v", d.stage, d.step, d.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("stage donor did not finish")
		}
	}
	stateLen := uint64(0)
	for _, st := range desc.Stages {
		for _, b := range st.States {
			if b.Kind != pipeline.StateKindKV {
				continue
			}
			for _, in := range st.Inputs {
				if in.Name == b.Input && len(in.Shape) >= 3 {
					stateLen = in.Shape[2].Fixed
				}
			}
		}
	}
	provider := stageTestProvider()
	if provider == "" {
		provider = "cpu"
	}
	t.Logf("stateful real-model pipeline: %d stages x %d steps, context_max=%d state_len=%d prompt_tokens=%d, %d distinct donors, provider=%s, tokens=%v, elapsed=%s",
		len(desc.Stages), decodeSteps, maxContext, stateLen, len(tokens), len(seenDonors), provider, got, elapsed.Round(time.Millisecond))
}
