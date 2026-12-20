package plan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

func testTiles() []manifest.Tile {
	return []manifest.Tile{
		{Role: "header", ID: "tile:" + strings.Repeat("01", 32)},
		{Role: "embed", ID: "tile:" + strings.Repeat("02", 32)},
		{Role: "layer/0", ID: "tile:" + strings.Repeat("03", 32)},
		{Role: "experts/0/0", ID: "tile:" + strings.Repeat("04", 32)},
	}
}

func TestPrioritiesTiersAndPlanInputs(t *testing.T) {
	tiles := testTiles()
	empty := Priorities(tiles, Spec{})
	if empty[0] != PriorityHeader || empty[1] != PriorityRest || empty[3] != PriorityRest {
		t.Fatalf("empty plan priorities = %v", empty)
	}
	needed := Priorities(tiles, Spec{
		NeededTiles: []string{tiles[1].ID},
		NeededRoles: []string{"layer/0"},
	})
	if needed[0] != PriorityHeader || needed[1] != PriorityNeeded || needed[2] != PriorityNeeded || needed[3] != PriorityRest {
		t.Fatalf("needed plan priorities = %v", needed)
	}
	draft := Priorities(tiles, Spec{Draft: true, NeededTiles: []string{tiles[1].ID}})
	if draft[0] != PriorityHeader || draft[1] != PriorityDraft || draft[3] != PriorityDraft {
		t.Fatalf("draft plan priorities = %v", draft)
	}
	wire := Uint8(needed)
	if len(wire) != len(tiles) || wire[0] != 0 || wire[1] != 2 || wire[3] != 3 {
		t.Fatalf("wire priorities = %v", wire)
	}
}

func TestLoadFileAndSpecFor(t *testing.T) {
	man := "man:" + strings.Repeat("ab", 32)
	dir := t.TempDir()
	path := filepath.Join(dir, "plan.json")
	raw := `{"default":{"needed_roles":["embed"]},"manifests":{"` + man + `":{"draft":true,"needed_tiles":["tile:` + strings.Repeat("03", 32) + `"]}}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if spec := f.SpecFor(man); !spec.Draft || len(spec.NeededTiles) != 1 {
		t.Fatalf("specific spec = %+v", spec)
	}
	if spec := f.SpecFor("man:" + strings.Repeat("cd", 32)); len(spec.NeededRoles) != 1 || spec.NeededRoles[0] != "embed" {
		t.Fatalf("default spec = %+v", spec)
	}
	var nilFile *File
	if spec := nilFile.SpecFor(man); spec.Draft || spec.NeededTiles != nil || spec.NeededRoles != nil {
		t.Fatalf("nil file spec = %+v", spec)
	}
	for name, body := range map[string]string{
		"bad digest": `{"manifests":{"bad":{"draft":true}}}`,
		"empty tile": `{"default":{"needed_tiles":[""]}}`,
		"empty role": `{"default":{"needed_roles":[""]}}`,
		"bad json":   `{`,
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(dir, name+".json")
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadFile(p); err == nil {
				t.Fatal("accepted invalid plan file")
			}
		})
	}
	if _, err := LoadFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("accepted missing plan file")
	}
}
