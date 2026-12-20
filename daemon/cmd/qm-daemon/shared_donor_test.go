package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func writeSharedDonorTestConfig(t *testing.T, path string, body map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadSharedDonorConfigValidatesAndDefaults(t *testing.T) {
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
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
	base := map[string]any{
		"schema":                  0,
		"relay_url":               "https://relay.example:443",
		"relay_ticket":            "relay-ticket-0123456789",
		"session_id":              "session-donor-0001",
		"model_id":                entry.ID,
		"manifest":                digest,
		"template_hash":           "sha256:" + strings.Repeat("ab", 32),
		"resource":                "gpu",
		"max_context_tokens":      1024,
		"max_batch_tokens":        64,
		"max_output_tokens":       256,
		"max_first_quantum_ms":    50,
		"first_quantum_ms":        2,
		"wait_deadline_ms":        0,
		"kv_layers":               2,
		"kv_heads":                2,
		"kv_head_dim":             32,
		"kv_dtype":                "f16",
		"max_batch_output_tokens": 16,
	}
	cfgPath := filepath.Join(dir, "donor.json")
	writeSharedDonorTestConfig(t, cfgPath, base)
	plan, err := loadSharedDonorConfig(cfgPath, entries, st)
	if err != nil {
		t.Fatal(err)
	}
	wantWeights := uint64(0)
	for _, f := range entry.Manifest.Files {
		wantWeights += f.Size
	}
	if plan.Manifest != digest || plan.ModelID != entry.ID || plan.ModelPath != modelPath ||
		plan.Resource != "gpu" || plan.WeightsBytes != wantWeights ||
		plan.ActivationPeakBytes != 64<<20 || plan.RuntimeOverheadBytes != 64<<20 ||
		plan.MaxBatchOutputTokens != 16 || plan.MaxContextTokens != 1024 ||
		plan.MaxFirstQuantum != 50e6 || plan.FirstQuantum != 2e6 {
		t.Fatalf("plan = %+v wantWeights=%d", plan, wantWeights)
	}
	spec := plan.specFor("lease-donor-0001", 32)
	if spec.LeaseID != "lease-donor-0001" || spec.Request.Resource != "gpu" ||
		spec.Request.MaxOutputTokens != 32 || spec.Limits.MaxOutputTokens != 256 || spec.Request.LeaseID != "lease-donor-0001" {
		t.Fatalf("spec = %+v", spec)
	}
	// Strict JSON rejects unknown fields/trailing data and missing model.
	badPath := filepath.Join(dir, "bad.json")
	bad := map[string]any{}
	for k, v := range base {
		bad[k] = v
	}
	bad["prompt"] = "QM-SHARED-DONOR-CANARY"
	writeSharedDonorTestConfig(t, badPath, bad)
	if _, err := loadSharedDonorConfig(badPath, entries, st); err == nil {
		t.Fatal("accepted unknown shared donor config field")
	}
	raw, _ := json.Marshal(base)
	if err := os.WriteFile(badPath, append(raw, []byte(` {}`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSharedDonorConfig(badPath, entries, st); err == nil {
		t.Fatal("accepted trailing shared donor config JSON")
	}
	// Plain HTTP relay and mismatched manifest fail closed.
	for name, mutate := range map[string]func(map[string]any){
		"http relay":        func(m map[string]any) { m["relay_url"] = "http://relay.example:443" },
		"missing model":     func(m map[string]any) { m["model_id"] = "missing-model" },
		"mismatched digest": func(m map[string]any) { m["manifest"] = "man:" + strings.Repeat("cd", 32) },
		"bad template":      func(m map[string]any) { m["template_hash"] = "sha256:short" },
		"bad kv":            func(m map[string]any) { m["kv_dtype"] = "f128" },
		"bad batch":         func(m map[string]any) { m["max_batch_tokens"] = 2048 },
		"bad output batch":  func(m map[string]any) { m["max_batch_output_tokens"] = 999 },
		"bad resource":      func(m map[string]any) { m["resource"] = "tpu" },
		"bad schema":        func(m map[string]any) { m["schema"] = 1 },
	} {
		bad = map[string]any{}
		for k, v := range base {
			bad[k] = v
		}
		mutate(bad)
		writeSharedDonorTestConfig(t, cfgPath, bad)
		if _, err := loadSharedDonorConfig(cfgPath, entries, st); err == nil {
			t.Fatalf("accepted invalid shared donor config %q", name)
		}
	}
	// Missing/not-downloaded model file fails startup validation.
	if err := os.Remove(modelPath); err != nil {
		t.Fatal(err)
	}
	writeSharedDonorTestConfig(t, cfgPath, base)
	if _, err := loadSharedDonorConfig(cfgPath, entries, st); err == nil {
		t.Fatal("accepted missing shared donor model file")
	}
}
