package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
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

// TestRealModelQwen3PipelineAcrossRelay runs an exported real Qwen3 0.6B ONNX
// pipeline through distinct relay-only stage donors, the production encrypted
// stage protocol and the independent qm-stage-exec helper process. It is
// gated on a local export from infra/onnx/export_qwen3.py:
//
//	QM_REAL_MODEL_ONNX_DIR=... QM_STAGE_EXECUTOR=/path/to/qm-stage-exec \
//	QM_REAL_MODEL_REFERENCE_JSON=... \
//	go test ./cmd/qm-daemon -run TestRealModelQwen3PipelineAcrossRelay -v
func TestRealModelQwen3PipelineAcrossRelay(t *testing.T) {
	dir := os.Getenv("QM_REAL_MODEL_ONNX_DIR")
	if dir == "" {
		t.Skip("QM_REAL_MODEL_ONNX_DIR not set")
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
	var wantToken uint64 = 9707
	if env := os.Getenv("QM_REAL_MODEL_EXPECT_TOKEN"); env != "" {
		v, err := strconv.ParseUint(strings.TrimSpace(env), 10, 64)
		if err != nil {
			t.Fatalf("bad QM_REAL_MODEL_EXPECT_TOKEN: %v", err)
		}
		wantToken = v
	} else if refPath := os.Getenv("QM_REAL_MODEL_REFERENCE_JSON"); refPath != "" {
		raw, err := os.ReadFile(refPath)
		if err != nil {
			t.Fatalf("read reference: %v", err)
		}
		var ref struct {
			Top []struct {
				ID int `json:"id"`
			} `json:"top"`
		}
		if err := json.Unmarshal(raw, &ref); err != nil || len(ref.Top) == 0 {
			t.Fatalf("decode reference top token: %v", err)
		}
		wantToken = uint64(ref.Top[0].ID)
	}

	descHash := sha256.Sum256(rawDesc)
	manifestDigest := "man:" + hex.EncodeToString(descHash[:])
	if env := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_MANIFEST_DIGEST")); env != "" {
		manifestDigest = env
	}
	templateHash := "sha256:" + strings.Repeat("b", 64)

	var relayURL string
	var relayClient *http.Client
	if external := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_RELAY_URL")); external != "" {
		relayURL = external
		relayClient = sharednet.DefaultTLSClient()
	} else {
		relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 200 * time.Millisecond})
		defer relay.Close()
		relaySrv := httptest.NewTLSServer(relay.Handler())
		defer relaySrv.Close()
		relayURL = relaySrv.URL
		relayClient = relaySrv.Client()
	}
	remoteRoutes := map[string]warmroute.RouteEntry{}
	if rawPath := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_REMOTE_ROUTES_JSON")); rawPath != "" {
		raw, err := os.ReadFile(rawPath)
		if err != nil {
			t.Fatalf("read remote routes: %v", err)
		}
		var list []warmroute.RouteEntry
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatalf("decode remote routes: %v", err)
		}
		for _, r := range list {
			if r.Manifest != manifestDigest {
				t.Fatalf("remote route stage %s manifest %s != %s", r.Stage, r.Manifest, manifestDigest)
			}
			remoteRoutes[r.Stage] = r
		}
	}

	type donorStage struct {
		id     string
		runner *stageexec.Stage
		key    ed25519.PrivateKey
		route  warmroute.RouteEntry
		sess   string
	}
	now := time.Now().UTC()
	const relayTicket = "relay-ticket-real-model-0001"
	stages := make([]donorStage, 0, len(desc.Stages))
	routes := make([]warmroute.RouteEntry, 0, len(desc.Stages))
	for i, st := range desc.Stages {
		if remote, ok := remoteRoutes[st.ID]; ok {
			if remote.RelayURL == "" || remote.SessionID == "" || remote.DonorID == "" {
				t.Fatalf("remote route for %s incomplete", st.ID)
			}
			routes = append(routes, remote)
			continue
		}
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
		sess := fmt.Sprintf("session-real-model-%02d", i)
		route := warmroute.RouteEntry{
			Manifest: manifestDigest, DonorID: identity.NodeID(key.Public().(ed25519.PublicKey)),
			RelayURL: relayURL, RelayTicket: relayTicket, SessionID: sess,
			Stage: st.ID, Loaded: true, MemoryBytes: stageMemory[st.ID],
			ContextMax: st.ContextMax, MaxBatch: uint64(st.MaxBatch),
			LeaseExpires: now.Add(4 * time.Minute), ExpiresAt: now.Add(8 * time.Minute),
		}
		stages = append(stages, donorStage{id: st.ID, runner: runner, key: key, route: route, sess: sess})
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
		err   error
	}
	doneCh := make(chan donorDone, len(stages))
	for _, ds := range stages {
		ds := ds
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
				RelayURL: ds.route.RelayURL, RelayTicket: ds.route.RelayTicket, SessionID: ds.route.SessionID,
				Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
				IdentityKey: ds.key,
				HTTP:        relayClient, Wait: 50 * time.Millisecond,
			})
			if err != nil {
				doneCh <- donorDone{ds.id, err}
				return
			}
			defer peer.Close()
			_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
				Manifest: manifestDigest, Stage: ds.id,
				Tensor:         ds.runner.EchoInput(),
				ValidateInput:  ds.runner.ValidateInput,
				ValidateInputs: ds.runner.ValidateInputs,
				MaxBatch:       descStageBatch(&desc, ds.id),
				DonorKey:       ds.key,
				ExecuteTensors: sharednode.MultiStageExecutorFunc(func(execCtx context.Context, lease string, inputs []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
					return ds.runner.ExecuteStageTensors(execCtx, lease, inputs)
				}),
			})
			doneCh <- donorDone{ds.id, err}
		}()
	}

	_, ledgerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "ledger.json"),
		identity.NodeID(ledgerKey.Public().(ed25519.PublicKey)), reciprocity.Config{
			HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1 << 30, DailyCreditCap: 1 << 30,
			DailyDiminishThreshold: 1 << 30, DiminishFactor: 0.5, MaxReceiptsPerPeer: 32,
			Weights: map[string]float64{reciprocity.KindStageSteps: 1},
		})
	if err != nil {
		t.Fatal(err)
	}
	svc := &sharedrequester.Service{Ledger: ledger, HTTP: relayClient}
	start := time.Now()
	resp, err := svc.RequestPipelineShared(context.Background(), sharedrequester.PipelineRequest{
		Manifest: manifestDigest, TemplateHash: templateHash, PromptTokens: tokens,
		Descriptor: &desc, MaxContext: 64, DeadlineMs: 120000, StageMemory: stageMemory,
		Routes: routes,
	})
	if err != nil {
		for i := 0; i < len(stages); i++ {
			d := <-doneCh
			if d.err != nil {
				t.Logf("donor %s ended: %v", d.stage, d.err)
			}
		}
		t.Fatalf("real model pipeline request: %v", err)
	}
	elapsed := time.Since(start)
	if len(resp.OutputTokens) != 1 || resp.OutputTokens[0] != wantToken {
		t.Fatalf("output tokens = %v, want [%d]", resp.OutputTokens, wantToken)
	}
	if len(resp.Stages) != len(desc.Stages) {
		t.Fatalf("stages executed = %d, want %d", len(resp.Stages), len(desc.Stages))
	}
	seenDonors := map[string]bool{}
	for i, sr := range resp.Stages {
		if sr.Stage != desc.Stages[i].ID {
			t.Fatalf("stage order %d = %s, want %s", i, sr.Stage, desc.Stages[i].ID)
		}
		if sr.Receipt == nil || sr.LeaseID == "" || sr.ReceiptID == "" {
			t.Fatalf("stage %s missing receipt: %+v", sr.Stage, sr)
		}
		if seenDonors[sr.DonorID] {
			t.Fatalf("stage %s reused donor %s", sr.Stage, sr.DonorID)
		}
		seenDonors[sr.DonorID] = true
	}
	for i := 0; i < len(stages); i++ {
		select {
		case d := <-doneCh:
			if d.err != nil {
				t.Fatalf("stage donor %s: %v", d.stage, d.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("stage donor did not finish")
		}
	}
	t.Logf("real-model pipeline: %d stages, %d distinct donors, token=%d, elapsed=%s",
		len(resp.Stages), len(seenDonors), resp.OutputTokens[0], elapsed.Round(time.Millisecond))
}

func descStageBatch(d *pipeline.Descriptor, stageID string) uint64 {
	for _, st := range d.Stages {
		if st.ID == stageID {
			return uint64(st.MaxBatch)
		}
	}
	return 1
}
