package manifest

import (
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
)

func validManifest() *Manifest {
	return &Manifest{
		Schema:  0,
		Tiler:   "qm-tile/0.2.0",
		Model:   ModelInfo{ID: "Qwen/Qwen3-0.6B-GGUF", Family: "Qwen3", Arch: "qwen3", Params: 600000000, ContextMax: 32768},
		Variant: VariantInfo{Format: "gguf", Name: "Q8_0", Quality: Quality{Suite: "qm-eval-0"}},
		Files: []File{{
			Path:    "Qwen3-0.6B-Q8_0.gguf",
			Size:    16,
			SHA256:  strings.Repeat("a", 64),
			Sources: []string{"https://huggingface.co/Qwen/Qwen3-0.6B-GGUF/resolve/abc/Qwen3-0.6B-Q8_0.gguf"},
		}},
		Tiles: []Tile{
			{Role: "header", File: 0, Offset: 0, Length: 8, ID: "tile:" + strings.Repeat("1", 64)},
			{Role: "embed", File: 0, Offset: 8, Length: 8, ID: "tile:" + strings.Repeat("2", 64)},
		},
		License:       LicenseInfo{SPDX: "Apache-2.0", Redistribute: true},
		ContentLabels: []string{"general"},
	}
}

func TestValidateAcceptsValidManifest(t *testing.T) {
	if err := Validate(validManifest()); err != nil {
		t.Fatal(err)
	}
	current := validManifest()
	current.Tiler = TilerVersion
	if err := Validate(current); err != nil {
		t.Fatalf("current tiler version rejected: %v", err)
	}
	withExperts := validManifest()
	withExperts.Experts = &ExpertSpec{GroupSize: 4}
	if err := Validate(withExperts); err != nil {
		t.Fatalf("valid experts spec rejected: %v", err)
	}
}

func TestValidateRejectsBadStructures(t *testing.T) {
	cases := map[string]func(*Manifest){
		"bad schema":            func(m *Manifest) { m.Schema = 1 },
		"bad tiler":             func(m *Manifest) { m.Tiler = "qm-tile/9.9.9" },
		"zero expert group":     func(m *Manifest) { m.Experts = &ExpertSpec{GroupSize: 0} },
		"negative expert group": func(m *Manifest) { m.Experts = &ExpertSpec{GroupSize: -1} },
		"no files":              func(m *Manifest) { m.Files = nil },
		"no tiles":              func(m *Manifest) { m.Tiles = nil },
		"no license":            func(m *Manifest) { m.License.SPDX = "" },
		"path traversal":        func(m *Manifest) { m.Files[0].Path = "../evil.gguf" },
		"windows separator":     func(m *Manifest) { m.Files[0].Path = `sub\evil.gguf` },
		"reserved name":         func(m *Manifest) { m.Files[0].Path = "CON" },
		"http source":           func(m *Manifest) { m.Files[0].Sources = []string{"http://huggingface.co/x"} },
		"no source":             func(m *Manifest) { m.Files[0].Sources = nil },
		"bad sha":               func(m *Manifest) { m.Files[0].SHA256 = "abc" },
		"bad file index":        func(m *Manifest) { m.Tiles[0].File = 2 },
		"bad tile id":           func(m *Manifest) { m.Tiles[0].ID = "tile:xyz" },
		"duplicate id":          func(m *Manifest) { m.Tiles[1].ID = m.Tiles[0].ID },
		"gap":                   func(m *Manifest) { m.Tiles[1].Offset = 9; m.Tiles[1].Length = 7 },
		"overlap":               func(m *Manifest) { m.Tiles[1].Offset = 4; m.Tiles[1].Length = 12 },
		"short coverage":        func(m *Manifest) { m.Files[0].Size = 32 },
		"past eof":              func(m *Manifest) { m.Tiles[1].Length = 16 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := validManifest()
			mutate(m)
			if err := Validate(m); err == nil {
				t.Fatal("accepted invalid manifest")
			}
		})
	}
}

func TestCanonicalJSONAndDigestStable(t *testing.T) {
	a, err := CanonicalJSON(validManifest())
	if err != nil {
		t.Fatal(err)
	}
	b, err := CanonicalJSON(validManifest())
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatal("canonical JSON changed between identical manifests")
	}
	if strings.ContainsAny(string(a), "\n\t") {
		t.Fatalf("canonical JSON contains whitespace: %s", a)
	}
	d1, err := Digest(validManifest())
	if err != nil {
		t.Fatal(err)
	}
	d2, err := Digest(validManifest())
	if err != nil || d1 != d2 || !strings.HasPrefix(d1, "man:") || len(d1) != 68 {
		t.Fatalf("digest unstable or malformed: %q %q %v", d1, d2, err)
	}
}

func validTokenizerSpec() *TokenizerSpec {
	return &TokenizerSpec{
		Format:        TokenizerFormatHFBPE,
		TokenizerPath: "tokenizer.json",
		TemplatePath:  "tokenizer_config.json",
		TemplateHash:  "sha256:" + strings.Repeat("b", 64),
		Files: []File{
			{Path: "tokenizer.json", Size: 128, SHA256: strings.Repeat("c", 64), Sources: []string{"https://huggingface.co/qwen/tokenizer.json"}},
			{Path: "tokenizer_config.json", Size: 64, SHA256: strings.Repeat("d", 64), Sources: []string{"https://huggingface.co/qwen/tokenizer_config.json"}},
		},
	}
}

func TestValidateAcceptsValidTokenizerSchema(t *testing.T) {
	m := validManifest()
	m.Tokenizer = validTokenizerSpec()
	if err := Validate(m); err != nil {
		t.Fatalf("valid tokenizer manifest rejected: %v", err)
	}
	d1, err := Digest(m)
	if err != nil {
		t.Fatal(err)
	}
	m2 := validManifest()
	m2.Tokenizer = validTokenizerSpec()
	m2.Tokenizer.TemplateHash = "sha256:" + strings.Repeat("e", 64)
	d2, err := Digest(m2)
	if err != nil || d1 == d2 {
		t.Fatalf("tokenizer template hash not covered by signed manifest digest: %q %q %v", d1, d2, err)
	}
}

func TestValidateRejectsBadTokenizerSchemas(t *testing.T) {
	cases := map[string]func(*TokenizerSpec){
		"bad format": func(t *TokenizerSpec) { t.Format = "other/0" },
		"no files":   func(t *TokenizerSpec) { t.Files = nil },
		"too many files": func(t *TokenizerSpec) {
			for len(t.Files) <= MaxTokenizerFiles {
				t.Files = append(t.Files, t.Files[0])
			}
		},
		"bad template hash":      func(t *TokenizerSpec) { t.TemplateHash = "sha256:short" },
		"missing tokenizer path": func(t *TokenizerSpec) { t.TokenizerPath = "missing.json" },
		"same paths":             func(t *TokenizerSpec) { t.TemplatePath = t.TokenizerPath },
		"bad file sha":           func(t *TokenizerSpec) { t.Files[0].SHA256 = "abc" },
		"bad file source":        func(t *TokenizerSpec) { t.Files[0].Sources = []string{"http://huggingface.co/t"} },
		"zero file size":         func(t *TokenizerSpec) { t.Files[0].Size = 0 },
		"duplicate path":         func(t *TokenizerSpec) { t.Files[1].Path = t.Files[0].Path },
		"oversized total":        func(t *TokenizerSpec) { t.Files[0].Size = MaxTokenizerAssetBytes + 1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := validManifest()
			m.Tokenizer = validTokenizerSpec()
			mutate(m.Tokenizer)
			if err := Validate(m); err == nil {
				t.Fatal("accepted invalid tokenizer schema")
			}
		})
	}
}

func validPipelineManifest() *Manifest {
	m := validManifest()
	m.Variant.Format = pipeline.VariantFormat
	m.Variant.Name = "onnx"
	m.Files = []File{
		{Path: "embed.onnx", Size: 8, SHA256: strings.Repeat("e", 64), Sources: []string{"https://huggingface.co/qwen/embed.onnx"}},
		{Path: "head.onnx", Size: 8, SHA256: strings.Repeat("f", 64), Sources: []string{"https://huggingface.co/qwen/head.onnx"}},
	}
	m.Tiles = []Tile{
		{Role: "embed", File: 0, Offset: 0, Length: 8, ID: "tile:" + strings.Repeat("3", 64)},
		{Role: "head", File: 1, Offset: 0, Length: 8, ID: "tile:" + strings.Repeat("4", 64)},
	}
	m.Tokenizer = validTokenizerSpec()
	seq := []pipeline.ShapeDim{{Sequence: true}}
	m.Pipeline = &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat, AllowedCompression: []string{"none"},
		Stages: []pipeline.Stage{
			{
				ID: "embed", Order: 0, GraphFile: "embed.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: seq}},
				Outputs: []pipeline.TensorSpec{{Name: "hidden", DType: "f16", Shape: seq}},
				Ops:     []string{"Gather"}, MaxBatch: 4, ContextMax: 2048,
			},
			{
				ID: "head", Order: 1, GraphFile: "head.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "hidden", DType: "f16", Shape: seq}},
				Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: seq}},
				Ops:     []string{"MatMul"}, MaxBatch: 4, ContextMax: 2048,
			},
		},
		Edges: []pipeline.Edge{{From: "embed", To: "head"}},
	}
	return m
}

func TestValidateAcceptsPipelineDescriptorInManifest(t *testing.T) {
	m := validPipelineManifest()
	if err := Validate(m); err != nil {
		t.Fatalf("valid pipeline manifest rejected: %v", err)
	}
	d1, err := Digest(m)
	if err != nil {
		t.Fatal(err)
	}
	m2 := validPipelineManifest()
	m2.Pipeline.Stages[1].Ops = []string{"MatMul", "Softmax"}
	d2, err := Digest(m2)
	if err != nil || d1 == d2 {
		t.Fatalf("pipeline descriptor not covered by manifest digest: %q %q err=%v", d1, d2, err)
	}
	// Pipeline manifests require tokenizer assets and onnx variant format.
	noTok := validPipelineManifest()
	noTok.Tokenizer = nil
	if err := Validate(noTok); err == nil {
		t.Fatal("accepted pipeline manifest without tokenizer")
	}
	badFormat := validPipelineManifest()
	badFormat.Variant.Format = "gguf"
	if err := Validate(badFormat); err == nil {
		t.Fatal("accepted pipeline manifest with non-onnx format")
	}
	// Descriptor files/ops are validated against the signed manifest files.
	badFile := validPipelineManifest()
	badFile.Pipeline.Stages[0].GraphFile = "missing.onnx"
	if err := Validate(badFile); err == nil {
		t.Fatal("accepted pipeline descriptor with missing graph file")
	}
	badOp := validPipelineManifest()
	badOp.Pipeline.Stages[0].Ops = []string{"If"}
	if err := Validate(badOp); err == nil {
		t.Fatal("accepted pipeline descriptor with forbidden op")
	}
	// Contrib ops are rejected unless the signed descriptor carries their
	// explicit allowlist; changing the allowlist changes the manifest digest.
	contrib := validPipelineManifest()
	contrib.Pipeline.Stages[1].Ops = []string{"MatMul", "com.microsoft:Attention"}
	if err := Validate(contrib); err == nil {
		t.Fatal("accepted pipeline manifest with unallowlisted contrib op")
	}
	contrib.Pipeline.AllowedContribOps = []string{"com.microsoft:Attention"}
	if err := Validate(contrib); err != nil {
		t.Fatalf("rejected pipeline manifest with signed contrib allowlist: %v", err)
	}
	dContrib, err := Digest(contrib)
	if err != nil || dContrib == d1 {
		t.Fatalf("contrib allowlist not covered by manifest digest: %q err=%v", dContrib, err)
	}
}

func TestValidateModelClassEmbedding(t *testing.T) {
	ok := validManifest()
	ok.Model.Class = "embedding"
	ok.Model.Pooling = "mean"
	ok.Model.MaxSeqLen = 512
	ok.Model.OutputDim = 768
	if err := Validate(ok); err != nil {
		t.Fatalf("valid embedding manifest rejected: %v", err)
	}
	for _, pool := range []string{"cls", "last", "max"} {
		m := validManifest()
		m.Model.Class = "embedding"
		m.Model.Pooling = pool
		m.Model.MaxSeqLen = 1
		m.Model.OutputDim = 8
		if err := Validate(m); err != nil {
			t.Fatalf("pooling %q rejected: %v", pool, err)
		}
	}
	cases := map[string]func(*Manifest){
		"embedding without pooling": func(m *Manifest) {
			m.Model.Class = "embedding"
			m.Model.MaxSeqLen = 512
			m.Model.OutputDim = 768
		},
		"embedding bad pooling": func(m *Manifest) {
			m.Model.Class = "embedding"
			m.Model.Pooling = "avg"
			m.Model.MaxSeqLen = 512
			m.Model.OutputDim = 768
		},
		"embedding without max_seq_len": func(m *Manifest) {
			m.Model.Class = "embedding"
			m.Model.Pooling = "mean"
			m.Model.OutputDim = 768
		},
		"embedding without output_dim": func(m *Manifest) {
			m.Model.Class = "embedding"
			m.Model.Pooling = "mean"
			m.Model.MaxSeqLen = 512
		},
		"chat with pooling": func(m *Manifest) {
			m.Model.Class = "chat"
			m.Model.Pooling = "mean"
		},
		"unknown class": func(m *Manifest) {
			m.Model.Class = "reranker"
		},
	}
	for name, mut := range cases {
		m := validManifest()
		mut(m)
		if err := Validate(m); err == nil {
			t.Fatalf("accepted invalid model class case %q", name)
		}
	}
}
