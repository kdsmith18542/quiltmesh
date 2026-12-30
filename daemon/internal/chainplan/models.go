// Package chainplan holds what the tracker and the daemon must agree on for
// Shared mode: which models are shared and what a run of their layers costs.
// Layer ranges are half-open, [start, end).
package chainplan

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	// ContextTokens is the Shared-mode chat context. It was 4,096 in the
	// first version.
	ContextTokens  = 8192
	MaxReplyTokens = 1024
	// OverheadBytes is the memory a stage needs beyond its tensors and KV cache.
	OverheadBytes = 512 << 20
	MaxStages     = sharedproto.MaxChainStages
)

var (
	// ErrRunRange reports an empty or out-of-range layer run.
	ErrRunRange = errors.New("chainplan: layer run outside the model")
	// ErrRunWholeModel reports a run that covers the whole model. Volunteer
	// donors only hold slices.
	ErrRunWholeModel = errors.New("chainplan: layer run covers the whole model")
	// ErrRunLoopCore reports a run whose range would split a looped core
	// across helpers. The core must execute all its passes on one helper.
	ErrRunLoopCore = errors.New("chainplan: layer run splits a looped core")
)

// ValidateRun checks that layers [start, end) form a donor run of a model
// with layers: non-empty, inside the model, and not the whole model.
func ValidateRun(layers, start, end uint64) error {
	switch {
	case start >= end || end > layers:
		return ErrRunRange
	case end-start == layers:
		return ErrRunWholeModel
	default:
		return nil
	}
}

// ValidateRunLoop is ValidateRun with a looped model's core constraint: a run
// that touches the looped core must contain all of it, so the core's passes
// stay on one helper. loop may be nil.
func ValidateRunLoop(layers, start, end uint64, loop *Loop) error {
	if err := ValidateRun(layers, start, end); err != nil {
		return err
	}
	if loop != nil && start < end {
		s, e := int(start), int(end)
		if s < loop.End && e > loop.Start && (s > loop.Start || e < loop.End) {
			return ErrRunLoopCore
		}
	}
	return nil
}

// Loop describes a model that runs its stored blocks [Start, End) Count times
// per token, each visit with its own cache slot. Weights are stored once;
// KV/recurrent memory is charged per visit.
type Loop struct {
	Start, End, Count int
}

// Visits returns how many executed layer visits layers [start, end) cover:
// one per stored block outside the core and Count per core block. A nil loop
// behaves as one visit per layer.
func (l *Loop) Visits(start, end int) uint64 {
	if end <= start {
		return 0
	}
	n := uint64(end - start)
	if l == nil {
		return n
	}
	lo, hi := max(start, l.Start), min(end, l.End)
	if hi > lo {
		n += uint64(hi-lo) * uint64(l.Count-1)
	}
	return n
}

// Model is what costing needs to know about a shared model.
type Model struct {
	ID, Manifest          string
	Layers                int
	LayerBytes            []uint64
	EmbedBytes, HeadBytes uint64 // HeadBytes is the head role's tiles, output norm included
	KVHeads, KVHeadDim    uint64 // f16
	// NextTokenBytes is the size of the model's next-token prediction blocks,
	// which are not among Layers. The last run stores them but does not load
	// them: donors run with the model's own prediction turned off.
	NextTokenBytes uint64
	// Table is the model's table that is read from disk, nil if it has none.
	Table      *Table
	TableBytes uint64
	// ExtraMemory is what a stage of this model needs beyond OverheadBytes.
	ExtraMemory uint64
	// Loop is set for a model whose core blocks execute several times per
	// token (for example Inkling 2 Mini's three-pass [6,18) core). nil for a
	// model that executes each stored block once.
	Loop *Loop
}

// Table names a tensor Skippy reads row by row from disk instead of loading.
// The run holding Layer stores it.
type Table struct {
	Tensor string
	Layer  int
}

// Shape is what costing needs beyond a model's tiles.
type Shape struct {
	KVHeads, KVHeadDim uint64
	// NextToken is how many of the model's last blocks only predict further
	// tokens.
	NextToken int
	// Table is where the other/ tiles belong, nil if they hold no table.
	Table *Table
	// ExtraMemory is what a stage needs beyond OverheadBytes, for models whose
	// working buffers do not fit in it.
	ExtraMemory uint64
	// Loop is a fixed repeated core, nil when each stored block executes once.
	Loop *Loop
	// NoGuess says that checking guessed tokens slows the model down.
	NoGuess bool
}

// Guesses reports whether the first stage should guess tokens for a model.
func Guesses(id string) bool {
	for _, s := range enabled {
		if s.id == id {
			return !s.shape.NoGuess
		}
	}
	return true
}

// tiedHead reports whether the head reuses the embedding. The head role always
// holds the output norm, so a tied head is small rather than empty.
func (m Model) tiedHead() bool {
	return m.HeadBytes*64 < m.EmbedBytes
}

// maxOtherBytes bounds the other/ tiles a model may leave uncosted.
const maxOtherBytes = 64 << 20

// qwen4Shape also covers the working buffers of its residual streams. On a
// GPU, checking guesses took it longer than generating the tokens one by one.
var qwen4Shape = Shape{KVHeads: 2, KVHeadDim: 256, NextToken: 1,
	Table: &Table{Tensor: "per_layer_token_embd.weight", Layer: 1}, ExtraMemory: 256 << 20, NoGuess: true}

// glmFlashShape is for compressed attention: one set of 576 key and 512 value
// numbers a token, which 544 averages.
var glmFlashShape = Shape{KVHeads: 1, KVHeadDim: 544, ExtraMemory: 128 << 20}

// museGlimmerShape is for Muse Glimmer 1.5 30B: 52 layers with 2 KV heads of
// 128 (the GGUF header reports 53248 bytes of context a token). Some layers use
// sliding attention, but the header's cost assumes the whole context for every
// layer, which also matches the planner's conservative admission. A two-stage
// 0-26/26-52 graphics chain peaked at 8323 MiB on the readout stage, 221 MiB
// over the default working-memory allowance, so ExtraMemory adds 512 MiB.
var museGlimmerShape = Shape{KVHeads: 2, KVHeadDim: 128, ExtraMemory: 512 << 20}

// qwen35Shape is for Qwen3.5 9B: 32 blocks with 4 KV heads of 256 values.
// Its GGUF header reports 131,072 context bytes a token, which assumes every
// block keeps a full context; 24 blocks are actually gated-delta-net layers
// with running state instead of a KV cache. The planner's header-matching cost
// conservatively charges KV for all 32 blocks, which also covers that running
// state. A two-stage 0-16/16-32 graphics chain peaked at 3819 MiB on the
// readout stage, 224 MiB over the default 512 MiB working-memory allowance
// (plan 3595 MiB), so ExtraMemory adds 512 MiB, leaving 4107 MiB planned and
// 288 MiB above the measured peak.
var qwen35Shape = Shape{KVHeads: 4, KVHeadDim: 256, ExtraMemory: 512 << 20}

// kimiLinearShape is for Kimi Linear 48B A3B: 27 blocks, of which 7 use MLA
// full attention and 20 use Kimi Delta Attention. Its GGUF header reports
// 34,992 context bytes a token, charging every block one 576-key, 72-value
// head; KVHeadDim 324 packs those two unequal head sizes into the planner's
// single dimension. The 20 KDA blocks keep running state instead of a KV
// cache; the header's all-block charge conservatively covers that state.
// A two-stage 0-14/14-27 graphics chain read 14,477 MiB and peaked at
// 16,480 MiB on the readout stage, 1,488 MiB over the default working-memory
// allowance, so ExtraMemory adds 2 GiB (17,040 MiB planned for 14-27).
var kimiLinearShape = Shape{KVHeads: 1, KVHeadDim: 324, ExtraMemory: 2 << 30}

// inkling2MiniShape is for Inkling 2 Mini: 24 stored blocks with 8 KV heads
// of 128, and a fixed looped core [6,18) run three times per token. The GGUF
// header reports 98,304 context bytes a token for the 24 stored blocks; the
// loop makes RunCost charge the core's 12 blocks for all 3 visits (48 cache
// slots in total). A Shared run touching the core must contain all of it.
// It is not in enabled yet: Skippy's stage planner rejects every split of a
// looped trunk ("a looped trunk is not a linear block chain"), including cuts
// outside the core, so no Shared chain can load it until Skippy plans loops.
var inkling2MiniShape = Shape{KVHeads: 8, KVHeadDim: 128,
	Loop: &Loop{Start: 6, End: 18, Count: 3}}

// enabled lists the shared models in fill order.
var enabled = []struct {
	id    string
	shape Shape
}{
	{"qwen3-8b-q4km", Shape{KVHeads: 8, KVHeadDim: 128}},
	{"qwen4-35b-a3b-q4km", qwen4Shape},
	{"glm-4.7-flash-q4km", glmFlashShape},
	{"muse-glimmer-1.5-30b-q4k", museGlimmerShape},
	{"qwen3.5-9b-q4km", qwen35Shape},
	{"kimi-linear-48b-a3b-q4km", kimiLinearShape},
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
		m, err := FromEntry(e, s.shape)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// LoopFor returns the looped core of an enabled Shared model, nil when the id
// is not enabled or has no loop.
func LoopFor(id string) *Loop {
	for _, s := range enabled {
		if s.id == id {
			return s.shape.Loop
		}
	}
	return nil
}

// roleRE matches the tile roles that are costed (SPEC §2.1): a tensor group,
// an optional run number and an optional /p<k> part. Experts belong to their
// layer.
var roleRE = regexp.MustCompile(`^(?:layer/(\d+)(?:/\d+)?|experts/(\d+)(?:/r?\d+)?|(embed)(?:/\d+)?|(head)(?:/\d+)?)(?:/p\d+)?$`)

// FromEntry sums a catalog entry's tiles by role. The header is not counted,
// nor are other/ tiles unless shape says they are a table; a model with more
// than maxOtherBytes of them is then refused.
func FromEntry(e catalog.Entry, shape Shape) (Model, error) {
	digest, err := manifest.Digest(&e.Manifest)
	if err != nil {
		return Model{}, fmt.Errorf("chainplan: %s: %w", e.ID, err)
	}
	m := Model{ID: e.ID, Manifest: digest, KVHeads: shape.KVHeads, KVHeadDim: shape.KVHeadDim,
		ExtraMemory: shape.ExtraMemory}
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
	if shape.Table != nil {
		if other == 0 {
			return Model{}, fmt.Errorf("chainplan: %s: no tiles for its table", e.ID)
		}
		m.Table, m.TableBytes = shape.Table, other
	} else if other > maxOtherBytes {
		return Model{}, fmt.Errorf("chainplan: %s: %d bytes under other/ are not costed", e.ID, other)
	}
	if shape.NextToken < 0 || len(layers) <= shape.NextToken || m.EmbedBytes == 0 {
		return Model{}, fmt.Errorf("chainplan: %s: no layer or embedding tiles", e.ID)
	}
	m.Layers = len(layers) - shape.NextToken
	for i := range len(layers) {
		n, ok := layers[i]
		switch {
		case !ok:
			return Model{}, fmt.Errorf("chainplan: %s: layer %d has no tiles", e.ID, i)
		case i < m.Layers:
			m.LayerBytes = append(m.LayerBytes, n)
		default:
			m.NextTokenBytes += n
		}
	}
	if t := m.Table; t != nil && (t.Layer < 0 || t.Layer >= m.Layers) {
		return Model{}, fmt.Errorf("chainplan: %s: its table belongs to layer %d of %d", e.ID, t.Layer, m.Layers)
	}
	if shape.Loop != nil {
		l := *shape.Loop
		if l.Start <= 0 || l.Start >= l.End || l.End > m.Layers || l.Count < 2 ||
			m.Layers+(l.Count-1)*(l.End-l.Start) > 512 {
			return Model{}, fmt.Errorf("chainplan: %s: invalid loop", e.ID)
		}
		m.Loop = &l
	}
	return m, nil
}

// ValidateRun checks that layers [start, end) form a donor run of this model,
// including the looped-core constraint when the model has one.
func (m Model) ValidateRun(start, end uint64) error {
	return ValidateRunLoop(uint64(m.Layers), start, end, m.Loop)
}

// splitsCore reports whether [start, end) touches a looped core without
// containing all of it.
func (m Model) splitsCore(start, end int) bool {
	l := m.Loop
	if l == nil || start >= end {
		return false
	}
	return start < l.End && end > l.Start && (start > l.Start || end < l.End)
}

// RunDisk is the tensor bytes a donor of layers [start, end) stores: the
// layers, the embedding for the first run, the head and next-token blocks for
// the last, and the table for the run holding its layer. A last run with a tied
// head or next-token blocks stores the embedding too, once in all. It needs
// 0 <= start <= end <= Layers.
func (m Model) RunDisk(start, end int) uint64 {
	n := m.runMemory(start, end)
	if end == m.Layers && m.NextTokenBytes > 0 {
		n += m.NextTokenBytes
		if start > 0 && !m.tiedHead() {
			n += m.EmbedBytes // the blocks read it
		}
	}
	if m.Table != nil && start <= m.Table.Layer && m.Table.Layer < end {
		n += m.TableBytes
	}
	return n
}

// runMemory is the part of RunDisk that is loaded: all but the table and the
// next-token blocks with their copy of the embedding.
func (m Model) runMemory(start, end int) uint64 {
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

// RunCost is the memory a donor of layers [start, end) needs: the tensors it loads, the
// run's KV cache for ContextTokens positions, OverheadBytes and ExtraMemory.
func (m Model) RunCost(start, end int) uint64 { return m.PlacesCost(start, end, 1) }

// PlacesCost is RunCost with a KV cache for each of so many chats.
func (m Model) PlacesCost(start, end, places int) uint64 {
	// Keys and values, 2 bytes each, charged once per executed layer visit:
	// a looped core block keeps a cache slot for each pass.
	kvLayer := 2 * m.KVHeads * m.KVHeadDim * 2 * ContextTokens
	return m.runMemory(start, end) + uint64(places)*m.Loop.Visits(start, end)*kvLayer + OverheadBytes + m.ExtraMemory
}

// MinRun is the shortest run that lets MaxStages donors cover the model.
func (m Model) MinRun() int {
	return (m.Layers + MaxStages - 1) / MaxStages
}
