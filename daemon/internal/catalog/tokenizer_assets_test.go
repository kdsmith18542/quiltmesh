package catalog

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tokenizer"
)

// TestCatalogueTokenizerAssetsParseAndRender runs every catalogue model's
// pinned tokenizer assets through the production tokenizer path: the assets
// must parse (a pre-tokenizer the reader knows) and the signed chat template
// must render. A model whose template or tokenizer the requester cannot apply
// fails here, in CI, instead of in a user's shared chat.
//
// The assets are fetched from the pinned sources and verified against the
// manifest hashes, so the test needs the network (or a warm asset cache). It
// runs when QM_TEST_TOKENIZER_ASSETS is set; the tokenizer-assets workflow
// sets it weekly and whenever the catalogue or tokenizer changes.
func TestCatalogueTokenizerAssetsParseAndRender(t *testing.T) {
	if os.Getenv("QM_TEST_TOKENIZER_ASSETS") == "" {
		t.Skip("QM_TEST_TOKENIZER_ASSETS not set")
	}
	entries, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	svc, err := tokenizer.NewService(tokenizer.Config{
		CacheDir:   t.TempDir(),
		MirrorBase: "https://mirror.quiltmesh.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	probe := []tokenizer.ChatMessage{
		{Role: "system", Content: "You are a test assistant."},
		{Role: "user", Content: "Hello, world."},
	}
	checked := 0
	for _, e := range entries {
		spec := e.Manifest.Tokenizer
		if spec == nil {
			continue
		}
		t.Run(e.ID, func(t *testing.T) {
			checked++
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			ids, err := svc.Encode(ctx, e.Manifest, "Hello, world.")
			if err != nil {
				t.Fatalf("tokenize: %v", err)
			}
			if len(ids) == 0 {
				t.Fatal("no tokens for a plain sentence")
			}
			if spec.TemplateHash == manifest.TemplateHashForChatTemplate("") {
				// Embedding models have no chat template: rendering must
				// fail closed rather than invent one.
				if _, err := svc.EncodeChat(ctx, e.Manifest, probe,
					tokenizer.ChatOptions{AddGenerationPrompt: true}); !errors.Is(err, tokenizer.ErrTemplateUnsupported) {
					t.Fatalf("a model with no signed template must fail closed, got %v", err)
				}
				return
			}
			ids, err = svc.EncodeChat(ctx, e.Manifest, probe, tokenizer.ChatOptions{AddGenerationPrompt: true})
			if err != nil {
				t.Fatalf("shared chat prompt: %v", err)
			}
			if len(ids) == 0 {
				t.Fatal("no tokens for a rendered chat")
			}
		})
	}
	if checked == 0 {
		t.Fatal("no catalogue entry carries tokenizer assets")
	}
}
