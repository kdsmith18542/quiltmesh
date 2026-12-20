package catalog

import (
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

func TestLoadBuiltInCatalogue(t *testing.T) {
	entries, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("got %d catalogue entries, want 3", len(entries))
	}
	ids := map[string]bool{}
	for _, e := range entries {
		ids[e.ID] = true
		if err := manifest.Validate(&e.Manifest); err != nil {
			t.Errorf("%s: invalid manifest: %v", e.ID, err)
		}
		if !strings.Contains(e.Trust, "preview") {
			t.Errorf("%s: trust %q should honestly mark the preview catalogue", e.ID, e.Trust)
		}
		if len(e.Manifest.Files) != 1 || len(e.Manifest.Files[0].Sources) != 1 {
			t.Errorf("%s: unexpected file/source layout", e.ID)
		}
	}
	if !ids["qwen3-0.6b-q8"] || !ids["qwen3-8b-q4km"] || !ids["nomic-embed-text-v1.5-q4km"] {
		t.Fatalf("missing expected models: %v", ids)
	}
	embed, ok := Get("nomic-embed-text-v1.5-q4km")
	if !ok {
		t.Fatal("nomic-embed-text-v1.5-q4km not found")
	}
	m := embed.Manifest.Model
	if m.Class != manifest.ClassEmbedding || m.Pooling != manifest.PoolingMean ||
		m.OutputDim != 768 || m.MaxSeqLen != 512 || !m.Normalize {
		t.Fatalf("nomic-embed class fields = %+v", m)
	}
}

func TestGet(t *testing.T) {
	e, ok := Get("qwen3-0.6b-q8")
	if !ok {
		t.Fatal("qwen3-0.6b-q8 not found")
	}
	if e.Manifest.Files[0].Size != 639446688 || e.Manifest.Files[0].SHA256[:8] != "9465e63a" {
		t.Fatalf("unexpected file manifest: %+v", e.Manifest.Files[0])
	}
	if _, ok := Get("missing"); ok {
		t.Fatal("unexpected model found")
	}
}

func TestBuiltInCatalogueHasSignedTokenizerAssets(t *testing.T) {
	entries, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		tok := e.Manifest.Tokenizer
		if e.Manifest.Model.Class == manifest.ClassEmbedding {
			// Embedding models pin the no-chat-template hash and still carry
			// signed tokenizer.json assets for Shared Encode.
			if tok == nil || tok.Format != manifest.TokenizerFormatHFBPE || len(tok.Files) != 2 ||
				tok.TemplateHash != manifest.TemplateHashForChatTemplate("") {
				t.Fatalf("%s embedding tokenizer spec = %+v", e.ID, tok)
			}
			continue
		}
		if tok == nil || tok.Format != manifest.TokenizerFormatHFBPE || len(tok.Files) != 2 ||
			tok.TemplateHash != "sha256:a55ee1b1660128b7098723e0abcd92caa0788061051c62d51cbe87d9cf1974d8" {
			t.Fatalf("%s tokenizer spec = %+v", e.ID, tok)
		}
		for _, f := range tok.Files {
			if len(f.Sources) != 1 || !strings.HasPrefix(f.Sources[0], "https://huggingface.co/Qwen/") {
				t.Fatalf("%s tokenizer file sources = %+v", e.ID, f.Sources)
			}
		}
	}
}
