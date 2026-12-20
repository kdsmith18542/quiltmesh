package manifest

import (
	"strings"
	"testing"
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
