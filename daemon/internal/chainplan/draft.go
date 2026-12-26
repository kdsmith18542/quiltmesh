package chainplan

import (
	"fmt"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

// Draft is a small model that the first donor of a chain can run to guess what
// the shared model says next. It has to number tokens as that model does.
type Draft struct {
	ID    string // in the catalogue
	Tiles []manifest.Tile
	Disk  uint64
	// Memory is what running it takes: tensors, KV cache and working buffers.
	Memory uint64
}

// draftOverhead is the memory a draft needs for its working buffers.
const draftOverhead = 256 << 20

// drafts names the guessing model of each shared model that has one.
var drafts = map[string]struct {
	id    string
	shape Shape
}{
	"qwen3-8b-q4km": {"qwen3-0.6b-q8", Shape{KVHeads: 8, KVHeadDim: 128}},
}

// DraftFor returns the guessing model for a shared model, or nil if it has none.
func DraftFor(id string) (*Draft, error) {
	d, ok := drafts[id]
	if !ok || !Guesses(id) {
		return nil, nil
	}
	if _, err := catalog.Load(); err != nil {
		return nil, err
	}
	e, ok := catalog.Get(d.id)
	if !ok || len(e.Manifest.Files) != 1 {
		return nil, fmt.Errorf("chainplan: %s is not in the catalog as one file", d.id)
	}
	m, err := FromEntry(e, d.shape)
	if err != nil {
		return nil, err
	}
	out := &Draft{ID: d.id, Tiles: e.Manifest.Tiles,
		Memory: m.RunCost(0, m.Layers) - OverheadBytes + draftOverhead}
	for _, t := range out.Tiles {
		out.Disk += t.Length
	}
	return out, nil
}
