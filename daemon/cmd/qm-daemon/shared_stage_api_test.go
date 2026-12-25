package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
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

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/onnx"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func findDaemonTestOnnxRuntime(t *testing.T) string {
	t.Helper()
	if env := os.Getenv("QUILTMESH_TEST_ONNXRUNTIME"); env != "" {
		return env
	}
	for _, pattern := range []string{
		"/usr/lib/x86_64-linux-gnu/libonnxruntime.so.1.*",
		"/usr/lib/aarch64-linux-gnu/libonnxruntime.so.1.*",
		"/usr/lib/libonnxruntime.so.1.*",
		"/usr/local/lib/libonnxruntime.so*",
		"/opt/homebrew/lib/libonnxruntime*.dylib",
	} {
		if matches, _ := filepath.Glob(pattern); len(matches) > 0 {
			return matches[len(matches)-1]
		}
	}
	t.Skip("ONNX Runtime shared library not available for real stage daemon test")
	return ""
}

func buildStageExecutorBinary(t *testing.T, dir string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test source path")
	}
	daemonRoot := filepath.Join(filepath.Dir(file), "..", "..")
	exe := filepath.Join(dir, "qm-stage-exec")
	cmd := exec.Command("go", "build", "-p", "8", "-o", exe, "./cmd/qm-stage-exec")
	cmd.Dir = daemonRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("qm-stage-exec build unavailable (requires cgo): %v\n%s", err, out)
	}
	return exe
}

func TestRealDaemonSharedStageDonorOnnxRuntime(t *testing.T) {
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

	// Real synthetic ONNX stage: y = x + 0 for an i64 tensor larger than the
	// former 16 MiB chunked cap, exercising chunked stage framing beyond 16 MiB.
	const stageElems = 2_200_000
	graph, err := onnx.SyntheticAddModel("x", "y", "i64", []int64{stageElems})
	if err != nil {
		t.Fatal(err)
	}
	graphSHA := sha256.Sum256(graph)
	graphSHAHex := hex.EncodeToString(graphSHA[:])
	seq := []pipeline.ShapeDim{{Fixed: stageElems}}
	desc := &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
		AllowedCompression: []string{"none"},
		Stages: []pipeline.Stage{{
			ID: "embed", Order: 0, GraphFile: "stage.onnx",
			Inputs:  []pipeline.TensorSpec{{Name: "x", DType: "i64", Shape: seq}},
			Outputs: []pipeline.TensorSpec{{Name: "y", DType: "i64", Shape: seq}},
			Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 64,
		}},
	}
	tokFile := func(name, hash string, size uint64) manifest.File {
		return manifest.File{Path: name, Size: size, SHA256: hash, Sources: []string{"https://huggingface.co/example/stage-model/" + name}}
	}
	m := manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: "example/stage-onnx", Family: "Test", Arch: "stage", Params: 1, ContextMax: 64},
		Variant: manifest.VariantInfo{Format: pipeline.VariantFormat, Name: "onnx-stage", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files: []manifest.File{{
			Path: "stage.onnx", Size: uint64(len(graph)), SHA256: graphSHAHex,
			Sources: []string{"https://huggingface.co/example/stage-model/stage.onnx"},
		}},
		Tiles: []manifest.Tile{{
			Role: "stage", File: 0, Offset: 0, Length: uint64(len(graph)), ID: "tile:" + strings.Repeat("c", 64),
		}},
		License: manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true}, ContentLabels: []string{"general"},
		Tokenizer: &manifest.TokenizerSpec{
			Format: manifest.TokenizerFormatHFBPE, TokenizerPath: "tokenizer.json", TemplatePath: "tokenizer_config.json",
			TemplateHash: manifest.TemplateHashForChatTemplate("{{ messages }}"),
			Files: []manifest.File{
				tokFile("tokenizer.json", strings.Repeat("1", 64), 10),
				tokFile("tokenizer_config.json", strings.Repeat("2", 64), 20),
			},
		},
		Pipeline: desc,
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatalf("stage manifest invalid: %v", err)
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
	writeJSON(filepath.Join(signedDir, "manifests", "stage-model.json"), manEnv)
	rootsPath := filepath.Join(dir, "trust-roots.json")
	writeJSON(rootsPath, map[string]any{"index_keys": []provenance.SignerKeys{indexSigner.Keys()}})

	// Donor store has the verified stage graph locally.
	donorStore, err := store.Open(donorState)
	if err != nil {
		t.Fatal(err)
	}
	graphPath := filepath.Join(donorState, "models", entryID, "stage.onnx")
	if err := os.MkdirAll(filepath.Dir(graphPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(graphPath, graph, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := donorStore.MarkDownloaded(store.LocalModel{
		ID: entryID, Path: graphPath, Size: uint64(len(graph)), SHA256: graphSHAHex,
		Files: []store.LocalFile{{Path: graphPath, Size: uint64(len(graph)), SHA256: graphSHAHex}},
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

	donorCfgPath := filepath.Join(dir, "stage-donor.json")
	writeJSON(donorCfgPath, map[string]any{
		"schema": 0, "relay_url": relaySrv.URL, "relay_ticket": "relay-ticket-stage-0001",
		"session_id": "session-stage-0001", "model_id": entryID, "manifest": digest, "stage": "embed",
		"resource": "cpu", "max_context_tokens": 16, "max_batch_tokens": 4, "max_output_tokens": 4,
		"max_first_quantum_ms": 500, "first_quantum_ms": 2, "wait_deadline_ms": 0,
		"kv_layers": 1, "kv_heads": 1, "kv_head_dim": 8, "kv_dtype": "f16",
		"queue": map[string]any{
			"max_entries": 4, "max_per_session": 2, "max_active": 1,
			"max_wait_ms": 5000, "ready_timeout_ms": 2000,
			"estimated_service_ms": 100, "poll_interval_ms": 10,
		},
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
	// Before Shared mode is explicitly enabled the donor must open no relay
	// connection and announce no stage route.
	time.Sleep(250 * time.Millisecond)
	if _, count := recorder.snapshot(); count != 0 {
		t.Fatalf("stage donor contacted relay %d times while Local", count)
	}
	waitNativeEnabled(t, client, cfg, govState, true)
	enableNativeDisk(t, client, cfg, govState, 1<<30)
	// A >16 MiB encrypted stage transfer under the race detector can take more
	// than the default 2s lease; raise the test envelope lease TTL explicitly.
	rawToken, err := os.ReadFile(filepath.Join(govState, "native-approval.token"))
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]any
	decodeJSONToMap(t, daemonRequest(t, client, cfg, http.MethodGet, "/api/governor", "", nil), &env)
	env["leaseMs"] = 10000
	leaseBody, _ := json.Marshal(env)
	leaseResp := daemonRequest(t, client, cfg, http.MethodPut, "/api/governor/native", string(leaseBody), map[string]string{
		"X-QM-Native-Approval": strings.TrimSpace(string(rawToken)),
	})
	leaseRaw, _ := io.ReadAll(leaseResp.Body)
	leaseResp.Body.Close()
	if leaseResp.StatusCode != http.StatusOK {
		t.Fatalf("native lease TTL update status=%d body=%s", leaseResp.StatusCode, leaseRaw)
	}

	trackerClient := tracker.NewClient(trackerSrv.URL, trackerSrv.Client())
	var hint tracker.RouteHint
	deadline := time.Now().Add(8 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		listed, err := trackerClient.Routes(ctx, digest, "embed")
		cancel()
		if err == nil && len(listed.Routes) > 0 {
			hint = listed.Routes[0].Hint
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stage route hint not announced: err=%v output=%s", err, output.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if hint.Stage != "embed" || hint.Manifest != digest || hint.SessionID != "session-stage-0001" ||
		hint.RelayURL != relaySrv.URL || hint.RelayTicket != "relay-ticket-stage-0001" || hint.DonorID == "" {
		t.Fatalf("announced stage hint = %+v", hint)
	}

	// Request one real ONNX stage execution through the encrypted relay using
	// a >1 MiB tensor so input/output chunk frames are exercised end-to-end.
	body := make([]byte, stageElems*8)
	for i := range body {
		body[i] = byte(i*13 + 5)
	}
	copy(body, []byte("QM-STAGE-TENSOR-CANARY!!"))
	inSpec := sharedproto.TensorSpec{Name: "x", DType: "i64", Shape: []uint64{stageElems}}
	specDigest := sharedproto.HashBytes([]byte("stage-spec"))
	_, reqKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	peer, err := sharednet.OpenPeer(reqCtx, sharednet.PeerConfig{
		RelayURL: hint.RelayURL, RelayTicket: hint.RelayTicket, SessionID: hint.SessionID,
		Role: "requester", Mode: sharedflow.ModePipeline, HTTP: relaySrv.Client(), Wait: 50 * time.Millisecond,
		PeerID: hint.DonorID,
	})
	if err != nil {
		t.Fatalf("open requester peer: %v (output=%s)", err, output.String())
	}
	defer peer.Close()
	resp, err := sharednode.RequestStage(reqCtx, peer, sharednode.StageRequest{
		Manifest: digest, Stage: "embed", SessionID: hint.SessionID, RelayTicket: hint.RelayTicket,
		Input: inSpec, InputData: body, InputSpecDigest: specDigest, OutputSpecDigest: specDigest,
		MaxSteps: 1, DeadlineMs: 8000, ContextLen: 16, Batch: 1,
		RequesterKey: reqKey, DonorID: hint.DonorID,
		Queue: &sharednode.QueueRequest{},
	})
	if err != nil {
		t.Fatalf("request stage: %v output=%s", err, output.String())
	}
	if resp.Output.Name != "y" || resp.Output.DType != "i64" || len(resp.Output.Shape) != 1 ||
		resp.Output.Shape[0] != stageElems || len(resp.OutputData) != len(body) || !bytes.Equal(resp.OutputData, body) {
		t.Fatalf("stage output = %+v data-bytes=%d", resp.Output, len(resp.OutputData))
	}
	if resp.OutputCount < 2 {
		t.Fatalf("large stage output was not chunked: frames=%d", resp.OutputCount)
	}
	if resp.Receipt == nil || resp.Receipt.Receipt.Kind != "stage_steps" || resp.Receipt.Receipt.Stage != "embed" ||
		resp.Receipt.Receipt.Manifest != digest {
		t.Fatalf("stage receipt = %+v", resp.Receipt)
	}
	if _, _, err := resp.Receipt.Verify(); err != nil {
		t.Fatalf("verify stage receipt: %v", err)
	}
	if bytes.Contains([]byte(output.String()), []byte("QM-STAGE-TENSOR-CANARY")) {
		t.Fatalf("daemon output leaked tensor canary: %s", output.String())
	}
	// Successful stage completion automatically populates only the verified
	// signed stage slice into the opted-in donor cache.
	cacheID := cache.SliceEntryID(digest, "embed")
	cacheDeadline := time.Now().Add(5 * time.Second)
	for {
		respCache := daemonRequest(t, client, cfg, http.MethodGet, "/api/cache", "", nil)
		var cacheResp struct {
			Entries []cache.Entry `json:"entries"`
		}
		rawCache, _ := io.ReadAll(respCache.Body)
		respCache.Body.Close()
		if respCache.StatusCode == http.StatusOK {
			if err := json.Unmarshal(rawCache, &cacheResp); err != nil {
				t.Fatalf("decode cache: %v body=%s", err, rawCache)
			}
			for _, ce := range cacheResp.Entries {
				if ce.ID == cacheID {
					if ce.Manifest != digest || len(ce.Files) != 1 || ce.Files[0].Name != "stage.onnx" ||
						ce.Size != uint64(len(graph)) || ce.Files[0].SHA256 != graphSHAHex {
						t.Fatalf("cached stage slice = %+v", ce)
					}
					goto cachePopulated
				}
			}
		}
		if time.Now().After(cacheDeadline) {
			t.Fatalf("stage slice %s was not populated in donor cache: %s", cacheID, rawCache)
		}
		time.Sleep(25 * time.Millisecond)
	}
cachePopulated:
	// Activity log and persisted state contain no tensor canary.
	respHTTP := daemonRequest(t, client, cfg, http.MethodGet, "/api/activity?limit=50", "", nil)
	rawActivity, _ := io.ReadAll(respHTTP.Body)
	respHTTP.Body.Close()
	if respHTTP.StatusCode != http.StatusOK || bytes.Contains(rawActivity, []byte("QM-STAGE-TENSOR-CANARY")) {
		t.Fatalf("activity status=%d body=%s", respHTTP.StatusCode, rawActivity)
	}
	if err := filepath.Walk(donorState, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || !info.Mode().IsRegular() {
			return nil
		}
		if info.Size() > 4<<20 {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr == nil && bytes.Contains(raw, []byte("QM-STAGE-TENSOR-CANARY")) {
			t.Errorf("state file %s leaked tensor canary", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		stopped = true
		if err != nil {
			t.Fatalf("daemon exit: %v output=%s", err, output.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("daemon did not exit on stdin close; output=%s", output.String())
	}
}
