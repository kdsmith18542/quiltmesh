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
	"strings"
	"sync"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tokenizer"
)

type fakeSharedRequester struct {
	req  sharedrequester.Request
	resp *sharedrequester.Response
	err  error
}

func (f *fakeSharedRequester) RequestShared(_ context.Context, req sharedrequester.Request) (*sharedrequester.Response, error) {
	f.req = req
	return f.resp, f.err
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
	// Catalog advertises Shared requester readiness when both requester and
	// tokenizer services and signed tokenizer assets are present.
	if w := request(h, http.MethodGet, "/api/catalog", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"sharedReady":true`) {
		t.Fatalf("catalog sharedReady = %d %s", w.Code, w.Body)
	}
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
	if fakeTok.lastText != "hello" || fakeTok.lastManifest != entry.Manifest.Model.ID || fakeTok.decodeCalls != 1 ||
		fmt.Sprint(fakeTok.lastTokens) != "[33 44]" {
		t.Fatalf("tokenizer calls text=%q manifest=%q tokens=%v", fakeTok.lastText, fakeTok.lastManifest, fakeTok.lastTokens)
	}
	if fakeReq.req.Manifest != wantDigest || fakeReq.req.TemplateHash != entry.Manifest.Tokenizer.TemplateHash ||
		fmt.Sprint(fakeReq.req.PromptTokens) != "[11 22]" || fakeReq.req.MaxTokens != 64 ||
		fakeReq.req.MaxContext != 2048 || fakeReq.req.DeadlineMs != 5000 ||
		fakeReq.req.Sampling.TemperatureMilli != 300 || fakeReq.req.Sampling.Seed != 7 {
		t.Fatalf("shared requester request = %+v wantDigest=%s", fakeReq.req, wantDigest)
	}

	// Multi-turn messages are flattened deterministically before tokenization.
	multi := `{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/shared-chat", multi); w.Code != http.StatusOK {
		t.Fatalf("multi-turn shared text = %d %s", w.Code, w.Body)
	}
	if fakeTok.lastText != "User: first\nAssistant: reply\nUser: second\nAssistant:" {
		t.Fatalf("flattened prompt = %q", fakeTok.lastText)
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
