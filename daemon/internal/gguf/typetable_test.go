package gguf

import (
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"testing"
)

// TestGGMLTypeTableMatchesGGUFPy compares ggmlTypes with llama.cpp's own
// gguf-py table. It runs only when QM_GGUF_PY_TYPES names a JSON file made
// by infra/ci/ggml_types_from_gguf_py.py (the ggml-types CI workflow does
// this against llama.cpp master). A failure means llama.cpp added or changed
// a type: update ggmlTypes deliberately, never by widening acceptance.
func TestGGMLTypeTableMatchesGGUFPy(t *testing.T) {
	path := os.Getenv("QM_GGUF_PY_TYPES")
	if path == "" {
		t.Skip("QM_GGUF_PY_TYPES not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var upstream map[string][3]json.RawMessage
	if err := json.Unmarshal(raw, &upstream); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	seen := map[uint32]bool{}
	var problems []string
	for idStr, e := range upstream {
		id64, err := strconv.ParseUint(idStr, 10, 32)
		if err != nil {
			t.Fatalf("bad type id %q", idStr)
		}
		id := uint32(id64)
		seen[id] = true
		var name string
		var block, size uint64
		if json.Unmarshal(e[0], &name) != nil || json.Unmarshal(e[1], &block) != nil || json.Unmarshal(e[2], &size) != nil {
			t.Fatalf("bad entry for type %d", id)
		}
		ours, ok := ggmlTypes[id]
		switch {
		case !ok:
			problems = append(problems, "missing upstream type "+idStr+" "+name+
				" (block "+strconv.FormatUint(block, 10)+", bytes "+strconv.FormatUint(size, 10)+")")
		case ours.Name != name || ours.BlockSize != block || ours.TypeSize != size:
			problems = append(problems, "type "+idStr+": ours "+ours.Name+" "+
				strconv.FormatUint(ours.BlockSize, 10)+"/"+strconv.FormatUint(ours.TypeSize, 10)+
				", upstream "+name+" "+strconv.FormatUint(block, 10)+"/"+strconv.FormatUint(size, 10))
		}
	}
	for id, ours := range ggmlTypes {
		if !seen[id] {
			problems = append(problems, "type "+strconv.FormatUint(uint64(id), 10)+" "+ours.Name+" is not in upstream gguf-py")
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}
