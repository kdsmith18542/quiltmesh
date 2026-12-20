package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func embedDonorFixture(t *testing.T) (entries []catalog.Entry, digest string, st *store.Store, dir string) {
	t.Helper()
	base, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := base[0]
	entry.Manifest.Model.Class = manifest.ClassEmbedding
	entry.Manifest.Model.Pooling = manifest.PoolingMean
	entry.Manifest.Model.OutputDim = 768
	entry.Manifest.Model.MaxSeqLen = 512
	entry.Manifest.Model.Normalize = true
	entries = []catalog.Entry{entry}
	digest, err = manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	st, err = store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: 10}); err != nil {
		t.Fatal(err)
	}
	return entries, digest, st, dir
}

func embedDonorBase(digest, modelID string) map[string]any {
	return map[string]any{
		"schema":               0,
		"relay_url":            "https://relay.example:443",
		"relay_ticket":         "relay-ticket-0123456789",
		"session_id":           "session-embed-donor1",
		"model_id":             modelID,
		"manifest":             digest,
		"template_hash":        "sha256:" + strings.Repeat("ab", 32),
		"mode":                 "embedding",
		"max_context_tokens":   1024,
		"max_batch_tokens":     64,
		"max_output_tokens":    1,
		"max_first_quantum_ms": 50,
		"first_quantum_ms":     2,
		"kv_layers":            2,
		"kv_heads":             2,
		"kv_head_dim":          32,
		"kv_dtype":             "f16",
	}
}

func TestLoadSharedEmbedDonorConfigBindsSignedClass(t *testing.T) {
	entries, digest, st, dir := embedDonorFixture(t)
	modelID := entries[0].ID
	cfgPath := filepath.Join(dir, "donor.json")
	writeSharedDonorTestConfig(t, cfgPath, embedDonorBase(digest, modelID))
	plan, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Mode != "embedding" || plan.Pooling != manifest.PoolingMean ||
		plan.OutputDim != 768 || plan.MaxSeqLen != 512 || !plan.Normalize {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.Stage != "" || plan.StageRunner != nil {
		t.Fatalf("embedding plan must not carry a stage: %+v", plan)
	}

	// Fail closed: chat-class model cannot serve embedding mode, and an
	// embedding-class model cannot serve the gen path.
	chat := entries
	chatEntry := chat[0]
	chatEntry.Manifest.Model.Class = manifest.ClassChat
	chatEntry.Manifest.Model.Pooling = ""
	chatEntry.Manifest.Model.OutputDim = 0
	chatEntry.Manifest.Model.MaxSeqLen = 0
	chatEntry.Manifest.Model.Normalize = false
	chatDigest, err := manifest.Digest(&chatEntry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	chatEntries := []catalog.Entry{chatEntry}
	writeSharedDonorTestConfig(t, cfgPath, embedDonorBase(chatDigest, modelID))
	if _, err := loadSharedDonorConfig(cfgPath, chatEntries, st, stageexec.Config{}, nil); err == nil {
		t.Fatal("accepted embedding mode for a class=chat model")
	}
	genOnly := embedDonorBase(digest, modelID)
	genOnly["mode"] = "gen"
	writeSharedDonorTestConfig(t, cfgPath, genOnly)
	if _, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{}, nil); err == nil {
		t.Fatal("accepted gen mode for a class=embedding model")
	}

	for name, mutate := range map[string]func(map[string]any){
		"unknown mode":    func(m map[string]any) { m["mode"] = "rerank" },
		"embedding+stage": func(m map[string]any) { m["stage"] = "embed" },
	} {
		bad := embedDonorBase(digest, modelID)
		mutate(bad)
		writeSharedDonorTestConfig(t, cfgPath, bad)
		if _, err := loadSharedDonorConfig(cfgPath, entries, st, stageexec.Config{}, nil); err == nil {
			t.Fatalf("accepted invalid embed donor config %q", name)
		}
	}

	// Embedding manifest missing pooling fails closed.
	noPool := entries[0]
	noPool.Manifest.Model.Pooling = ""
	noPoolDigest, err := manifest.Digest(&noPool.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeSharedDonorTestConfig(t, cfgPath, embedDonorBase(noPoolDigest, modelID))
	if _, err := loadSharedDonorConfig(cfgPath, []catalog.Entry{noPool}, st, stageexec.Config{}, nil); err == nil {
		t.Fatal("accepted embedding mode without signed pooling")
	}
}
