// Package chainplan holds what the tracker and the daemon must agree on for
// Shared mode: which models are shared and what a run of their layers costs.
// Layer ranges are half-open, [start, end).
package chainplan

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	ContextTokens  = 4096
	MaxReplyTokens = 1024
	// OverheadBytes is the memory a stage needs beyond its tensors and KV cache.
	OverheadBytes = 512 << 20
	MaxStages     = sharedproto.MaxChainStages
)

// Model is what costing needs to know about a shared model.
type Model struct {
	ID, Manifest          string
	Layers                int
	LayerBytes            []uint64
	EmbedBytes, HeadBytes uint64 // HeadBytes is the head role's tiles, output norm included
	KVHeads, KVHeadDim    uint64 // f16
}

// tiedHead reports whether the head reuses the embedding. The head role always
// holds the output norm, so a tied head is small rather than empty.
func (m Model) tiedHead() bool {
	return m.HeadBytes*64 < m.EmbedBytes
}

// maxOtherBytes bounds the other/ tiles a model may leave uncosted.
const maxOtherBytes = 64 << 20

// enabled lists the shared models in fill order.
var enabled = []struct {
	id                 string
	kvHeads, kvHeadDim uint64
}{
	{"qwen3-8b-q4km", 8, 128},
}

// Models returns the enabled models in fill order.
func Models() ([]Model, error) {
	if _, err := catalog.Load(); err != nil {
		return nil, err
	}
	out := make([]Model, 0, len(enabled))
	for _, s := range enabled {
		e, ok := catalog.Get(s.id)
		if !ok {
			return nil, fmt.Errorf("chainplan: %s is not in the catalog", s.id)
		}
		m, err := FromEntry(e, s.kvHeads, s.kvHeadDim)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// roleRE matches the tile roles that are costed (SPEC §2.1): a tensor group,
// an optional run number and an optional /p<k> part. Experts belong to their
// layer.
var roleRE = regexp.MustCompile(`^(?:layer/(\d+)(?:/\d+)?|experts/(\d+)(?:/r?\d+)?|(embed)(?:/\d+)?|(head)(?:/\d+)?)(?:/p\d+)?$`)

// FromEntry sums a catalog entry's tiles by role. Header and other/ tiles are
// not counted; a model with more than maxOtherBytes under other/ is refused.
func FromEntry(e catalog.Entry, kvHeads, kvHeadDim uint64) (Model, error) {
	digest, err := manifest.Digest(&e.Manifest)
	if err != nil {
		return Model{}, fmt.Errorf("chainplan: %s: %w", e.ID, err)
	}
	m := Model{ID: e.ID, Manifest: digest, KVHeads: kvHeads, KVHeadDim: kvHeadDim}
	layers := map[int]uint64{}
	var other uint64
	for _, t := range e.Manifest.Tiles {
		if t.Role == "header" {
			continue
		}
		if strings.HasPrefix(t.Role, "other/") {
			other += t.Length
			continue
		}
		g := roleRE.FindStringSubmatch(t.Role)
		switch {
		case g == nil:
			return Model{}, fmt.Errorf("chainplan: %s: unknown tile role %q", e.ID, t.Role)
		case g[3] != "":
			m.EmbedBytes += t.Length
		case g[4] != "":
			m.HeadBytes += t.Length
		default:
			n, err := strconv.Atoi(g[1] + g[2])
			if err != nil {
				return Model{}, fmt.Errorf("chainplan: %s: tile role %q: %w", e.ID, t.Role, err)
			}
			layers[n] += t.Length
		}
	}
	if other > maxOtherBytes {
		return Model{}, fmt.Errorf("chainplan: %s: %d bytes under other/ are not costed", e.ID, other)
	}
	if len(layers) == 0 || m.EmbedBytes == 0 {
		return Model{}, fmt.Errorf("chainplan: %s: no layer or embedding tiles", e.ID)
	}
	m.Layers = len(layers)
	m.LayerBytes = make([]uint64, m.Layers)
	for i := range m.LayerBytes {
		n, ok := layers[i]
		if !ok {
			return Model{}, fmt.Errorf("chainplan: %s: layer %d has no tiles", e.ID, i)
		}
		m.LayerBytes[i] = n
	}
	return m, nil
}

// RunDisk is the tensor bytes a donor of layers [start, end) stores: the
// layers, the embedding for the first run and the head for the last. A last run
// with a tied head stores the embedding too, once in all. It needs 0 <= start <= end <= Layers.
func (m Model) RunDisk(start, end int) uint64 {
	var n uint64
	for _, b := range m.LayerBytes[start:end] {
		n += b
	}
	first, last := start == 0, end == m.Layers
	if first || (last && m.tiedHead()) {
		n += m.EmbedBytes
	}
	if last {
		n += m.HeadBytes
	}
	return n
}

// RunCost is the memory a donor of layers [start, end) needs: its tensors, the
// run's KV cache for ContextTokens positions and OverheadBytes.
func (m Model) RunCost(start, end int) uint64 {
	// Keys and values, 2 bytes each.
	kvLayer := 2 * m.KVHeads * m.KVHeadDim * 2 * ContextTokens
	return m.RunDisk(start, end) + uint64(end-start)*kvLayer + OverheadBytes
}

// MinRun is the shortest run that lets MaxStages donors cover the model.
func (m Model) MinRun() int {
	return (m.Layers + MaxStages - 1) / MaxStages
}
