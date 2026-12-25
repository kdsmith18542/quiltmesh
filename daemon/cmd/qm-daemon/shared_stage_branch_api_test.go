package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

func TestRealDaemonBranchStageOnnxRuntime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("real subprocess test uses Unix shell/test helpers")
	}
	onnxRuntime := findDaemonTestOnnxRuntime(t)
	dir := t.TempDir()
	helperExe := buildStageExecutorBinary(t, dir)
	donorState := filepath.Join(dir, "donor-state")
	govState := filepath.Join(dir, "governor-state")
	for _, d := range []string{donorState, govState} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Real multi-input ONNX join stage: joined = left_out + right_out.
	joinGraph, err := onnx.SyntheticAddGraphModel(
		[]onnx.SyntheticTensorDesc{
			{Name: "left_out", DType: "i64", Shape: []int64{3}},
			{Name: "right_out", DType: "i64", Shape: []int64{3}},
		},
		[]onnx.SyntheticTensorDesc{{Name: "joined", DType: "i64", Shape: []int64{3}}},
		[]onnx.SyntheticAddNode{{Inputs: []string{"left_out", "right_out"}, Outputs: []string{"joined"}}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	placeholder, err := onnx.SyntheticAddModel("proxy_in", "proxy_out", "i64", []int64{3})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"embed.onnx": placeholder, "left.onnx": placeholder, "right.onnx": placeholder,
		"join.onnx": joinGraph, "head.onnx": placeholder,
	}
	hashHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	seq := []pipeline.ShapeDim{{Sequence: true}}
	specI64 := func(name string) pipeline.TensorSpec {
		return pipeline.TensorSpec{Name: name, DType: "i64", Shape: seq}
	}
	desc := &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
		AllowedCompression: []string{"none"},
		Stages: []pipeline.Stage{
			{ID: "embed", Order: 0, GraphFile: "embed.onnx",
				Inputs:  []pipeline.TensorSpec{specI64("input_ids")},
				Outputs: []pipeline.TensorSpec{specI64("left_in"), specI64("right_in")},
				Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 64},
			{ID: "left", Order: 1, GraphFile: "left.onnx",
				Inputs:  []pipeline.TensorSpec{specI64("left_in")},
				Outputs: []pipeline.TensorSpec{specI64("left_out")},
				Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 64},
			{ID: "right", Order: 2, GraphFile: "right.onnx",
				Inputs:  []pipeline.TensorSpec{specI64("right_in")},
				Outputs: []pipeline.TensorSpec{specI64("right_out")},
				Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 64},
			{ID: "join", Order: 3, GraphFile: "join.onnx",
				Inputs:  []pipeline.TensorSpec{specI64("left_out"), specI64("right_out")},
				Outputs: []pipeline.TensorSpec{specI64("joined")},
				Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 64},
			{ID: "head", Order: 4, GraphFile: "head.onnx",
				Inputs:  []pipeline.TensorSpec{specI64("joined")},
				Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: seq}},
				Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 64},
		},
		Edges: []pipeline.Edge{
			{From: "embed", To: "left"}, {From: "embed", To: "right"},
			{From: "left", To: "join"}, {From: "right", To: "join"}, {From: "join", To: "head"},
		},
	}
	m := manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: "example/branch-onnx", Family: "Test", Arch: "branch", Params: 1, ContextMax: 64},
		Variant: manifest.VariantInfo{Format: pipeline.VariantFormat, Name: "onnx-branch", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		License: manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true}, ContentLabels: []string{"general"},
		Tokenizer: &manifest.TokenizerSpec{
			Format: manifest.TokenizerFormatHFBPE, TokenizerPath: "tokenizer.json", TemplatePath: "tokenizer_config.json",
			TemplateHash: manifest.TemplateHashForChatTemplate("{{ messages }}"),
			Files: []manifest.File{
				{Path: "tokenizer.json", Size: 10, SHA256: strings.Repeat("1", 64), Sources: []string{"https://huggingface.co/example/tokenizer.json"}},
				{Path: "tokenizer_config.json", Size: 20, SHA256: strings.Repeat("2", 64), Sources: []string{"https://huggingface.co/example/tokenizer_config.json"}},
			},
		},
		Pipeline: desc,
	}
	names := []string{"embed.onnx", "left.onnx", "right.onnx", "join.onnx", "head.onnx"}
	for i, name := range names {
		b := files[name]
		m.Files = append(m.Files, manifest.File{
			Path: name, Size: uint64(len(b)), SHA256: hashHex(b),
			Sources: []string{"https://huggingface.co/example/branch/" + name},
		})
		tileByte := hex.EncodeToString([]byte{byte('a' + i)})
		m.Tiles = append(m.Tiles, manifest.Tile{Role: "stage", File: i, Offset: 0, Length: uint64(len(b)), ID: "tile:" + strings.Repeat(tileByte, 32)})
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatalf("branch manifest invalid: %v", err)
	}
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	entryID := "qm-" + strings.TrimPrefix(digest, "man:")[:16]

	indexSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	tilerSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	writeJSON := func(path string, v any) {
		t.Helper()
		raw, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	signedDir := filepath.Join(dir, "signed-catalog")
	listEnv, err := provenance.SignTilerList(indexSigner, &provenance.TilerList{
		Schema: 0, Tilers: []provenance.TrustedTiler{{Name: "test-tiler", Keys: tilerSigner.Keys()}},
		Hosts: []string{"huggingface.co"}, Expires: time.Now().Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	writeJSON(filepath.Join(signedDir, "tiler-list.json"), listEnv)
	manEnv, err := provenance.SignManifest(tilerSigner, &m)
	if err != nil {
		t.Fatal(err)
	}
	writeJSON(filepath.Join(signedDir, "manifests", "branch-model.json"), manEnv)
	rootsPath := filepath.Join(dir, "trust-roots.json")
	writeJSON(rootsPath, map[string]any{"index_keys": []provenance.SignerKeys{indexSigner.Keys()}})

	// Donor local store has only the join stage graph file it serves.
	donorStore, err := store.Open(donorState)
	if err != nil {
		t.Fatal(err)
	}
	joinPath := filepath.Join(donorState, "models", entryID, "join.onnx")
	if err := os.MkdirAll(filepath.Dir(joinPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(joinPath, joinGraph, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := donorStore.MarkDownloaded(store.LocalModel{
		ID: entryID, Path: joinPath, Size: uint64(len(joinGraph)), SHA256: hashHex(joinGraph),
		Files: []store.LocalFile{{Path: joinPath, Size: uint64(len(joinGraph)), SHA256: hashHex(joinGraph)}},
	}); err != nil {
		t.Fatal(err)
	}

	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	defer relay.Close()
	recorder := &relayRecorder{next: relay.Handler()}
	relaySrv := httptest.NewTLSServer(recorder)
	defer relaySrv.Close()
	caPath := filepath.Join(dir, "shared-ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: relaySrv.Certificate().Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	trackerSrv := httptest.NewServer(tracker.New(time.Hour, 1800).Handler())
	defer trackerSrv.Close()
	const relayTicket = "relay-ticket-branch-0001"
	donorCfgPath := filepath.Join(dir, "stage-branch-donor.json")
	writeJSON(donorCfgPath, map[string]any{
		"schema": 0, "relay_url": relaySrv.URL, "relay_ticket": relayTicket,
		"session_id": "session-branch-join1", "model_id": entryID, "manifest": digest, "stage": "join",
		"resource": "cpu", "max_context_tokens": 16, "max_batch_tokens": 4, "max_output_tokens": 4,
		"max_first_quantum_ms": 500, "first_quantum_ms": 2, "wait_deadline_ms": 0,
		"kv_layers": 1, "kv_heads": 1, "kv_head_dim": 8, "kv_dtype": "f16",
	})
	govExe := buildGovernorBinary(t, dir)
	gov, _ := startTestGovernor(t, govExe, govState)
	defer gov.stop(true)
	cmd := exec.Command(os.Args[0],
		"-state-dir", donorState,
		"-addr", "127.0.0.1:0",
		"-sidecar", filepath.Join(dir, "no-sidecar"),
		"-requests-url", "",
		"-governor-config", filepath.Join(govState, "governor.json"),
		"-watch-stdin",
		"-shared-ca-cert", caPath,
		"-signed-catalog", signedDir,
		"-trust-roots", rootsPath,
		"-tracker", trackerSrv.URL,
		"-shared-donor-config", donorCfgPath,
		"-stage-executor", helperExe,
		"-stage-onnxruntime", onnxRuntime,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output := &lockedBuffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Env = append(os.Environ(), "QM_DAEMON_TEST_SUBPROCESS=1", "QUILTMESH_METERED=0", "QUILTMESH_STATE_DIR="+donorState)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()
	cfg := waitDaemonConfigSafe(t, donorState, output)
	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	waitForDaemonHealth(t, client, cfg)
	waitNativeEnabled(t, client, cfg, govState, true)
	trackerClient := tracker.NewClient(trackerSrv.URL, trackerSrv.Client())
	var hint tracker.RouteHint
	deadline := time.Now().Add(8 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		listed, err := trackerClient.Routes(ctx, digest, "join")
		cancel()
		if err == nil && len(listed.Routes) > 0 {
			hint = listed.Routes[0].Hint
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("join stage route not announced: err=%v output=%s", err, output.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if hint.Stage != "join" || hint.DonorID == "" || hint.SessionID != "session-branch-join1" {
		t.Fatalf("join route hint = %+v", hint)
	}

	now := time.Now().UTC()
	makeRoute := func(key ed25519.PrivateKey, stage, sessionID string) warmroute.RouteEntry {
		return warmroute.RouteEntry{
			Manifest: digest, DonorID: identity.NodeID(key.Public().(ed25519.PublicKey)),
			RelayURL: relaySrv.URL, RelayTicket: relayTicket, SessionID: sessionID,
			Stage: stage, Loaded: true, MemoryBytes: 64, ContextMax: 64, MaxBatch: 4,
			LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(2 * time.Minute),
		}
	}
	_, embedKey, _ := ed25519.GenerateKey(nil)
	_, leftKey, _ := ed25519.GenerateKey(nil)
	_, rightKey, _ := ed25519.GenerateKey(nil)
	_, headKey, _ := ed25519.GenerateKey(nil)
	routes := []warmroute.RouteEntry{
		makeRoute(embedKey, "embed", "session-branch-embed1"),
		makeRoute(leftKey, "left", "session-branch-left1"),
		makeRoute(rightKey, "right", "session-branch-right1"),
		{
			Manifest: digest, DonorID: hint.DonorID, RelayURL: hint.RelayURL, RelayTicket: hint.RelayTicket,
			SessionID: hint.SessionID, Stage: "join", Loaded: true, MemoryBytes: 64,
			ContextMax: 64, MaxBatch: 4, LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(2 * time.Minute),
		},
		makeRoute(headKey, "head", "session-branch-head1"),
	}
	// Start test-side donors for the other DAG stages.
	type donorDone struct {
		stage string
		err   error
	}
	doneCh := make(chan donorDone, 4)
	inputSpec := func(name string) sharedproto.TensorSpec {
		return sharedproto.TensorSpec{Name: name, DType: "i64", Shape: []uint64{3}}
	}
	startDonor := func(route warmroute.RouteEntry, key ed25519.PrivateKey, fn func([]sharednode.StageTensor) ([]sharednode.StageTensor, error), expected []string) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
				RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
				Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
				IdentityKey: key,
				HTTP:        relaySrv.Client(), Wait: 50 * time.Millisecond,
			})
			if err != nil {
				doneCh <- donorDone{stage: route.Stage, err: err}
				return
			}
			defer peer.Close()
			echo := sharedproto.TensorSpec{Name: expected[0], DType: "i64", Shape: []uint64{1}}
			_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
				Manifest: digest, Stage: route.Stage, Tensor: echo, DonorKey: key,
				ValidateInputs: func(got []sharednode.StageTensor) error {
					if len(got) != len(expected) {
						return sharednode.ErrInvalidConfig
					}
					for i, want := range expected {
						if got[i].Tensor.Name != want || got[i].Tensor.DType != "i64" || len(got[i].Tensor.Shape) != 1 || got[i].Tensor.Shape[0] != 3 {
							return sharednode.ErrInvalidConfig
						}
					}
					return nil
				},
				ExecuteTensors: sharednode.MultiStageExecutorFunc(func(_ context.Context, _ string, in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
					return fn(in)
				}),
			})
			doneCh <- donorDone{stage: route.Stage, err: err}
		}()
	}
	startDonor(routes[0], embedKey, func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		left := append([]byte(nil), in[0].Data...)
		right := make([]byte, 24)
		for i := 0; i < 3; i++ {
			v := binary.LittleEndian.Uint64(left[i*8:])
			binary.LittleEndian.PutUint64(right[i*8:], v+10)
		}
		return []sharednode.StageTensor{
			{Tensor: inputSpec("left_in"), Data: left},
			{Tensor: inputSpec("right_in"), Data: right},
		}, nil
	}, []string{"input_ids"})
	startDonor(routes[1], leftKey, func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		return []sharednode.StageTensor{{Tensor: inputSpec("left_out"), Data: append([]byte(nil), in[0].Data...)}}, nil
	}, []string{"left_in"})
	startDonor(routes[2], rightKey, func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		return []sharednode.StageTensor{{Tensor: inputSpec("right_out"), Data: append([]byte(nil), in[0].Data...)}}, nil
	}, []string{"right_in"})
	startDonor(routes[4], headKey, func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		out := make([]byte, 12)
		for i := 0; i < 3; i++ {
			v := binary.LittleEndian.Uint64(in[0].Data[i*8:])
			binary.LittleEndian.PutUint32(out[i*4:], uint32(v+100))
		}
		return []sharednode.StageTensor{{
			Tensor: sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{3}}, Data: out,
		}}, nil
	}, []string{"joined"})

	_, ledgerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(dir, "branch-ledger.json"), identity.NodeID(ledgerKey.Public().(ed25519.PublicKey)), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 16,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &sharedrequester.Service{Ledger: ledger, HTTP: relaySrv.Client()}
	resp, err := svc.RequestPipelineShared(context.Background(), sharedrequester.PipelineRequest{
		Manifest: digest, TemplateHash: m.Tokenizer.TemplateHash, PromptTokens: []uint64{7, 8, 9},
		Descriptor: desc, MaxContext: 16, DeadlineMs: 10000,
		StageMemory: map[string]uint64{"embed": 8, "left": 8, "right": 8, "join": 8, "head": 8},
		Routes:      routes,
	})
	if err != nil {
		t.Fatalf("branch pipeline over real daemon join stage: %v output=%s", err, output.String())
	}
	wantTokens := []uint64{124, 126, 128}
	if len(resp.OutputTokens) != 3 || resp.OutputTokens[0] != wantTokens[0] || resp.OutputTokens[1] != wantTokens[1] || resp.OutputTokens[2] != wantTokens[2] {
		t.Fatalf("branch output tokens = %v, want %v", resp.OutputTokens, wantTokens)
	}
	if len(resp.Stages) != 5 {
		t.Fatalf("branch stages = %+v", resp.Stages)
	}
	joinDonor := ""
	for _, sr := range resp.Stages {
		if sr.Receipt == nil || sr.LeaseID == "" {
			t.Fatalf("branch stage missing receipt: %+v", sr)
		}
		if sr.Stage == "join" {
			joinDonor = sr.DonorID
		}
	}
	if joinDonor != hint.DonorID {
		t.Fatalf("join stage donor = %q, want real daemon donor %q", joinDonor, hint.DonorID)
	}
	for i := 0; i < 4; i++ {
		select {
		case d := <-doneCh:
			if d.err != nil {
				t.Fatalf("test donor %s: %v", d.stage, d.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("test donor did not finish")
		}
	}
	if bytes.Contains([]byte(output.String()), []byte("124,126,128")) || bytes.Contains([]byte(output.String()), []byte("7,8,9")) {
		t.Fatalf("daemon output leaked branch token values: %s", output.String())
	}
	// Activity stayed metadata-only.
	respHTTP := daemonRequest(t, client, cfg, http.MethodGet, "/api/activity?limit=50", "", nil)
	rawActivity, _ := io.ReadAll(respHTTP.Body)
	respHTTP.Body.Close()
	if respHTTP.StatusCode != http.StatusOK || bytes.Contains(rawActivity, []byte("124,126,128")) {
		t.Fatalf("activity status=%d body=%s", respHTTP.StatusCode, rawActivity)
	}
	_ = stdin.Close()
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()
	select {
	case err := <-wait:
		stopped = true
		if err != nil {
			t.Fatalf("daemon exit: %v output=%s", err, output.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("daemon did not exit on stdin close; output=%s", output.String())
	}
}
