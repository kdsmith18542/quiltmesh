package chainplan

import (
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

func TestQwen8BIsEnabled(t *testing.T) {
	ms, err := Models()
	if err != nil || len(ms) != 1 || ms[0].ID != "qwen3-8b-q4km" || ms[0].Layers != 36 {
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
	// 8 KV heads of 128, f16 keys and values, 4096 positions.
	if got := m.RunCost(0, 1) - m.RunDisk(0, 1) - OverheadBytes; got != 16<<20 {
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
	), 8, 128)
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
		if _, err := FromEntry(entry(roles...), 8, 128); err == nil {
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
	m, err := FromEntry(e, 8, 128)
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
	if _, err := FromEntry(e, 8, 128); err != nil {
		t.Fatalf("64 MiB of other tiles: %v", err)
	}
	e.Manifest.Tiles[3].Length++
	if _, err := FromEntry(e, 8, 128); err == nil {
		t.Fatal("accepted more than 64 MiB of other tiles")
	}
}
