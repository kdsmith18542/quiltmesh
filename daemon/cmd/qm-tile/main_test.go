package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

func tinyGGUF() []byte {
	var b bytes.Buffer
	u32 := func(v uint32) { _ = binary.Write(&b, binary.LittleEndian, v) }
	u64 := func(v uint64) { _ = binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { u64(uint64(len(s))); b.WriteString(s) }
	u32(0x46554747) // GGUF
	u32(3)
	u64(1) // tensors
	u64(1) // kv
	str("general.architecture")
	u32(8) // string
	str("llama")
	str("token_embd.weight")
	u32(1)
	u64(32)
	u32(0) // F32
	u64(0)
	for b.Len()%32 != 0 {
		b.WriteByte(0)
	}
	for i := 0; i < 32*4; i++ {
		b.WriteByte(byte(i))
	}
	return b.Bytes()
}

func TestRunWritesManifest(t *testing.T) {
	dir := t.TempDir()
	ggufPath := filepath.Join(dir, "tiny.gguf")
	if err := os.WriteFile(ggufPath, tinyGGUF(), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "manifests", "tiny.json")
	var stdout, stderr bytes.Buffer
	err := run([]string{
		"-out", out,
		"-model-id", "test/tiny",
		"-family", "Tiny",
		"-variant-name", "F32",
		"-params", "32",
		"-context-max", "128",
		"-license-spdx", "MIT",
		"-redistribute",
		"-source", "https://huggingface.co/test/tiny/resolve/abc/tiny.gguf",
		"-tracker", "https://tracker.example/v0/",
		ggufPath,
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run: %v stderr=%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "ACCEPT") || !strings.Contains(stdout.String(), "manifest_digest=man:") {
		t.Fatalf("stdout = %s", stdout.String())
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var m manifest.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatal(err)
	}
	if m.Model.ID != "test/tiny" || m.Model.Arch != "llama" || m.Model.Params != 32 || m.Model.ContextMax != 128 ||
		m.Variant.Name != "F32" || !m.License.Redistribute || m.License.SPDX != "MIT" ||
		len(m.Files) != 1 || len(m.Tiles) != 2 || m.Tiles[0].Role != "header" || m.Tiles[1].Role != "embed" || len(m.Trackers) != 1 ||
		len(m.Files[0].Sources) != 1 || m.Files[0].Path != "tiny.gguf" {
		t.Fatalf("manifest = %+v", m)
	}
	if _, err := manifest.Digest(&m); err != nil {
		t.Fatal(err)
	}
}

func moeGGUF() []byte {
	type tensor struct {
		name string
		dims []uint64
	}
	tensors := []tensor{
		{"blk.0.attn_q.weight", []uint64{32}},
		{"blk.0.ffn_gate_exps.weight", []uint64{32, 2}},
		{"blk.0.ffn_up_exps.weight", []uint64{32, 2}},
		{"blk.0.ffn_down_exps.weight", []uint64{32, 2}},
	}
	align := func(v uint64) uint64 { return (v + 31) &^ 31 }
	offs := make([]uint64, len(tensors))
	var off uint64
	for i, t := range tensors {
		offs[i] = off
		n := uint64(1)
		for _, d := range t.dims {
			n *= d
		}
		off = align(off + n*4)
	}
	var b bytes.Buffer
	u32 := func(v uint32) { _ = binary.Write(&b, binary.LittleEndian, v) }
	u64 := func(v uint64) { _ = binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { u64(uint64(len(s))); b.WriteString(s) }
	u32(0x46554747) // GGUF
	u32(3)
	u64(uint64(len(tensors)))
	u64(1) // kv
	str("general.architecture")
	u32(8) // string
	str("qwen3moe")
	for i, t := range tensors {
		str(t.name)
		u32(uint32(len(t.dims)))
		for _, d := range t.dims {
			u64(d)
		}
		u32(0) // F32
		u64(offs[i])
	}
	for b.Len()%32 != 0 {
		b.WriteByte(0)
	}
	start := uint64(b.Len())
	for _, t := range tensors {
		n := uint64(1)
		for _, d := range t.dims {
			n *= d
		}
		b.Write(make([]byte, n*4))
	}
	for uint64(b.Len())-start < off {
		b.WriteByte(0)
	}
	return b.Bytes()
}

func TestRunMoEExpertsGrouping(t *testing.T) {
	dir := t.TempDir()
	ggufPath := filepath.Join(dir, "moe.gguf")
	if err := os.WriteFile(ggufPath, moeGGUF(), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "manifest.json")
	var stdout, stderr bytes.Buffer
	err := run([]string{
		"-out", out,
		"-model-id", "test/moe",
		"-family", "Qwen3MoE",
		"-variant-name", "F32",
		"-license-spdx", "Apache-2.0",
		"-source", "https://huggingface.co/test/moe/resolve/abc/moe.gguf",
		"-experts-group-size", "2",
		ggufPath,
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run: %v stderr=%s", err, stderr.String())
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var m manifest.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatal(err)
	}
	if m.Experts == nil || m.Experts.GroupSize != 2 || m.Tiler != manifest.TilerVersion {
		t.Fatalf("manifest experts/tiler = %+v / %q", m.Experts, m.Tiler)
	}
	if len(m.Tiles) != 4 || m.Tiles[0].Role != "header" || m.Tiles[1].Role != "layer/0" ||
		m.Tiles[2].Role != "experts/0/0" || m.Tiles[3].Role != "experts/0/1" {
		t.Fatalf("tiles = %+v", m.Tiles)
	}
	if err := run([]string{
		"-model-id", "test/moe", "-family", "Qwen3MoE", "-variant-name", "F32",
		"-license-spdx", "Apache-2.0", "-source", "https://huggingface.co/test/moe/resolve/abc/moe.gguf",
		"-experts-group-size", "-1", ggufPath,
	}, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "group-size") {
		t.Fatalf("negative expert group error = %v", err)
	}
	tinyPath := filepath.Join(dir, "tiny.gguf")
	if err := os.WriteFile(tinyPath, tinyGGUF(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{
		"-model-id", "test/tiny", "-family", "Tiny", "-variant-name", "F32",
		"-license-spdx", "MIT", "-source", "https://huggingface.co/test/tiny/resolve/abc/tiny.gguf",
		"-experts-group-size", "2", tinyPath,
	}, &stdout, &stderr); err == nil {
		t.Fatal("accepted expert grouping for a file with no expert tensors")
	}
}

func TestRunRequiresMetadataAndSources(t *testing.T) {
	dir := t.TempDir()
	ggufPath := filepath.Join(dir, "tiny.gguf")
	if err := os.WriteFile(ggufPath, tinyGGUF(), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := run([]string{"-model-id", "test/tiny", "-family", "Tiny", "-variant-name", "F32", "-license-spdx", "MIT", ggufPath}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "source") {
		t.Fatalf("missing source error = %v", err)
	}
	if err := run([]string{"-version"}, &stdout, &stderr); err != nil || !strings.Contains(stdout.String(), "qm-tile") {
		t.Fatalf("version: err=%v out=%q", err, stdout.String())
	}
}

func TestQMTileBuildTokenizerSpec(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "tokenizer.json")
	cfgPath := filepath.Join(dir, "tokenizer_config.json")
	if err := os.WriteFile(tokPath, []byte(`{"model":{"type":"BPE"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"chat_template":"{{ messages }}"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	spec, err := buildTokenizerSpec(tokenizerAsset{tokPath, []string{"https://huggingface.co/example/tokenizer.json"}}, tokenizerAsset{cfgPath, []string{"https://huggingface.co/example/tokenizer_config.json"}}, tokenizerAsset{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Format != manifest.TokenizerFormatHFBPE || spec.TokenizerPath != "tokenizer.json" ||
		spec.TemplatePath != "tokenizer_config.json" || len(spec.Files) != 2 ||
		spec.TemplateHash != manifest.TemplateHashForChatTemplate("{{ messages }}") {
		t.Fatalf("tokenizer spec = %+v", spec)
	}
	if _, err := buildTokenizerSpec(tokenizerAsset{tokPath, nil}, tokenizerAsset{cfgPath, []string{"https://huggingface.co/x"}}, tokenizerAsset{}, false); err == nil {
		t.Fatal("accepted missing tokenizer source")
	}
	badCfg := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badCfg, []byte(`{"no_template":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildTokenizerSpec(tokenizerAsset{tokPath, []string{"https://huggingface.co/t"}}, tokenizerAsset{badCfg, []string{"https://huggingface.co/c"}}, tokenizerAsset{}, false); err == nil {
		t.Fatal("accepted tokenizer config without chat_template")
	}
	// Embedding class may pin the no-template hash.
	embedSpec, err := buildTokenizerSpec(tokenizerAsset{tokPath, []string{"https://huggingface.co/t"}}, tokenizerAsset{badCfg, []string{"https://huggingface.co/c"}}, tokenizerAsset{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if embedSpec.TemplateHash != manifest.TemplateHashForChatTemplate("") {
		t.Fatalf("embedding no-template pin = %q", embedSpec.TemplateHash)
	}
	// A template of its own needs the config only for the tokens it prints.
	tplPath := filepath.Join(dir, "chat_template.jinja")
	tok := tokenizerAsset{tokPath, []string{"https://huggingface.co/t"}}
	tpl := tokenizerAsset{tplPath, []string{"https://huggingface.co/j"}}
	for template, needsConfig := range map[string]bool{"{{ messages }}\n": false, "{{ bos_token }}": true} {
		if err := os.WriteFile(tplPath, []byte(template), 0o600); err != nil {
			t.Fatal(err)
		}
		spec, err := buildTokenizerSpec(tok, tokenizerAsset{}, tpl, false)
		if needsConfig {
			if err == nil {
				t.Fatal("accepted a template without the config it reads")
			}
			spec, err = buildTokenizerSpec(tok, tokenizerAsset{badCfg, []string{"https://huggingface.co/c"}}, tpl, false)
		}
		if err != nil || spec.TemplatePath != "chat_template.jinja" ||
			spec.TemplateHash != manifest.TemplateHashForChatTemplate(strings.TrimSpace(template)) {
			t.Fatalf("%q: %+v %v", template, spec, err)
		}
	}
}
