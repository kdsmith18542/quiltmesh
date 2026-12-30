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
	if len(entries) != 15 {
		t.Fatalf("got %d catalogue entries, want 15", len(entries))
	}
	ids := map[string]bool{}
	for _, e := range entries {
		ids[e.ID] = true
		if err := manifest.Validate(&e.Manifest); err != nil {
			t.Errorf("%s: invalid manifest: %v", e.ID, err)
		}
		if !strings.Contains(e.Trust, "preview") && !strings.Contains(e.Trust, "maintainer approved") {
			t.Errorf("%s: trust %q should honestly mark preview or maintainer-approved starter data", e.ID, e.Trust)
		}
		if len(e.Manifest.Files) != 1 || len(e.Manifest.Files[0].Sources) == 0 {
			t.Errorf("%s: unexpected file/source layout", e.ID)
		}
		if strings.Contains(e.Trust, "starter") {
			if len(e.Manifest.Files[0].Sources) != 2 || !strings.HasPrefix(e.Manifest.Files[0].Sources[1], "https://mirror.quiltmesh.com/m/") {
				t.Errorf("%s: starter sources = %v, want upstream plus project mirror", e.ID, e.Manifest.Files[0].Sources)
			}
		}
	}
	wantIDs := []string{
		"qwen3-0.6b-q8", "qwen3-8b-q4km", "nomic-embed-text-v1.5-q4km",
		"gemma-4-26b-a4b-q4_0", "glm-4.7-flash-q4km", "nemotron-3-nano-omni-q4km",
		"qwen4-35b-a3b-q4km", "gpt-oss-20b-mxfp4", "mistral-small-4-119b-q4km",
		"nemotron-3.5-super-vl-120b-q4_0", "gpt-oss-120b-mxfp4",
		"qwen3.5-9b-q4km", "muse-glimmer-1.5-30b-q4k", "kimi-linear-48b-a3b-q4km", "inkling-2-mini-iq4nl",
	}
	for _, id := range wantIDs {
		if !ids[id] {
			t.Fatalf("missing expected model %s: %v", id, ids)
		}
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
		if strings.Contains(e.Trust, "starter") {
			if tok == nil || tok.TokenizerPath != "tokenizer.json" || tok.TemplatePath != "chat_template.jinja" ||
				tok.TemplateHash == manifest.TemplateHashForChatTemplate("") {
				t.Fatalf("%s tokenizer spec = %+v", e.ID, tok)
			}
			for _, f := range tok.Files {
				// Converted files (Kimi Linear's tokenizer.json) have no
				// upstream copy and are served from the project mirror only.
				mirror := "https://mirror.quiltmesh.com/m/" + f.SHA256
				if len(f.Sources) < 1 || len(f.Sources) > 2 || f.Sources[len(f.Sources)-1] != mirror {
					t.Fatalf("%s tokenizer file sources = %+v, want project mirror last", e.ID, f.Sources)
				}
				if len(f.Sources) == 2 && (!strings.HasPrefix(f.Sources[0], "https://huggingface.co/") ||
					!strings.Contains(f.Sources[0], "/resolve/")) {
					t.Fatalf("%s tokenizer file upstream = %q", e.ID, f.Sources[0])
				}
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

func TestRetiredModels(t *testing.T) {
	entries, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if e.Retired {
			got = append(got, e.ID)
		}
	}
	if want := "gpt-oss-120b-mxfp4 mistral-small-4-119b-q4km"; strings.Join(got, " ") != want {
		t.Fatalf("retired = %v, want %s", got, want)
	}
}

func TestOfferedChatModelsHaveSampling(t *testing.T) {
	entries, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		s := e.Sampling
		if s == nil {
			if !e.Retired && e.Manifest.Model.Class != manifest.ClassEmbedding {
				t.Errorf("%s has no sampling", e.ID)
			}
			continue
		}
		if s.Temperature <= 0 || s.Temperature > 2 || s.TopP <= 0 || s.TopP > 1 || s.TopK < 0 ||
			s.MinP < 0 || s.MinP >= 1 || s.PresencePenalty < 0 || s.PresencePenalty > 2 {
			t.Errorf("%s: sampling = %+v", e.ID, *s)
		}
	}
}
