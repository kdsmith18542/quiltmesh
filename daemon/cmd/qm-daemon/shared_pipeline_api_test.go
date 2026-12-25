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
	"errors"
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

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tokenizer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

func byteLevelTokenizerVocab() map[string]uint64 {
	bs := make([]int, 0, 256)
	for b := int('!'); b <= int('~'); b++ {
		bs = append(bs, b)
	}
	for b := 0xA1; b <= 0xAC; b++ {
		bs = append(bs, b)
	}
	for b := 0xAE; b <= 0xFF; b++ {
		bs = append(bs, b)
	}
	cs := append([]int(nil), bs...)
	seen := map[int]bool{}
	for _, b := range bs {
		seen[b] = true
	}
	n := 0
	for b := 0; b < 256; b++ {
		if !seen[b] {
			bs = append(bs, b)
			cs = append(cs, 256+n)
			n++
		}
	}
	vocab := make(map[string]uint64, 256)
	for i, b := range bs {
		vocab[string(rune(cs[i]))] = uint64(b)
	}
	return vocab
}

func TestRealDaemonSharedPipelineTokenizerChatTemplatePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("real subprocess test uses Unix shell/test helpers")
	}
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	govStateDir := filepath.Join(dir, "governor-state")
	for _, d := range []string{stateDir, govStateDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Synthetic signed byte-level tokenizer + chat template.
	chatTemplate := `{% for m in messages %}{{ m.role }}:{{ m.content }};{% endfor %}{% if add_generation_prompt %}assistant:{% endif %}`
	tokDoc, err := json.Marshal(map[string]any{
		"normalizer":    map[string]any{"type": "NFC"},
		"pre_tokenizer": map[string]any{"type": "ByteLevel", "use_regex": false},
		"decoder":       map[string]any{"type": "ByteLevel", "use_regex": false},
		"model":         map[string]any{"type": "BPE", "vocab": byteLevelTokenizerVocab(), "merges": []any{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgDoc, err := json.Marshal(map[string]any{"chat_template": chatTemplate})
	if err != nil {
		t.Fatal(err)
	}
	hashHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	tokSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tokenizer.json":
			_, _ = w.Write(tokDoc)
		case "/tokenizer_config.json":
			_, _ = w.Write(cfgDoc)
		default:
			http.NotFound(w, r)
		}
	}))
	defer tokSrv.Close()
	tokHost := strings.Split(strings.TrimPrefix(tokSrv.URL, "https://"), ":")[0]
	templateHash := manifest.TemplateHashForChatTemplate(chatTemplate)
	tokSpec := &manifest.TokenizerSpec{
		Format: manifest.TokenizerFormatHFBPE, TokenizerPath: "tokenizer.json", TemplatePath: "tokenizer_config.json",
		TemplateHash: templateHash,
		Files: []manifest.File{
			{Path: "tokenizer.json", Size: uint64(len(tokDoc)), SHA256: hashHex(tokDoc), Sources: []string{tokSrv.URL + "/tokenizer.json"}},
			{Path: "tokenizer_config.json", Size: uint64(len(cfgDoc)), SHA256: hashHex(cfgDoc), Sources: []string{tokSrv.URL + "/tokenizer_config.json"}},
		},
	}

	const promptCanary = "QM-PIPELINE-PROMPT-1f2a"
	const replyCanary = "QM-PIPELINE-REPLY-3c4d"
	messages := []map[string]string{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": promptCanary},
	}
	seq := []pipeline.ShapeDim{{Sequence: true}}
	desc := &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat, AllowedCompression: []string{"none"},
		Stages: []pipeline.Stage{
			{
				ID: "embed", Order: 0, GraphFile: "embed.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: seq}},
				Outputs: []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: seq}},
				Ops:     []string{"Gather"}, MaxBatch: 4, ContextMax: 2048,
			},
			{
				ID: "head", Order: 1, GraphFile: "head.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: seq}},
				Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: seq}},
				Ops:     []string{"MatMul"}, MaxBatch: 4, ContextMax: 2048,
			},
		},
		Edges: []pipeline.Edge{{From: "embed", To: "head"}},
	}
	graphBytes := []byte("onnx")
	m := manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: "example/pipeline-model", Family: "Test", Arch: "pipeline", Params: 1, ContextMax: 1024},
		Variant: manifest.VariantInfo{Format: pipeline.VariantFormat, Name: "onnx-pipeline", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files: []manifest.File{
			{Path: "embed.onnx", Size: uint64(len(graphBytes)), SHA256: hashHex(graphBytes), Sources: []string{"https://huggingface.co/example/embed.onnx"}},
			{Path: "head.onnx", Size: uint64(len(graphBytes)), SHA256: hashHex(graphBytes), Sources: []string{"https://huggingface.co/example/head.onnx"}},
		},
		Tiles: []manifest.Tile{
			{Role: "embed", File: 0, Offset: 0, Length: uint64(len(graphBytes)), ID: "tile:" + strings.Repeat("a", 64)},
			{Role: "head", File: 1, Offset: 0, Length: uint64(len(graphBytes)), ID: "tile:" + strings.Repeat("b", 64)},
		},
		License: manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true}, ContentLabels: []string{"general"},
		Tokenizer: tokSpec, Pipeline: desc,
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatalf("pipeline manifest invalid: %v", err)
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
	signedDir := filepath.Join(dir, "signed-catalog")
	writeFile := func(path string, v any) {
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
	listEnv, err := provenance.SignTilerList(indexSigner, &provenance.TilerList{
		Schema: 0, Tilers: []provenance.TrustedTiler{{Name: "test-tiler", Keys: tilerSigner.Keys()}},
		Hosts: []string{tokHost}, Expires: time.Now().Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(filepath.Join(signedDir, "tiler-list.json"), listEnv)
	manEnv, err := provenance.SignManifest(tilerSigner, &m)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(filepath.Join(signedDir, "manifests", "pipeline-model.json"), manEnv)
	rootsPath := filepath.Join(dir, "trust-roots.json")
	writeFile(rootsPath, map[string]any{"index_keys": []provenance.SignerKeys{indexSigner.Keys()}})
	if entries, _, _, err := catalog.LoadSignedDir(signedDir, []provenance.SignerKeys{indexSigner.Keys()}, time.Now()); err != nil || len(entries) != 1 || entries[0].ID != entryID {
		t.Fatalf("signed pipeline catalog: entries=%+v err=%v want=%s", entries, err, entryID)
	}

	// Compute expected prompt tokens through the same signed-asset tokenizer
	// path and assert the chat-template transcript explicitly.
	tok, err := tokenizer.Parse(tokSpec, map[string][]byte{"tokenizer.json": tokDoc, "tokenizer_config.json": cfgDoc})
	if err != nil {
		t.Fatalf("parse tokenizer: %v", err)
	}
	chatMsgs := []tokenizer.ChatMessage{{Role: "system", Content: "sys"}, {Role: "user", Content: promptCanary}}
	enableThinking := false
	rendered, err := tok.ApplyChatTemplate(chatMsgs, tokenizer.ChatOptions{AddGenerationPrompt: true, EnableThinking: &enableThinking})
	if err != nil {
		t.Fatal(err)
	}
	wantRendered := "system:sys;user:" + promptCanary + ";assistant:"
	if rendered != wantRendered {
		t.Fatalf("rendered chat template = %q, want %q", rendered, wantRendered)
	}
	promptTokens, err := tok.Encode(rendered)
	if err != nil {
		t.Fatal(err)
	}
	replyTokens, err := tok.Encode(replyCanary)
	if err != nil {
		t.Fatal(err)
	}
	promptData := make([]byte, len(promptTokens)*8)
	for i, tokID := range promptTokens {
		binary.LittleEndian.PutUint64(promptData[i*8:], tokID)
	}
	replyData := make([]byte, len(replyTokens)*4)
	for i, tokID := range replyTokens {
		binary.LittleEndian.PutUint32(replyData[i*4:], uint32(tokID))
	}

	// Real loopback TLS relay + real requester daemon; test-side stage donor
	// peers serve the signed pipeline over encrypted relay sessions.
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	relaySrv := httptest.NewTLSServer(relay.Handler())
	defer relaySrv.Close()
	defer relay.Close()
	caPath := filepath.Join(dir, "shared-ca.pem")
	caPEM := append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: relaySrv.Certificate().Raw}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tokSrv.Certificate().Raw})...,
	)
	if err := os.WriteFile(caPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}

	govExe := buildGovernorBinary(t, dir)
	gov, _ := startTestGovernor(t, govExe, govStateDir)
	defer gov.stop(true)

	cmd := exec.Command(os.Args[0],
		"-state-dir", stateDir,
		"-addr", "127.0.0.1:0",
		"-sidecar", filepath.Join(dir, "no-sidecar"),
		"-requests-url", "",
		"-governor-config", filepath.Join(govStateDir, "governor.json"),
		"-watch-stdin",
		"-shared-ca-cert", caPath,
		"-signed-catalog", signedDir,
		"-trust-roots", rootsPath,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output := &lockedBuffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Env = append(os.Environ(), "QM_DAEMON_TEST_SUBPROCESS=1", "QUILTMESH_METERED=0", "QUILTMESH_STATE_DIR="+stateDir)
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
	cfg := waitDaemonConfigSafe(t, stateDir, output)
	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	waitForDaemonHealth(t, client, cfg)
	waitNativeEnabled(t, client, cfg, govStateDir, false)

	_, donor1Key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, donor2Key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donor1ID := identity.NodeID(donor1Key.Public().(ed25519.PublicKey))
	donor2ID := identity.NodeID(donor2Key.Public().(ed25519.PublicKey))
	now := time.Now().UTC()
	routes := []warmroute.RouteEntry{
		{
			Manifest: digest, DonorID: donor1ID, RelayURL: relaySrv.URL,
			RelayTicket: "relay-ticket-real-pipe-01", SessionID: "session-pipe-real-0001",
			Stage: "embed", Loaded: true, MemoryBytes: 64, ContextMax: 2048, MaxBatch: 4,
			LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(2 * time.Minute),
		},
		{
			Manifest: digest, DonorID: donor2ID, RelayURL: relaySrv.URL,
			RelayTicket: "relay-ticket-real-pipe-01", SessionID: "session-pipe-real-0002",
			Stage: "head", Loaded: true, MemoryBytes: 64, ContextMax: 2048, MaxBatch: 4,
			LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(2 * time.Minute),
		},
	}

	donorCtx, cancelDonors := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelDonors()
	donorErr := make(chan error, 2)
	startDonor := func(route warmroute.RouteEntry, key ed25519.PrivateKey, inSpec, outSpec sharedproto.TensorSpec, transform func([]byte) ([]byte, error)) {
		go func() {
			peer, err := sharednet.OpenPeer(donorCtx, sharednet.PeerConfig{
				RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
				Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
				IdentityKey: key,
				HTTP:        relaySrv.Client(), Wait: 50 * time.Millisecond,
			})
			if err != nil {
				donorErr <- err
				return
			}
			defer peer.Close()
			_, err = sharednode.ServeStageDonor(donorCtx, peer, sharednode.StageDonor{
				Manifest: digest, Stage: route.Stage, Tensor: inSpec, OutputTensor: &outSpec,
				DonorKey: key, Transform: func(in []byte) ([]byte, error) {
					return transform(in)
				},
			})
			donorErr <- err
		}()
	}
	inputSpec := sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{uint64(len(promptTokens))}}
	hiddenSpec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{uint64(len(promptTokens))}}
	tokenSpec := sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{uint64(len(replyTokens))}}
	startDonor(routes[0], donor1Key, inputSpec, hiddenSpec, func(in []byte) ([]byte, error) {
		if !bytes.Equal(in, promptData) {
			return nil, errors.New("stage input did not match rendered prompt tokens")
		}
		out := make([]byte, len(promptTokens))
		for i, tokID := range promptTokens {
			out[i] = byte(tokID)
		}
		return out, nil
	})
	startDonor(routes[1], donor2Key, hiddenSpec, tokenSpec, func(in []byte) ([]byte, error) {
		if len(in) != len(promptTokens) {
			return nil, errors.New("stage hidden size mismatch")
		}
		return append([]byte(nil), replyData...), nil
	})

	body, _ := json.Marshal(map[string]any{
		"messages": messages, "maxTokens": 32, "maxContext": 1024, "deadlineMs": 8000,
		"routes": routes,
	})
	resp := daemonRequest(t, client, cfg, http.MethodPost, "/api/models/"+entryID+"/shared-chat", string(body), nil)
	rawResp, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cancelDonors()
		t.Fatalf("shared pipeline chat status=%d body=%s output=%s", resp.StatusCode, rawResp, output.String())
	}
	var result struct {
		Reply     string `json:"reply"`
		Manifest  string `json:"manifest"`
		SessionID string `json:"sessionId"`
		LeaseID   string `json:"leaseId"`
		DonorID   string `json:"donorId"`
		Stages    []struct {
			Stage     string `json:"stage"`
			SessionID string `json:"sessionId"`
			RequestID string `json:"requestId"`
			LeaseID   string `json:"leaseId"`
			DonorID   string `json:"donorId"`
			ReceiptID string `json:"receiptId"`
			Receipt   *struct {
				ReceiptID string `json:"receiptId"`
				Direction string `json:"direction"`
				Credited  uint64 `json:"credited"`
			} `json:"receipt"`
		} `json:"stages"`
	}
	if err := json.Unmarshal(rawResp, &result); err != nil {
		t.Fatal(err)
	}
	if result.Reply != replyCanary || result.Manifest != digest || result.SessionID != "session-pipe-real-0001" ||
		result.DonorID != donor2ID || len(result.Stages) != 2 {
		t.Fatalf("pipeline result = %+v (raw=%s)", result, rawResp)
	}
	if result.Stages[0].Stage != "embed" || result.Stages[1].Stage != "head" ||
		result.Stages[0].DonorID != donor1ID || result.Stages[1].DonorID != donor2ID ||
		result.Stages[0].LeaseID == result.Stages[1].LeaseID || result.Stages[0].ReceiptID == result.Stages[1].ReceiptID ||
		result.Stages[0].Receipt == nil || result.Stages[1].Receipt == nil {
		t.Fatalf("pipeline stages = %+v", result.Stages)
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-donorErr:
			if err != nil {
				t.Fatalf("stage donor %d error: %v", i, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("stage donor %d did not finish", i)
		}
	}
	// Prompt/reply canaries never appear in metadata-only activity or logs.
	resp = daemonRequest(t, client, cfg, http.MethodGet, "/api/activity?limit=50", "", nil)
	rawActivity, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("activity status=%d body=%s", resp.StatusCode, rawActivity)
	}
	if bytes.Contains(rawActivity, []byte(promptCanary)) || bytes.Contains(rawActivity, []byte(replyCanary)) {
		t.Fatalf("activity leaked pipeline content canary: %s", rawActivity)
	}
	if strings.Contains(output.String(), promptCanary) || strings.Contains(output.String(), replyCanary) {
		t.Fatalf("daemon output leaked pipeline content canary: %s", output.String())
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
