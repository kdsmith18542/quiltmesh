package tokenizer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"runtime"
)

type syntheticSpec struct {
	tokenizerJSON   []byte
	tokenizerConfig []byte
	chatTemplate    string
	manifest        manifest.Manifest
}

func syntheticTokenizer(t *testing.T) syntheticSpec {
	t.Helper()
	chatTemplate := `{% for m in messages %}{{ m.content }}{% endfor %}`
	vocab := map[string]uint64{}
	for b := 0; b < 256; b++ {
		vocab[byteToChar[b]] = uint64(b)
	}
	vocab["hi"] = 256
	doc := map[string]any{
		"version":    "1.0",
		"normalizer": map[string]any{"type": "NFC"},
		"pre_tokenizer": map[string]any{
			"type": "Sequence",
			"pretokenizers": []any{
				map[string]any{
					"type":     "Split",
					"pattern":  map[string]any{"Regex": splitPatterns[0]},
					"behavior": "Isolated",
					"invert":   false,
				},
				map[string]any{
					"type": "ByteLevel", "add_prefix_space": false, "trim_offsets": false, "use_regex": false,
				},
			},
		},
		"post_processor": map[string]any{
			"type": "ByteLevel", "add_prefix_space": false, "trim_offsets": false, "use_regex": false,
		},
		"decoder": map[string]any{
			"type": "ByteLevel", "add_prefix_space": false, "trim_offsets": false, "use_regex": false,
		},
		"added_tokens": []any{
			map[string]any{"id": 300, "content": "<|im_start|>", "single_word": false, "lstrip": false, "rstrip": false, "normalized": false, "special": true},
			map[string]any{"id": 301, "content": "<|im_end|>", "single_word": false, "lstrip": false, "rstrip": false, "normalized": false, "special": true},
		},
		"model": map[string]any{
			"type":    "BPE",
			"vocab":   vocab,
			"merges":  [][]string{{"h", "i"}},
			"dropout": nil,
		},
	}
	tokRaw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	cfgDoc, err := json.Marshal(map[string]any{"chat_template": chatTemplate})
	if err != nil {
		t.Fatal(err)
	}
	hash := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	spec := &manifest.TokenizerSpec{
		Format:        manifest.TokenizerFormatHFBPE,
		TokenizerPath: "tokenizer.json",
		TemplatePath:  "tokenizer_config.json",
		TemplateHash:  manifest.TemplateHashForChatTemplate(chatTemplate),
		Files: []manifest.File{
			{Path: "tokenizer.json", Size: uint64(len(tokRaw)), SHA256: hash(tokRaw), Sources: []string{"https://huggingface.co/example/tokenizer.json"}},
			{Path: "tokenizer_config.json", Size: uint64(len(cfgDoc)), SHA256: hash(cfgDoc), Sources: []string{"https://huggingface.co/example/tokenizer_config.json"}},
		},
	}
	m := manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: "test/model", Family: "Qwen3", Arch: "qwen3", Params: 1, ContextMax: 1024},
		Variant: manifest.VariantInfo{Format: "gguf", Name: "test", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files: []manifest.File{{
			Path: "model.gguf", Size: 16, SHA256: strings.Repeat("a", 64),
			Sources: []string{"https://huggingface.co/example/model.gguf"},
		}},
		Tiles:         []manifest.Tile{{Role: "header", File: 0, Offset: 0, Length: 16, ID: "tile:" + strings.Repeat("1", 64)}},
		License:       manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true},
		ContentLabels: []string{"general"},
		Tokenizer:     spec,
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatalf("synthetic manifest invalid: %v", err)
	}
	return syntheticSpec{tokenizerJSON: tokRaw, tokenizerConfig: cfgDoc, chatTemplate: chatTemplate, manifest: m}
}

func TestParseEncodeDecodeAndTemplateHash(t *testing.T) {
	syn := syntheticTokenizer(t)
	files := map[string][]byte{
		"tokenizer.json":        syn.tokenizerJSON,
		"tokenizer_config.json": syn.tokenizerConfig,
	}
	tok, err := Parse(syn.manifest.Tokenizer, files)
	if err != nil {
		t.Fatalf("parse tokenizer: %v", err)
	}
	// Added special tokens are matched before normalization and skipped by
	// Decode; normal text uses the BPE merge and byte-level decoder.
	ids, err := tok.Encode("a<|im_start|>hi hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 5 || ids[2] != 256 || ids[4] != 256 {
		t.Fatalf("encoded ids = %v, want merged hi token 256", ids)
	}
	text, err := tok.Decode(ids)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if text != "ahi hi" {
		t.Fatalf("decoded = %q, want %q", text, "ahi hi")
	}
	// NFC normalization matches decomposed and composed input.
	composed, err := tok.Encode("\u00e9")
	if err != nil {
		t.Fatal(err)
	}
	decomposed, err := tok.Encode("e\u0301")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(composed) != fmt.Sprint(decomposed) {
		t.Fatalf("NFC tokenization differs composed=%v decomposed=%v", composed, decomposed)
	}
	if _, err := tok.Decode([]uint64{999999}); err != ErrInvalidToken {
		t.Fatalf("unknown token decode err = %v", err)
	}

	// Tampered template config hash fails closed.
	badCfg := []byte(`{"chat_template":"different"}`)
	badSpec := *syn.manifest.Tokenizer
	badSpec.Files = append([]manifest.File(nil), syn.manifest.Tokenizer.Files...)
	badSpec.Files[1].Size = uint64(len(badCfg))
	sum := sha256.Sum256(badCfg)
	badSpec.Files[1].SHA256 = hex.EncodeToString(sum[:])
	if _, err := Parse(&badSpec, map[string][]byte{"tokenizer.json": syn.tokenizerJSON, "tokenizer_config.json": badCfg}); err != ErrTemplateMismatch {
		t.Fatalf("template mismatch err = %v", err)
	}
	// Unsupported pre-tokenizer profile fails closed.
	var doc map[string]any
	if err := json.Unmarshal(syn.tokenizerJSON, &doc); err != nil {
		t.Fatal(err)
	}
	doc["pre_tokenizer"] = map[string]any{"type": "Metaspace", "replacement": "▁", "add_prefix_space": true}
	unsupportedRaw, _ := json.Marshal(doc)
	unsup := *syn.manifest.Tokenizer
	unsup.Files = append([]manifest.File(nil), syn.manifest.Tokenizer.Files...)
	unsup.Files[0].Size = uint64(len(unsupportedRaw))
	s := sha256.Sum256(unsupportedRaw)
	unsup.Files[0].SHA256 = hex.EncodeToString(s[:])
	if _, err := Parse(&unsup, map[string][]byte{"tokenizer.json": unsupportedRaw, "tokenizer_config.json": syn.tokenizerConfig}); err != ErrUnsupported {
		t.Fatalf("unsupported pretokenizer err = %v", err)
	}
}

func TestServiceFetchesVerifiesCachesAndRejectsBadHash(t *testing.T) {
	syn := syntheticTokenizer(t)
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/tokenizer.json":
			_, _ = w.Write(syn.tokenizerJSON)
		case "/tokenizer_config.json":
			_, _ = w.Write(syn.tokenizerConfig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	// Point sources at the loopback TLS server while keeping the manifest
	// hashes/sizes; allow the loopback host for this test.
	m := syn.manifest
	tokSpec := *m.Tokenizer
	tokSpec.Files = append([]manifest.File(nil), m.Tokenizer.Files...)
	tokSpec.Files[0].Sources = []string{srv.URL + "/tokenizer.json"}
	tokSpec.Files[1].Sources = []string{srv.URL + "/tokenizer_config.json"}
	m.Tokenizer = &tokSpec
	if err := manifest.Validate(&m); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(t.TempDir(), "tok-cache")
	svc, err := NewService(Config{
		CacheDir: cacheDir, HTTP: srv.Client(),
		AllowHost: func(host string) bool { return host == "127.0.0.1" },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ids, err := svc.Encode(ctx, m, "hi")
	if err != nil || len(ids) != 1 || ids[0] != 256 {
		t.Fatalf("service encode ids=%v err=%v", ids, err)
	}
	text, err := svc.Decode(ctx, m, ids)
	if err != nil || text != "hi" {
		t.Fatalf("service decode text=%q err=%v", text, err)
	}
	chatIDs, err := svc.EncodeChat(ctx, m, []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{AddGenerationPrompt: true})
	if err != nil || len(chatIDs) != 1 || chatIDs[0] != 256 {
		t.Fatalf("service EncodeChat ids=%v err=%v", chatIDs, err)
	}
	if requests.Load() != 2 {
		t.Fatalf("asset fetch requests = %d, want 2", requests.Load())
	}
	// Cached files are 0600 in a 0700 cache directory and reused.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(svc.CachePath(tokSpec.Files[0].SHA256))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("cached tokenizer mode=%v err=%v", info.Mode().Perm(), err)
		}
	}
	if _, err := svc.Encode(ctx, m, "hi"); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("cache was not reused: requests=%d", requests.Load())
	}
	// A fresh service using a cache dir with tampered file content rejects
	// the cached file and refetches verified bytes.
	cache2 := filepath.Join(t.TempDir(), "tok-cache2")
	svc2, _ := NewService(Config{CacheDir: cache2, HTTP: srv.Client(), AllowHost: func(host string) bool { return host == "127.0.0.1" }})
	if err := os.MkdirAll(cache2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svc2.CachePath(tokSpec.Files[0].SHA256), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc2.Encode(ctx, m, "hi"); err != nil {
		t.Fatalf("refetch after tampered cache: %v", err)
	}
	if requests.Load() != 4 {
		t.Fatalf("expected refetch of both assets after tampered cache, requests=%d", requests.Load())
	}
	// Disallowed source hosts fail closed without fetching.
	badHost := m
	badTok := *m.Tokenizer
	badTok.Files = append([]manifest.File(nil), m.Tokenizer.Files...)
	badTok.Files[0].Sources = []string{"https://evil.example/tokenizer.json"}
	badHost.Tokenizer = &badTok
	svc3, _ := NewService(Config{CacheDir: filepath.Join(t.TempDir(), "c3"), HTTP: srv.Client(), AllowHost: func(host string) bool { return false }})
	if _, err := svc3.Encode(ctx, badHost, "hi"); err != ErrAssetUnavailable {
		t.Fatalf("disallowed source err = %v", err)
	}
}

func TestParseEmbeddingNoChatTemplate(t *testing.T) {
	fix := syntheticTokenizer(t)
	cfgDoc, err := json.Marshal(map[string]any{"tokenizer_class": "BertTokenizer"})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cfgDoc)
	spec := fix.manifest.Tokenizer
	spec.TemplateHash = manifest.TemplateHashForChatTemplate("")
	spec.Files[1].Size = uint64(len(cfgDoc))
	spec.Files[1].SHA256 = hex.EncodeToString(sum[:])
	tok, err := Parse(spec, map[string][]byte{
		"tokenizer.json":        fix.tokenizerJSON,
		"tokenizer_config.json": cfgDoc,
	})
	if err != nil {
		t.Fatalf("embedding tokenizer without chat_template: %v", err)
	}
	ids, err := tok.Encode("hi")
	if err != nil || len(ids) == 0 {
		t.Fatalf("Encode without chat template = %v %v", ids, err)
	}
	if _, err := tok.ApplyChatTemplate([]ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{}); err == nil {
		t.Fatal("ApplyChatTemplate should fail closed without a chat template")
	}
	// A mismatched no-template pin fails closed.
	bad := spec
	bad.TemplateHash = manifest.TemplateHashForChatTemplate("x")
	if _, err := Parse(bad, map[string][]byte{
		"tokenizer.json":        fix.tokenizerJSON,
		"tokenizer_config.json": cfgDoc,
	}); err == nil {
		t.Fatal("accepted mismatched no-template pin")
	}
}
