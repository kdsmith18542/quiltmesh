package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tokenizer"
)

type fakeSharedRequester struct {
	req          sharedrequester.Request
	resp         *sharedrequester.Response
	err          error
	pipelineReq  sharedrequester.PipelineRequest
	pipelineResp *sharedrequester.PipelineResponse
	pipelineErr  error
	embedReq     sharedrequester.EmbedRequest
	embedResp    *sharedrequester.EmbedResponse
	embedErr     error
	plannedReq   sharedrequester.PlannedRequest
	plannedResp  *sharedrequester.PipelineResponse
	plannedErr   error
}

func (f *fakeSharedRequester) RequestShared(_ context.Context, req sharedrequester.Request) (*sharedrequester.Response, error) {
	f.req = req
	return f.resp, f.err
}

func (f *fakeSharedRequester) RequestPipelineShared(_ context.Context, req sharedrequester.PipelineRequest) (*sharedrequester.PipelineResponse, error) {
	f.pipelineReq = req
	return f.pipelineResp, f.pipelineErr
}

func (f *fakeSharedRequester) RequestEmbedShared(_ context.Context, req sharedrequester.EmbedRequest) (*sharedrequester.EmbedResponse, error) {
	f.embedReq = req
	return f.embedResp, f.embedErr
}

func (f *fakeSharedRequester) RequestPlannedChain(_ context.Context, req sharedrequester.PlannedRequest) (*sharedrequester.PipelineResponse, error) {
	f.plannedReq = req
	return f.plannedResp, f.plannedErr
}

func TestSharedChatAPIGateAndValidation(t *testing.T) {
	env := setup(t)
	fake := &fakeSharedRequester{resp: &sharedrequester.Response{Manifest: "man:test", OutputTokens: []uint64{1, 2}}}
	env.srv.sharedRequester = fake
	h := env.srv.Handler()
	body := `{"manifest":"man:test","templateHash":"sha256:test","promptTokens":[1],"routes":[]}`
	// Local mode refuses Shared requester API until Shared mode is explicitly enabled.
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusConflict {
		t.Fatalf("local shared API = %d %s", w.Code, w.Body)
	}
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	if _, err := env.st.UpdateGovernorEnvelopeNative(envp); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"manifest":1}`, `{"manifest":"x","extra":1}`, `{"manifest":"x"}{}`} {
		if w := request(h, http.MethodPost, "/api/shared/chat", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("bad shared body %q = %d %s", bad, w.Code, w.Body)
		}
	}
	w := request(h, http.MethodPost, "/api/shared/chat", body)
	if w.Code != http.StatusOK || fake.req.Manifest != "man:test" || len(fake.req.PromptTokens) != 1 {
		t.Fatalf("shared API = %d %s req=%+v", w.Code, w.Body, fake.req)
	}
	var resp sharedrequester.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.OutputTokens) != 2 {
		t.Fatalf("shared response = %+v err=%v", resp, err)
	}
	fake.resp = nil
	fake.err = sharedrequester.ErrReceiptRejected
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusConflict {
		t.Fatalf("receipt rejected shared API = %d %s", w.Code, w.Body)
	}
	fake.err = sharedrequester.ErrNoRoute
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusBadRequest {
		t.Fatalf("no route shared API = %d %s", w.Code, w.Body)
	}
	fake.err = sharednode.ErrInvalidConfig
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid config shared API = %d %s", w.Code, w.Body)
	}
	fake.err = context.DeadlineExceeded
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout shared API = %d %s", w.Code, w.Body)
	}
	fake.err = sharedrequester.ErrDiscoveryUnavailable
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusBadGateway {
		t.Fatalf("discovery unavailable shared API = %d %s", w.Code, w.Body)
	}
	env.srv.sharedRequester = nil
	if w := request(h, http.MethodPost, "/api/shared/chat", body); w.Code != http.StatusNotFound {
		t.Fatalf("disabled shared API = %d", w.Code)
	}
}

type fakeSharedTokenizer struct {
	mu           sync.Mutex
	encodeErr    error
	decodeErr    error
	encodeTokens []uint64
	decodeText   string
	lastText     string
	lastManifest string
	lastTokens   []uint64
	lastMessages []tokenizer.ChatMessage
	lastOpts     tokenizer.ChatOptions
	encodeCalls  int
	decodeCalls  int
}

func (f *fakeSharedTokenizer) Encode(_ context.Context, m manifest.Manifest, text string) ([]uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.encodeCalls++
	f.lastText = text
	f.lastManifest = m.Model.ID
	if f.encodeErr != nil {
		return nil, f.encodeErr
	}
	return append([]uint64(nil), f.encodeTokens...), nil
}

func (f *fakeSharedTokenizer) EncodeChat(_ context.Context, m manifest.Manifest, messages []tokenizer.ChatMessage, opts tokenizer.ChatOptions) ([]uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.encodeCalls++
	f.lastManifest = m.Model.ID
	f.lastMessages = append([]tokenizer.ChatMessage(nil), messages...)
	f.lastOpts = opts
	if f.encodeErr != nil {
		return nil, f.encodeErr
	}
	return append([]uint64(nil), f.encodeTokens...), nil
}

func (f *fakeSharedTokenizer) DecodeReply(ctx context.Context, m manifest.Manifest, _, output []uint64) (tokenizer.Reply, error) {
	text, err := f.Decode(ctx, m, output)
	thinking, answer, ok := strings.Cut(text, "</think>")
	if !ok {
		return tokenizer.Reply{Text: text}, err
	}
	return tokenizer.Reply{Thinking: thinking, Text: answer}, err
}

func (f *fakeSharedTokenizer) Decode(_ context.Context, m manifest.Manifest, tokens []uint64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decodeCalls++
	f.lastManifest = m.Model.ID
	f.lastTokens = append([]uint64(nil), tokens...)
	if f.decodeErr != nil {
		return "", f.decodeErr
	}
	return f.decodeText, nil
}

func TestSharedChatTextAPIAndDiscovery(t *testing.T) {
	env := setup(t)
	fakeReq := &fakeSharedRequester{resp: &sharedrequester.Response{
		Manifest: "man:test", RequestID: "req-1", SessionID: "session-1", LeaseID: "lease-1",
		DonorID: "ed25519:donor", OutputTokens: []uint64{33, 44}, ReceiptID: "rcpt:test",
		Receipt: &reciprocity.ApplyResult{ReceiptID: "rcpt:test", Direction: "peer_served_us", Credited: 2},
		Labels: &rolecert.Labels{
			OperatorProvenance: rolecert.OperatorProjectBoost, ContentReadability: rolecert.ReadabilityOperatorReadable,
			Verification: rolecert.VerificationLabels{Manifest: rolecert.ManifestSigned, OperatorRole: true, SpotCheck: rolecert.SpotCheckNone},
		},
	}}
	fakeTok := &fakeSharedTokenizer{encodeTokens: []uint64{11, 22}, decodeText: "restored reply"}
	env.srv.sharedRequester = fakeReq
	env.srv.sharedTokenizer = fakeTok
	h := env.srv.Handler()
	body := `{"messages":[{"role":"user","content":"hello"}],"maxTokens":64,"maxContext":2048,"deadlineMs":5000,"sampling":{"temperatureMilli":300,"seed":7}}`

	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", body); w.Code != http.StatusConflict {
		t.Fatalf("local shared text API = %d %s", w.Code, w.Body)
	}
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	if _, err := env.st.UpdateGovernorEnvelopeNative(envp); err != nil {
		t.Fatal(err)
	}
	// The catalog offers Shared mode only for what donors can serve: embeddings,
	// and the planned chat models where Shared inference is enabled.
	for _, enabled := range []bool{false, true} {
		env.srv.sharedInference = enabled
		w := request(h, http.MethodGet, "/api/catalog", "")
		var models []ModelView
		if err := json.Unmarshal(w.Body.Bytes(), &models); err != nil {
			t.Fatalf("catalog = %d %v", w.Code, err)
		}
		var ready []string
		for _, m := range models {
			if m.SharedReady {
				ready = append(ready, m.ID)
			}
		}
		slices.Sort(ready)
		want := []string{"nomic-embed-text-v1.5-q4km"}
		if enabled {
			want = append(want, "qwen3-8b-q4km", "qwen4-35b-a3b-q4km", "glm-4.7-flash-q4km", "muse-glimmer-1.5-30b-q4k", "qwen3.5-9b-q4km", "kimi-linear-48b-a3b-q4km", "inkling-2-mini-iq4nl")
			slices.Sort(want)
		}
		if !slices.Equal(ready, want) {
			t.Errorf("enabled %v: offered %v, want %v", enabled, ready, want)
		}
	}
	env.srv.sharedInference = false
	w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", body)
	if w.Code != http.StatusOK {
		t.Fatalf("shared text API = %d %s", w.Code, w.Body)
	}
	var resp sharedChatTextResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Reply != "restored reply" || resp.RequestID != "req-1" || resp.LeaseID != "lease-1" ||
		resp.DonorID != "ed25519:donor" || resp.ReceiptID != "rcpt:test" || resp.Receipt == nil ||
		resp.Labels == nil || resp.Labels.OperatorProvenance != rolecert.OperatorProjectBoost ||
		resp.Labels.ContentReadability != rolecert.ReadabilityOperatorReadable || !resp.Labels.Verification.OperatorRole {
		t.Fatalf("shared text response = %+v", resp)
	}
	entry, _ := env.srv.entries["qwen3-0.6b-q8"]
	wantDigest, _ := manifest.Digest(&entry.Manifest)
	if len(fakeTok.lastMessages) != 1 || fakeTok.lastMessages[0].Role != "user" ||
		fakeTok.lastMessages[0].Content != "hello" || !fakeTok.lastOpts.AddGenerationPrompt ||
		fakeTok.lastOpts.EnableThinking == nil || *fakeTok.lastOpts.EnableThinking ||
		fakeTok.lastManifest != entry.Manifest.Model.ID || fakeTok.decodeCalls != 1 ||
		fmt.Sprint(fakeTok.lastTokens) != "[33 44]" {
		t.Fatalf("tokenizer calls messages=%+v opts=%+v manifest=%q tokens=%v",
			fakeTok.lastMessages, fakeTok.lastOpts, fakeTok.lastManifest, fakeTok.lastTokens)
	}
	if fakeReq.req.Manifest != wantDigest || fakeReq.req.TemplateHash != entry.Manifest.Tokenizer.TemplateHash ||
		fmt.Sprint(fakeReq.req.PromptTokens) != "[11 22]" || fakeReq.req.MaxTokens != 64 ||
		fakeReq.req.MaxContext != 2048 || fakeReq.req.DeadlineMs != 5000 ||
		fakeReq.req.Sampling.TemperatureMilli != 300 || fakeReq.req.Sampling.Seed != 7 {
		t.Fatalf("shared requester request = %+v wantDigest=%s", fakeReq.req, wantDigest)
	}

	// Multi-turn messages are rendered through the signed chat template path
	// (here the fake tokenizer records the role/content messages exactly).
	multi := `{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}],"enableThinking":true}`
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", multi); w.Code != http.StatusOK {
		t.Fatalf("multi-turn shared text = %d %s", w.Code, w.Body)
	}
	if len(fakeTok.lastMessages) != 3 || fakeTok.lastMessages[0].Content != "first" ||
		fakeTok.lastMessages[1].Role != "assistant" || fakeTok.lastMessages[2].Content != "second" ||
		fakeTok.lastOpts.EnableThinking == nil || !*fakeTok.lastOpts.EnableThinking {
		t.Fatalf("chat template messages=%+v opts=%+v", fakeTok.lastMessages, fakeTok.lastOpts)
	}

	// Validation and failure mapping.
	for name, bad := range map[string]string{
		"bad json":        `{`,
		"unknown field":   `{"messages":[{"role":"user","content":"hi"}],"extra":1}`,
		"no messages":     `{}`,
		"bad role":        `{"messages":[{"role":"root","content":"hi"}]}`,
		"empty content":   `{"messages":[{"role":"user","content":" "}]}`,
		"assistant last":  `{"messages":[{"role":"assistant","content":"hi"}]}`,
		"large max token": `{"messages":[{"role":"user","content":"hi"}],"maxTokens":9000}`,
	} {
		if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d %s", name, w.Code, w.Body)
		}
	}
	missing := `{"messages":[{"role":"user","content":"hi"}]}`
	if w := request(h, http.MethodPost, "/api/models/missing/shared-chat", missing); w.Code != http.StatusNotFound {
		t.Fatalf("missing model = %d %s", w.Code, w.Body)
	}
	entryNoTok := entry
	entryNoTok.ID = "no-tokenizer"
	entryNoTok.Manifest.Tokenizer = nil
	env.srv.entries["no-tokenizer"] = entryNoTok
	if w := request(h, http.MethodPost, "/api/models/no-tokenizer/shared-chat", missing); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "no shared tokenizer") {
		t.Fatalf("no tokenizer model = %d %s", w.Code, w.Body)
	}
	fakeTok.encodeErr = tokenizer.ErrAssetUnavailable
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", missing); w.Code != http.StatusBadGateway ||
		!strings.Contains(w.Body.String(), "tokenizer assets unavailable") {
		t.Fatalf("tokenizer unavailable = %d %s", w.Code, w.Body)
	}
	fakeTok.encodeErr = tokenizer.ErrUnsupported
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", missing); w.Code != http.StatusBadRequest {
		t.Fatalf("tokenizer unsupported = %d %s", w.Code, w.Body)
	}
	fakeTok.encodeErr = nil
	fakeTok.encodeTokens = make([]uint64, sharedproto.MaxTokensPerFrame+1)
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", missing); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "prompt too long") {
		t.Fatalf("long prompt = %d %s", w.Code, w.Body)
	}
	fakeTok.encodeTokens = []uint64{1}
	fakeReq.err = sharedrequester.ErrNoRoute
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", missing); w.Code != http.StatusBadRequest {
		t.Fatalf("no route shared text = %d %s", w.Code, w.Body)
	}
	fakeReq.err = nil
	fakeTok.decodeErr = tokenizer.ErrInvalidToken
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", missing); w.Code != http.StatusBadGateway {
		t.Fatalf("decode failed shared text = %d %s", w.Code, w.Body)
	}
	env.srv.sharedTokenizer = nil
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", missing); w.Code != http.StatusNotFound {
		t.Fatalf("disabled shared text API = %d", w.Code)
	}
}

func TestSharedChatTextWithRealTokenizerService(t *testing.T) {
	env := setup(t)
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	if _, err := env.st.UpdateGovernorEnvelopeNative(envp); err != nil {
		t.Fatal(err)
	}
	chatTemplate := `{% for m in messages %}{{ m.content }}{% endfor %}`
	tokDoc, _ := json.Marshal(map[string]any{
		"normalizer":    map[string]any{"type": "NFC"},
		"pre_tokenizer": map[string]any{"type": "ByteLevel", "use_regex": false},
		"decoder":       map[string]any{"type": "ByteLevel", "use_regex": false},
		"model": map[string]any{
			"type": "BPE", "vocab": map[string]uint64{"h": 105, "i": 106, "o": 112, "k": 108}, "merges": []any{},
		},
	})
	cfgDoc, _ := json.Marshal(map[string]any{"chat_template": chatTemplate})
	hash := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	tokName, cfgName := "tokenizer.json", "tokenizer_config.json"
	cacheDir := filepath.Join(t.TempDir(), "tokcache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		name string
		raw  []byte
	}{{tokName, tokDoc}, {cfgName, cfgDoc}} {
		if err := os.WriteFile(filepath.Join(cacheDir, hash(item.raw)), item.raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec := &manifest.TokenizerSpec{
		Format: manifest.TokenizerFormatHFBPE, TokenizerPath: tokName, TemplatePath: cfgName,
		TemplateHash: manifest.TemplateHashForChatTemplate(chatTemplate),
		Files: []manifest.File{
			{Path: tokName, Size: uint64(len(tokDoc)), SHA256: hash(tokDoc), Sources: []string{"https://huggingface.co/example/tokenizer.json"}},
			{Path: cfgName, Size: uint64(len(cfgDoc)), SHA256: hash(cfgDoc), Sources: []string{"https://huggingface.co/example/tokenizer_config.json"}},
		},
	}
	m := manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: "example/tok-model", Family: "Test", Arch: "test", ContextMax: 1024},
		Variant: manifest.VariantInfo{Format: "gguf", Name: "test", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files:   []manifest.File{{Path: "model.gguf", Size: 16, SHA256: strings.Repeat("a", 64), Sources: []string{"https://huggingface.co/example/model.gguf"}}},
		Tiles:   []manifest.Tile{{Role: "header", File: 0, Offset: 0, Length: 16, ID: "tile:" + strings.Repeat("1", 64)}},
		License: manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true}, ContentLabels: []string{"general"}, Tokenizer: spec,
	}
	entry, _ := env.srv.entries["qwen3-0.6b-q8"]
	entry.ID = "tok-model"
	entry.Manifest = m
	env.srv.entries[entry.ID] = entry
	svc, err := tokenizer.NewService(tokenizer.Config{CacheDir: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	fakeReq := &fakeSharedRequester{resp: &sharedrequester.Response{
		Manifest: "man:test", RequestID: "req-tok", LeaseID: "lease-tok", DonorID: "ed25519:donor",
		OutputTokens: []uint64{112, 108}, ReceiptID: "rcpt-tok", Receipt: &reciprocity.ApplyResult{ReceiptID: "rcpt-tok", Direction: "peer_served_us", Credited: 1},
	}}
	env.srv.sharedRequester = fakeReq
	env.srv.sharedTokenizer = svc
	h := env.srv.Handler()
	w := request(h, http.MethodPost, "/api/models/tok-model/shared-chat", `{"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("real tokenizer shared chat = %d %s", w.Code, w.Body)
	}
	var resp sharedChatTextResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Reply != "ok" || fmt.Sprint(fakeReq.req.PromptTokens) != "[105 106]" ||
		fakeReq.req.TemplateHash != spec.TemplateHash {
		t.Fatalf("real tokenizer response=%+v req=%+v", resp, fakeReq.req)
	}
}

func TestSharedPipelineChatAPIUsesDescriptorAndChatTemplate(t *testing.T) {
	env := setup(t)
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	if _, err := env.st.UpdateGovernorEnvelopeNative(envp); err != nil {
		t.Fatal(err)
	}
	entry, ok := env.srv.entries["qwen3-0.6b-q8"]
	if !ok {
		t.Fatal("missing built-in entry")
	}
	m := entry.Manifest
	m.Files = []manifest.File{
		{Path: "embed.onnx", Size: 8, SHA256: strings.Repeat("e", 64), Sources: []string{"https://huggingface.co/q/embed.onnx"}},
		{Path: "head.onnx", Size: 8, SHA256: strings.Repeat("f", 64), Sources: []string{"https://huggingface.co/q/head.onnx"}},
	}
	m.Tiles = []manifest.Tile{
		{Role: "embed", File: 0, Offset: 0, Length: 8, ID: "tile:" + strings.Repeat("3", 64)},
		{Role: "head", File: 1, Offset: 0, Length: 8, ID: "tile:" + strings.Repeat("4", 64)},
	}
	seq := []pipeline.ShapeDim{{Sequence: true}}
	m.Pipeline = &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
		Stages: []pipeline.Stage{
			{
				ID: "embed", GraphFile: "embed.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: seq}},
				Outputs: []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: seq}},
				Ops:     []string{"Gather"}, MaxBatch: 4, ContextMax: 2048,
			},
			{
				ID: "head", GraphFile: "head.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: seq}},
				Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: seq}},
				Ops:     []string{"MatMul"}, MaxBatch: 4, ContextMax: 2048,
			},
		},
		Edges: []pipeline.Edge{{From: "embed", To: "head"}},
	}
	entry.ID = "pipe-model"
	entry.Manifest = m
	env.srv.entries[entry.ID] = entry
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	reqApply := &reciprocity.ApplyResult{ReceiptID: "rcpt-pipe", Direction: "peer_served_us", Credited: 1}
	fakeReq := &fakeSharedRequester{pipelineResp: &sharedrequester.PipelineResponse{
		Manifest: digest, OutputTokens: []uint64{112, 108},
		Stages: []sharedrequester.PipelineStageResult{
			{Stage: "embed", SessionID: "session-pipe-0001", RequestID: "req-e", LeaseID: "lease-e", DonorID: "ed25519:e", ReceiptID: "rcpt-e", Receipt: reqApply},
			{Stage: "head", SessionID: "session-pipe-0002", RequestID: "req-h", LeaseID: "lease-h", DonorID: "ed25519:h", ReceiptID: "rcpt-pipe", Receipt: reqApply},
		},
	}}
	fakeTok := &fakeSharedTokenizer{encodeTokens: []uint64{7, 8}, decodeText: "pipeline reply"}
	env.srv.sharedRequester = fakeReq
	env.srv.sharedTokenizer = fakeTok
	h := env.srv.Handler()
	body := `{"messages":[{"role":"user","content":"hello"}],"maxTokens":32,"maxContext":1024,"deadlineMs":5000,"enableThinking":true,"decodeSteps":3,"sampling":{"temperatureMilli":0,"seed":7}}`
	w := request(h, http.MethodPost, "/api/models/pipe-model/shared-chat", body)
	if w.Code != http.StatusOK {
		t.Fatalf("pipeline shared chat = %d %s", w.Code, w.Body)
	}
	var resp sharedChatTextResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Reply != "pipeline reply" || resp.Manifest != digest || resp.SessionID != "session-pipe-0001" ||
		resp.RequestID != "req-h" || resp.LeaseID != "lease-h" || resp.DonorID != "ed25519:h" ||
		resp.ReceiptID != "rcpt-pipe" || len(resp.Stages) != 2 || resp.Stages[1].Stage != "head" {
		t.Fatalf("pipeline response = %+v", resp)
	}
	preq := fakeReq.pipelineReq
	if preq.Manifest != digest || preq.TemplateHash != m.Tokenizer.TemplateHash ||
		fmt.Sprint(preq.PromptTokens) != "[7 8]" || preq.Descriptor != m.Pipeline ||
		preq.MaxContext != 1024 || preq.DeadlineMs != 5000 || preq.DecodeSteps != 3 ||
		preq.Sampling.Seed != 7 || preq.Sampling.TemperatureMilli != 0 ||
		preq.StageMemory["embed"] != 8 || preq.StageMemory["head"] != 8 {
		t.Fatalf("pipeline requester request = %+v", preq)
	}
	if len(fakeTok.lastMessages) != 1 || fakeTok.lastMessages[0].Content != "hello" ||
		fakeTok.lastOpts.EnableThinking == nil || !*fakeTok.lastOpts.EnableThinking {
		t.Fatalf("pipeline tokenizer call messages=%+v opts=%+v", fakeTok.lastMessages, fakeTok.lastOpts)
	}
	for _, tc := range []struct {
		err  error
		code int
	}{
		{sharedrequester.ErrUnsupportedPipeline, http.StatusBadRequest},
		{sharedrequester.ErrUnsupportedOutput, http.StatusBadGateway},
		{sharedrequester.ErrNoRoute, http.StatusBadRequest},
	} {
		fakeReq.pipelineErr = tc.err
		if w := request(h, http.MethodPost, "/api/models/pipe-model/shared-chat", body); w.Code != tc.code {
			t.Fatalf("pipeline error %v status = %d, want %d body=%s", tc.err, w.Code, tc.code, w.Body)
		}
	}
	fakeReq.pipelineErr = nil
	fakeReq.pipelineResp = nil
	if w := request(h, http.MethodPost, "/api/models/pipe-model/shared-chat", body); w.Code != http.StatusBadGateway {
		t.Fatalf("nil pipeline response = %d %s", w.Code, w.Body)
	}
}

func TestSharedEmbeddingsAPIGateAndVectorPrivacy(t *testing.T) {
	env := setup(t)
	fake := &fakeSharedRequester{embedResp: &sharedrequester.EmbedResponse{
		Manifest: "man:test", RequestID: "req-e1", SessionID: "session-e1", LeaseID: "lease-e1",
		DonorID: "ed25519:donor", Dim: 2, Vector: []float32{0.5, -0.25},
		ReceiptID: "rcpt:e1", Receipt: &reciprocity.ApplyResult{ReceiptID: "rcpt:e1"},
	}}
	env.srv.sharedRequester = fake
	h := env.srv.Handler()
	body := `{"manifest":"man:test","templateHash":"sha256:` + strings.Repeat("ab", 32) + `","input":[1,2],"routes":[]}`
	if w := request(h, http.MethodPost, "/api/shared/embeddings", body); w.Code != http.StatusConflict {
		t.Fatalf("local shared embeddings API = %d %s", w.Code, w.Body)
	}
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	if _, err := env.st.UpdateGovernorEnvelopeNative(envp); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"manifest":1}`, `{"manifest":"x","extra":1}`, `{"manifest":"x"}{}`} {
		if w := request(h, http.MethodPost, "/api/shared/embeddings", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("bad shared embeddings body %q = %d %s", bad, w.Code, w.Body)
		}
	}
	w := request(h, http.MethodPost, "/api/shared/embeddings", body)
	if w.Code != http.StatusOK {
		t.Fatalf("shared embeddings API = %d %s", w.Code, w.Body)
	}
	var resp sharedEmbedResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Dim != 2 || len(resp.Vectors) != 1 || resp.Vectors[0][0] != 0.5 ||
		fake.embedReq.Manifest != "man:test" || len(fake.embedReq.Input) != 2 {
		t.Fatalf("shared embeddings response = %+v req=%+v", resp, fake.embedReq)
	}
	// Activity is metadata-only: never the vector (08).
	if env.srv.activity != nil {
		for _, ev := range env.srv.activity.List(50) {
			if strings.Contains(strings.ToLower(ev.Reason), "0.5") || strings.Contains(strings.ToLower(ev.Reason), "vector") {
				t.Fatalf("activity leaked vector: %+v", ev)
			}
		}
	}
	fake.embedErr = sharedrequester.ErrReceiptRejected
	if w := request(h, http.MethodPost, "/api/shared/embeddings", body); w.Code != http.StatusConflict {
		t.Fatalf("receipt rejected = %d %s", w.Code, w.Body)
	}
	fake.embedErr = sharedrequester.ErrNoRoute
	if w := request(h, http.MethodPost, "/api/shared/embeddings", body); w.Code != http.StatusBadRequest {
		t.Fatalf("no route = %d %s", w.Code, w.Body)
	}
}

func TestSharedEmbeddingsTextAPI(t *testing.T) {
	env := setup(t)
	fakeReq := &fakeSharedRequester{embedResp: &sharedrequester.EmbedResponse{
		Manifest: "man:test", RequestID: "req-e2", SessionID: "session-e2", LeaseID: "lease-e2",
		DonorID: "ed25519:donor", Dim: 2, Vector: []float32{1, 2},
		ReceiptID: "rcpt:e2", Receipt: &reciprocity.ApplyResult{ReceiptID: "rcpt:e2"},
	}}
	fakeTok := &fakeSharedTokenizer{encodeTokens: []uint64{11, 22}}
	env.srv.sharedRequester = fakeReq
	env.srv.sharedTokenizer = fakeTok
	entry, _ := env.srv.entries["qwen3-0.6b-q8"]
	entry.Manifest.Model.Class = manifest.ClassEmbedding
	entry.Manifest.Model.Pooling = manifest.PoolingMean
	entry.Manifest.Model.OutputDim = 2
	entry.Manifest.Model.MaxSeqLen = 512
	env.srv.entries["qwen3-0.6b-q8"] = entry
	h := env.srv.Handler()
	body := `{"input":["hello"],"routes":[]}`
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-embeddings", body); w.Code != http.StatusConflict {
		t.Fatalf("local shared embeddings text API = %d %s", w.Code, w.Body)
	}
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	if _, err := env.st.UpdateGovernorEnvelopeNative(envp); err != nil {
		t.Fatal(err)
	}
	w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-embeddings", body)
	if w.Code != http.StatusOK {
		t.Fatalf("shared embeddings text API = %d %s", w.Code, w.Body)
	}
	var resp sharedEmbedTextResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Dim != 2 || resp.Pooling != manifest.PoolingMean || len(resp.Vectors) != 1 ||
		fakeTok.encodeCalls != 1 || fakeReq.embedReq.OutputDim != 2 || len(fakeReq.embedReq.Input) != 2 ||
		fakeReq.embedReq.MaxContext != 512 {
		t.Fatalf("shared embeddings text response = %+v req=%+v tokCalls=%d", resp, fakeReq.embedReq, fakeTok.encodeCalls)
	}
	// Chat-class model is refused on the embedding route.
	chatEntry, _ := env.srv.entries["qwen3-0.6b-q8"]
	chatEntry.Manifest.Model.Class = manifest.ClassChat
	chatEntry.Manifest.Model.Pooling = ""
	env.srv.entries["chat-model"] = chatEntry
	if w := request(h, http.MethodPost, "/api/models/chat-model/shared-embeddings", body); w.Code != http.StatusBadRequest {
		t.Fatalf("chat model on embed route = %d %s", w.Code, w.Body)
	}
	// Overlong input vs signed max_seq_len fails closed.
	fakeTok.encodeTokens = make([]uint64, 600)
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-embeddings", body); w.Code != http.StatusBadRequest {
		t.Fatalf("overlong shared embed = %d %s", w.Code, w.Body)
	}
}
