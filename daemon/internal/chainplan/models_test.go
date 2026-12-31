package chainplan

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

func TestGuesses(t *testing.T) {
	for id, want := range map[string]bool{"qwen3-8b-q4km": true, "qwen4-35b-a3b-q4km": false, "glm-4.7-flash-q4km": true, "other": true} {
		if Guesses(id) != want {
			t.Errorf("%s: want %v", id, want)
		}
	}
}

func TestEnabledModels(t *testing.T) {
	ms, err := Models()
	if err != nil || len(ms) != 7 || ms[0].ID != "qwen3-8b-q4km" || ms[0].Layers != 36 ||
		ms[1].ID != "qwen4-35b-a3b-q4km" || ms[1].Layers != 40 ||
		ms[2].ID != "glm-4.7-flash-q4km" || ms[2].Layers != 47 ||
		ms[3].ID != "muse-glimmer-1.5-30b-q4k" || ms[3].Layers != 52 ||
		ms[4].ID != "qwen3.5-9b-q4km" || ms[4].Layers != 32 ||
		ms[5].ID != "kimi-linear-48b-a3b-q4km" || ms[5].Layers != 27 ||
		ms[6].ID != "inkling-2-mini-iq4nl" || ms[6].Layers != 24 || ms[6].Loop == nil {
		t.Fatalf("%v %v", ms, err)
	}
	m := ms[0]
	if m.MinRun() != 5 {
		t.Fatal(m.MinRun())
	}
	e, ok := catalog.Get(m.ID)
	if !ok {
		t.Fatal("not in the catalog")
	}
	digest, err := manifest.Digest(&e.Manifest)
	if err != nil || m.Manifest != digest {
		t.Fatalf("manifest %q, want %q: %v", m.Manifest, digest, err)
	}
	// Everything but the header is costed once.
	var want uint64
	for _, tile := range e.Manifest.Tiles {
		if tile.Role != "header" {
			want += tile.Length
		}
	}
	if got := m.RunDisk(0, m.Layers); got != want {
		t.Fatalf("whole model %d, want %d", got, want)
	}
	// 8 KV heads of 128, f16 keys and values, ContextTokens positions.
	if got := m.RunCost(0, 1) - m.RunDisk(0, 1) - OverheadBytes; got != 2*8*128*2*ContextTokens {
		t.Fatalf("KV per layer %d", got)
	}
}

func fixture() Model {
	return Model{Layers: 4, LayerBytes: []uint64{100, 100, 100, 100}, EmbedBytes: 30, HeadBytes: 50}
}

func TestRunCostCountsTheEnds(t *testing.T) {
	m := fixture()
	for _, c := range []struct {
		start, end int
		disk       uint64
	}{{1, 3, 200}, {0, 2, 230}, {2, 4, 250}, {0, 4, 480}} {
		if got := m.RunDisk(c.start, c.end); got != c.disk {
			t.Errorf("RunDisk(%d,%d) = %d, want %d", c.start, c.end, got, c.disk)
		}
		if got := m.RunCost(c.start, c.end); got != c.disk+OverheadBytes {
			t.Errorf("RunCost(%d,%d) = %d", c.start, c.end, got)
		}
	}
	m.KVHeads, m.KVHeadDim = 2, 4
	kv := uint64(2 * (2 * 2 * 4 * 2 * ContextTokens))
	if got := m.RunCost(1, 3); got != 200+kv+OverheadBytes {
		t.Errorf("RunCost with KV = %d", got)
	}
}

func TestValidateRun(t *testing.T) {
	for _, c := range []struct {
		layers, start, end uint64
		want               error
	}{
		{4, 0, 4, ErrRunWholeModel},
		{4, 2, 4, nil},
		{4, 0, 2, nil},
		{4, 4, 4, ErrRunRange},
		{4, 3, 2, ErrRunRange},
		{4, 0, 5, ErrRunRange},
		{4, 5, 6, ErrRunRange},
	} {
		if got := ValidateRun(c.layers, c.start, c.end); !errors.Is(got, c.want) {
			t.Errorf("ValidateRun(%d, %d, %d) = %v, want %v", c.layers, c.start, c.end, got, c.want)
		}
	}
}

func TestTiedHeadCountsTheEmbedding(t *testing.T) {
	m := fixture()
	m.HeadBytes = 0
	if got := m.RunDisk(2, 4); got != 230 {
		t.Errorf("last run %d", got)
	}
	// One tensor serves both ends.
	if got := m.RunDisk(0, 4); got != 430 {
		t.Errorf("both ends %d", got)
	}
}

func TestMinRun(t *testing.T) {
	for layers, want := range map[int]int{8: 1, 9: 2, 32: 4, 36: 5} {
		if got := (Model{Layers: layers}).MinRun(); got != want {
			t.Errorf("%d layers: %d, want %d", layers, got, want)
		}
	}
}

func entry(roles ...string) catalog.Entry {
	e := catalog.Entry{ID: "fixture"}
	for i, role := range roles {
		e.Manifest.Tiles = append(e.Manifest.Tiles, manifest.Tile{Role: role, Length: 1 << i})
	}
	return e
}

func TestFromEntrySumsTileRoles(t *testing.T) {
	m, err := FromEntry(entry(
		"header",               // 1
		"embed/p0", "embed/p1", // 2, 4
		"layer/0/0", "experts/0/0", "layer/0/1/p0", // 8, 16, 32
		"layer/1", "experts/1/r0", "experts/1/r1/p0", // 64, 128, 256
		"head", "other/0", "other/1/p0", // 512, 1024, 2048
	), Shape{KVHeads: 8, KVHeadDim: 128})
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "fixture" || m.Layers != 2 || m.LayerBytes[0] != 8+16+32 || m.LayerBytes[1] != 64+128+256 ||
		m.EmbedBytes != 2+4 || m.HeadBytes != 512 || m.KVHeads != 8 || m.KVHeadDim != 128 {
		t.Fatalf("%+v", m)
	}
}

func TestFromEntryRefusesMissingLayers(t *testing.T) {
	for name, roles := range map[string][]string{
		"gap":          {"embed", "layer/0", "layer/2"},
		"far gap":      {"embed", "layer/0", "layer/4000000000"},
		"no layers":    {"embed", "head"},
		"no embedding": {"layer/0", "head"},
		"unknown role": {"embed", "layer/0", "adapter/0"},
		"bare layer":   {"embed", "layer"},
		"bad index":    {"embed", "layer/x"},
		"negative":     {"embed", "layer/-1"},
	} {
		if _, err := FromEntry(entry(roles...), Shape{KVHeads: 8, KVHeadDim: 128}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// qwen3-0.6b ties its head: the head role holds only the output norm.
func TestTiedHeadFromTheCatalog(t *testing.T) {
	e, ok := catalog.Get("qwen3-0.6b-q8")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, Shape{KVHeads: 8, KVHeadDim: 128})
	if err != nil {
		t.Fatal(err)
	}
	if m.HeadBytes != 4096 || m.EmbedBytes != 165306368 {
		t.Fatalf("embedding %d, head %d", m.EmbedBytes, m.HeadBytes)
	}
	last := m.Layers - 1
	if got, want := m.RunDisk(last, m.Layers), m.LayerBytes[last]+m.EmbedBytes+m.HeadBytes; got != want {
		t.Errorf("last run %d, want %d", got, want)
	}
	want := m.EmbedBytes + m.HeadBytes
	for _, b := range m.LayerBytes {
		want += b
	}
	if got := m.RunDisk(0, m.Layers); got != want {
		t.Errorf("all layers %d, want %d", got, want)
	}
}

func TestFromEntryRefusesLargeOtherTiles(t *testing.T) {
	e := entry("embed", "layer/0", "other/0", "other/1/p0")
	e.Manifest.Tiles[2].Length = 32 << 20
	e.Manifest.Tiles[3].Length = 32 << 20
	if _, err := FromEntry(e, Shape{KVHeads: 8, KVHeadDim: 128}); err != nil {
		t.Fatalf("64 MiB of other tiles: %v", err)
	}
	e.Manifest.Tiles[3].Length++
	if _, err := FromEntry(e, Shape{KVHeads: 8, KVHeadDim: 128}); err == nil {
		t.Fatal("accepted more than 64 MiB of other tiles")
	}
}

// Sizes as in Qwen4-35B-A3B: 40 layers, a next-token block after them and a
// table larger than half the layers that layer 1 reads.
func tableEntry() (catalog.Entry, Shape) {
	e := entry("header", "embed", "head", "other/0/p0", "other/0/p1")
	for i, n := range []uint64{11 * mib, 273 * mib, 398 * mib, 7000 * mib, 6430 * mib} {
		e.Manifest.Tiles[i].Length = n
	}
	for i := range 41 {
		e.Manifest.Tiles = append(e.Manifest.Tiles, manifest.Tile{Role: fmt.Sprintf("layer/%d", i), Length: 495 * mib})
	}
	return e, Shape{KVHeads: 2, KVHeadDim: 256, NextToken: 1, Table: &Table{Tensor: "table", Layer: 1}}
}

func TestTableAndNextTokenBlocksAreCostedWhereTheyAreStored(t *testing.T) {
	e, shape := tableEntry()
	m, err := FromEntry(e, shape)
	if err != nil {
		t.Fatal(err)
	}
	if m.Layers != 40 || len(m.LayerBytes) != 40 {
		t.Fatalf("%d layers", m.Layers)
	}
	const table = 13430
	for _, c := range []struct{ start, end, loaded, disk int }{
		{0, 13, 273 + 13*495, 273 + 13*495 + table},
		{0, 1, 273 + 495, 273 + 495}, // the table's layer is in the next run
		{1, 14, 13 * 495, 13*495 + table},
		{13, 27, 14 * 495, 14 * 495},
		{27, 40, 13*495 + 398, 14*495 + 398 + 273},
		{0, 40, 40*495 + 398 + 273, 41*495 + 398 + 273 + table},
	} {
		if got := m.RunDisk(c.start, c.end); got != uint64(c.disk)*mib {
			t.Errorf("RunDisk(%d,%d) = %d MiB, want %d", c.start, c.end, got/mib, c.disk)
		}
		kv := uint64(c.end-c.start) * 2 * 2 * 256 * 2 * ContextTokens
		if got := m.RunCost(c.start, c.end) - kv - OverheadBytes; got != uint64(c.loaded)*mib {
			t.Errorf("RunCost(%d,%d) loads %d MiB, want %d", c.start, c.end, got/mib, c.loaded)
		}
	}
}

func TestFromEntryRefusesAShapeTheTilesContradict(t *testing.T) {
	for name, change := range map[string]func(*catalog.Entry, *Shape){
		"no table declared":     func(_ *catalog.Entry, s *Shape) { s.Table = nil },
		"no table tiles":        func(e *catalog.Entry, _ *Shape) { e.Manifest.Tiles = slices.Delete(e.Manifest.Tiles, 3, 5) },
		"table past the layers": func(_ *catalog.Entry, s *Shape) { s.Table = &Table{Layer: 40} },
		"only next-token":       func(_ *catalog.Entry, s *Shape) { s.NextToken = 41 },
		"negative next-token":   func(_ *catalog.Entry, s *Shape) { s.NextToken = -1 },
	} {
		e, shape := tableEntry()
		change(&e, &shape)
		if _, err := FromEntry(e, shape); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Qwen3.5 9B's tiles and 32-block, 4-KV-head header (131,072 context bytes a
// token, conservative for its 8 full-attention and 24 recurrent blocks) match
// its shape, and every tile except the header is costed.
func TestQwen35Shape(t *testing.T) {
	e, ok := catalog.Get("qwen3.5-9b-q4km")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, qwen35Shape)
	if err != nil {
		t.Fatal(err)
	}
	if m.Layers != 32 || m.KVHeads != 4 || m.KVHeadDim != 256 || m.NextTokenBytes != 0 || m.Table != nil {
		t.Fatalf("Qwen3.5 model = %+v", m)
	}
	// Keys and values: 4 heads of 256, two bytes each, header charges all 32 blocks.
	if got := uint64(m.Layers) * 2 * m.KVHeads * m.KVHeadDim * 2; got != 131072 {
		t.Errorf("context bytes a token = %d, want 131072", got)
	}
	var want uint64
	for _, tile := range e.Manifest.Tiles {
		if tile.Role != "header" {
			want += tile.Length
		}
	}
	if got := m.RunDisk(0, m.Layers); got != want {
		t.Errorf("whole model %d, want %d", got, want)
	}
}

// Kimi Linear 48B A3B's tiles and 27-block header (34,992 context bytes a
// token, conservative for its 20 KDA and 7 MLA blocks) match its shape, and
// every tile except the header is costed.
func TestKimiLinearShape(t *testing.T) {
	e, ok := catalog.Get("kimi-linear-48b-a3b-q4km")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, kimiLinearShape)
	if err != nil {
		t.Fatal(err)
	}
	if m.Layers != 27 || m.KVHeads != 1 || m.KVHeadDim != 324 || m.NextTokenBytes != 0 || m.Table != nil {
		t.Fatalf("Kimi Linear model = %+v", m)
	}
	// Keys and values: one 576+72 head per block, charged for all 27 blocks.
	if got := uint64(m.Layers) * 2 * m.KVHeads * m.KVHeadDim * 2; got != 34992 {
		t.Errorf("context bytes a token = %d, want 34992", got)
	}
	var want uint64
	for _, tile := range e.Manifest.Tiles {
		if tile.Role != "header" {
			want += tile.Length
		}
	}
	if got := m.RunDisk(0, m.Layers); got != want {
		t.Errorf("whole model %d, want %d", got, want)
	}
}

// Inkling 2 Mini stores 24 blocks with 8 KV heads of 128 and runs its
// [6,18) core three times per token (48 cache slots). Its shape must match the
// header's stored-block KV figure while RunCost charges core KV visits 3x.
func TestInkling2MiniShape(t *testing.T) {
	e, ok := catalog.Get("inkling-2-mini-iq4nl")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, inkling2MiniShape)
	if err != nil {
		t.Fatal(err)
	}
	if m.Layers != 24 || m.KVHeads != 8 || m.KVHeadDim != 128 || m.NextTokenBytes != 0 || m.Table != nil {
		t.Fatalf("Inkling model = %+v", m)
	}
	if l := m.Loop; l == nil || l.Start != 6 || l.End != 18 || l.Count != 3 {
		t.Fatalf("Inkling loop = %+v, want [6,18) x 3", l)
	}
	if l := LoopFor("inkling-2-mini-iq4nl"); l == nil || *l != (Loop{Start: 6, End: 18, Count: 3}) {
		t.Fatalf("LoopFor(inkling-2-mini-iq4nl) = %+v", l)
	}
	// Keys and values: 8 heads of 128, two bytes each, header charges 24 blocks.
	const kvLayer = 2 * 8 * 128 * 2 * ContextTokens
	if got := uint64(m.Layers) * 2 * m.KVHeads * m.KVHeadDim * 2; got != 98304 {
		t.Errorf("context bytes a token = %d, want 98304", got)
	}
	var want uint64
	for _, tile := range e.Manifest.Tiles {
		if tile.Role != "header" && !strings.HasPrefix(tile.Role, "other/") {
			want += tile.Length
		}
	}
	if got := m.RunDisk(0, m.Layers); got != want {
		t.Errorf("whole model %d, want %d", got, want)
	}
	// The 12-block core costs 36 visits of KV, while its weights are stored once.
	if got := m.RunCost(6, 18); got != m.RunDisk(6, 18)+36*kvLayer+OverheadBytes {
		t.Errorf("core RunCost = %d, want %d", got, m.RunDisk(6, 18)+36*kvLayer+OverheadBytes)
	}
	if got := m.RunCost(0, 6); got != m.RunDisk(0, 6)+6*kvLayer+OverheadBytes {
		t.Errorf("prelude RunCost = %d", got)
	}
	if got := m.RunCost(18, 24); got != m.RunDisk(18, 24)+6*kvLayer+OverheadBytes {
		t.Errorf("tail RunCost = %d", got)
	}
	// Only a run that holds the whole core, or none of it, is allowed.
	for _, c := range []struct {
		start, end uint64
		want       error
	}{
		{0, 24, ErrRunWholeModel}, {6, 18, nil}, {0, 18, nil}, {6, 24, nil},
		{0, 6, nil}, {2, 5, nil}, {18, 24, nil}, {6, 20, nil},
		{0, 12, ErrRunLoopCore}, {7, 18, ErrRunLoopCore}, {6, 17, ErrRunLoopCore}, {12, 24, ErrRunLoopCore},
	} {
		if got := m.ValidateRun(c.start, c.end); !errors.Is(got, c.want) {
			t.Errorf("ValidateRun(%d,%d) = %v, want %v", c.start, c.end, got, c.want)
		}
	}
}

// A two-stage Kimi Linear 48B A3B graphics chain (0-14 / 14-27, 4096 context,
// Skippy -15 Vulkan) peaked at 16,480 MiB on the readout stage; stage 0 read
// 14,477 MiB. The plan must leave at least 200 MiB above those measurements.
func TestKimiLinearCostLeavesRoomAboveMeasuredMemory(t *testing.T) {
	e, ok := catalog.Get("kimi-linear-48b-a3b-q4km")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, kimiLinearShape)
	if err != nil {
		t.Fatal(err)
	}
	const readoutPeak, stageZeroPeak = 16480, 14477 // MiB, measured per GPU
	if got := m.RunCost(14, 27) / mib; got < readoutPeak+200 {
		t.Errorf("layers 14-27: %d MiB planned, %d used", got, readoutPeak)
	}
	if got := m.RunCost(0, 14) / mib; got < stageZeroPeak+200 {
		t.Errorf("layers 0-14: %d MiB planned, %d used", got, stageZeroPeak)
	}
}

// A two-stage Qwen3.5 9B graphics chain (0-16 / 16-32, 4096 context, Skippy
// -15 Vulkan) peaked at 3819 MiB of graphics memory on the readout stage. The
// plan must leave at least 200 MiB above that.
func TestQwen35CostLeavesRoomAboveMeasuredMemory(t *testing.T) {
	e, ok := catalog.Get("qwen3.5-9b-q4km")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, qwen35Shape)
	if err != nil {
		t.Fatal(err)
	}
	const peak = 3819 // MiB on the readout stage (16-32); stage 0-16 read 2686 MiB after.
	if got := m.RunCost(16, 32) / mib; got < peak+200 {
		t.Errorf("layers 16-32: %d MiB planned, %d used", got, peak)
	}
	if got := m.RunCost(0, 16) / mib; got < 2686+200 {
		t.Errorf("layers 0-16: %d MiB planned, readout snapshot 2686 MiB", got)
	}
}

// Muse Glimmer's tiles and 52-layer, 2-KV-head header (53,248 context bytes a
// token) match its shape, and every tile except the header is costed.
func TestMuseGlimmerShape(t *testing.T) {
	e, ok := catalog.Get("muse-glimmer-1.5-30b-q4k")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, museGlimmerShape)
	if err != nil {
		t.Fatal(err)
	}
	if m.Layers != 52 || m.KVHeads != 2 || m.KVHeadDim != 128 || m.NextTokenBytes != 0 || m.Table != nil {
		t.Fatalf("Muse model = %+v", m)
	}
	// Keys and values: 2 heads of 128, two bytes each, for 52 layers.
	if got := uint64(m.Layers) * 2 * m.KVHeads * m.KVHeadDim * 2; got != 53248 {
		t.Errorf("context bytes a token = %d, want 53248", got)
	}
	var want uint64
	for _, tile := range e.Manifest.Tiles {
		if tile.Role != "header" {
			want += tile.Length
		}
	}
	if got := m.RunDisk(0, m.Layers); got != want {
		t.Errorf("whole model %d, want %d", got, want)
	}
}

// A two-stage Muse Glimmer graphics chain (0-26 / 26-52, 4096 context, Skippy
// -15 Vulkan) peaked at 8323 MiB of graphics memory on the readout stage. The
// plan must leave at least 200 MiB above that.
func TestMuseGlimmerCostLeavesRoomAboveMeasuredMemory(t *testing.T) {
	e, ok := catalog.Get("muse-glimmer-1.5-30b-q4k")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, museGlimmerShape)
	if err != nil {
		t.Fatal(err)
	}
	const peak = 8323 // MiB
	for _, c := range [][2]int{{0, 26}, {26, 52}} {
		if got := m.RunCost(c[0], c[1]) / mib; got < peak+200 {
			t.Errorf("layers %d-%d: %d MiB planned, %d used", c[0], c[1], got, peak)
		}
	}
}

// Skippy's planner splits Muse Glimmer into three balanced stages and lists
// these resident tensor bytes for them (Skippy -15, plan-split, 4096 context).
func TestMuseGlimmerCostsWhatItsStagesStore(t *testing.T) {
	e, ok := catalog.Get("muse-glimmer-1.5-30b-q4k")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, museGlimmerShape)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		start, end int
		want       uint64
	}{{0, 17, 5385759744}, {17, 35, 4901603328}, {35, 52, 5385786368}} {
		if got := m.RunDisk(c.start, c.end); got != c.want {
			t.Errorf("RunDisk(%d,%d) = %d, want %d", c.start, c.end, got, c.want)
		}
		// Each stage fits a 12 GiB card at one chat place, with overhead and KV.
		if got := m.RunCost(c.start, c.end); got > 12<<30 {
			t.Errorf("RunCost(%d,%d) = %d, over 12 GiB", c.start, c.end, got)
		}
	}
}

// The peaks were measured on CPU stages with a context of 4096 and prompts of
// up to 3900 tokens. The 19-40 run is left out: it was measured only with a
// Skippy that loads the next-token block.
func TestQwen4CostLeavesRoomAboveMeasuredMemory(t *testing.T) {
	e, ok := catalog.Get("qwen4-35b-a3b-q4km")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, qwen4Shape)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		start, end int
		peak       uint64 // MiB
	}{{0, 13, 7173}, {13, 27, 7250}, {27, 40, 7510}, {13, 19, 3423}} {
		if got := m.RunCost(c.start, c.end) / mib; got < c.peak+200 {
			t.Errorf("layers %d-%d: %d MiB planned, %d used", c.start, c.end, got, c.peak)
		}
	}
}

// The highest peak, of any stage in a three-stage chain, applies to all three.
func TestGLMFlashCostLeavesRoomAboveMeasuredMemory(t *testing.T) {
	e, ok := catalog.Get("glm-4.7-flash-q4km")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, glmFlashShape)
	if err != nil {
		t.Fatal(err)
	}
	const peak = 6288 // MiB
	for _, c := range [][2]int{{0, 16}, {16, 32}, {32, 47}} {
		if got := m.RunCost(c[0], c[1]) / mib; got < peak+200 {
			t.Errorf("layers %d-%d: %d MiB planned, %d used", c[0], c[1], got, peak)
		}
	}
}

// The disk costs match the tensors Skippy's planner lists for each stage of the
// model. The table's tiles also hold 2.3 MiB of the last stage's tensors.
func TestQwen4CostsWhatItsStagesStore(t *testing.T) {
	e, ok := catalog.Get("qwen4-35b-a3b-q4km")
	if !ok {
		t.Fatal("not in the catalog")
	}
	m, err := FromEntry(e, qwen4Shape)
	if err != nil {
		t.Fatal(err)
	}
	if m.Layers != 40 {
		t.Fatalf("%d layers", m.Layers)
	}
	for _, c := range []struct {
		start, end int
		want       uint64
	}{{0, 13, 21148027136}, {13, 27, 7103638016}, {27, 40, 8101584896}} {
		got := m.RunDisk(c.start, c.end)
		if max(got, c.want)-min(got, c.want) > 3*mib {
			t.Errorf("RunDisk(%d,%d) = %d, want about %d", c.start, c.end, got, c.want)
		}
	}
	if got := m.RunCost(0, 13); got >= m.TableBytes {
		t.Errorf("the first run needs %d bytes of memory, table included", got)
	}
}
