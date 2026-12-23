package slice

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/slice/slicetest"
)

func model(t *testing.T) (*gguf.File, manifest.Manifest) {
	t.Helper()
	data, m := slicetest.Model(4)
	f, err := gguf.Parse(bytes.NewReader(data), uint64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return f, m
}

func roles(tiles []manifest.Tile) []string {
	var out []string
	for _, tile := range tiles {
		out = append(out, tile.Role)
	}
	return out
}

func tileIndex(t *testing.T, tiles []manifest.Tile, role string) int {
	t.Helper()
	i := slices.IndexFunc(tiles, func(tile manifest.Tile) bool { return tile.Role == role })
	if i < 0 {
		t.Fatalf("no tile with role %q in %v", role, roles(tiles))
	}
	return i
}

func TestSelectTakesOnlyTheTilesTheTensorsNeed(t *testing.T) {
	f, m := model(t)
	got, err := Select(f, m.Tiles, []string{"blk.1.a", "blk.1.b", "blk.2.a"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"header", "layer/1", "layer/2"}; !slices.Equal(roles(got), want) {
		t.Fatalf("roles = %v, want %v", roles(got), want)
	}
}

func TestSelectReturnsFileOrder(t *testing.T) {
	f, m := model(t)
	tiles := slices.Clone(m.Tiles)
	slices.Reverse(tiles)
	got, err := Select(f, tiles, []string{"output_norm.weight", "blk.0.b", "token_embd.weight", "blk.0.b"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"header", "embed", "layer/0", "head"}; !slices.Equal(roles(got), want) {
		t.Fatalf("roles = %v, want %v", roles(got), want)
	}
}

// splitTile cuts the tile with the given role in two, the first part holding
// the first n bytes.
func splitTile(t *testing.T, tiles []manifest.Tile, role string, n uint64) []manifest.Tile {
	t.Helper()
	i := tileIndex(t, tiles, role)
	a, b := tiles[i], tiles[i]
	a.Role, a.Length = role+"/p0", n
	b.Role, b.Offset, b.Length = role+"/p1", b.Offset+n, b.Length-n
	return slices.Concat(tiles[:i], []manifest.Tile{a, b}, tiles[i+1:])
}

func TestSelectTakesEveryTileATensorOverlaps(t *testing.T) {
	f, m := model(t)
	tiles := splitTile(t, m.Tiles, "layer/1", 8)
	got, err := Select(f, tiles, []string{"blk.1.a"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"header", "layer/1/p0", "layer/1/p1"}; !slices.Equal(roles(got), want) {
		t.Fatalf("roles = %v, want %v", roles(got), want)
	}
}

func TestSelectRefusesAnUnknownTensor(t *testing.T) {
	f, m := model(t)
	_, err := Select(f, m.Tiles, []string{"blk.1.a", "blk.9.a"})
	if err == nil || !strings.Contains(err.Error(), "blk.9.a") {
		t.Fatalf("err = %v, want one naming blk.9.a", err)
	}
}

func TestSelectRefusesTensorsOutsideEveryTile(t *testing.T) {
	f, m := model(t)
	i := tileIndex(t, m.Tiles, "layer/1")
	tiles := slices.Delete(slices.Clone(m.Tiles), i, i+1)
	if _, err := Select(f, tiles, []string{"blk.1.a"}); err == nil {
		t.Fatal("no error for a tensor outside every tile")
	}
}

func TestSelectRefusesAPartlyCoveredTensor(t *testing.T) {
	f, m := model(t)
	split := splitTile(t, m.Tiles, "layer/1", 8)
	for _, role := range []string{"layer/1/p0", "layer/1/p1"} {
		i := tileIndex(t, split, role)
		tiles := slices.Delete(slices.Clone(split), i, i+1)
		if _, err := Select(f, tiles, []string{"blk.1.a"}); err == nil {
			t.Fatalf("no error with %s missing", role)
		}
	}
}

func TestSelectRefusesASecondFile(t *testing.T) {
	f, m := model(t)
	tiles := slices.Clone(m.Tiles)
	tiles[len(tiles)-1].File = 1
	if _, err := Select(f, tiles, []string{"blk.1.a"}); err == nil {
		t.Fatal("no error for a tile of a second file")
	}
}

func TestHeaderTile(t *testing.T) {
	_, m := model(t)
	got, err := HeaderTile(m.Tiles)
	if err != nil {
		t.Fatal(err)
	}
	if got.Role != "header" || got.Offset != 0 {
		t.Fatalf("got %+v", got)
	}
	if _, err := HeaderTile(m.Tiles[1:]); err == nil {
		t.Fatal("no error without a header tile")
	}
	if _, err := HeaderTile(append(slices.Clone(m.Tiles), got)); err == nil {
		t.Fatal("no error with two header tiles")
	}
}

func TestWeightsSumsTensorSizes(t *testing.T) {
	f, _ := model(t)
	var want uint64
	for _, tensor := range f.Tensors {
		if tensor.Name == "blk.1.a" || tensor.Name == "blk.1.b" {
			want += tensor.Bytes
		}
	}
	got, err := Weights(f, []string{"blk.1.a", "blk.1.b", "blk.1.a"})
	if err != nil {
		t.Fatal(err)
	}
	if want == 0 || got != want {
		t.Fatalf("Weights = %d, want %d", got, want)
	}
	if _, err := Weights(f, []string{"blk.9.a"}); err == nil || !strings.Contains(err.Error(), "blk.9.a") {
		t.Fatalf("err = %v, want one naming blk.9.a", err)
	}
}

func TestLayersCountsTheBlocksOfTheHeader(t *testing.T) {
	data, _ := slicetest.Model(3)
	f, err := gguf.Parse(bytes.NewReader(data), uint64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if n := Layers(f); n != 3 {
		t.Fatalf("Layers = %d, want 3", n)
	}
	if n := Layers(&gguf.File{Tensors: []gguf.Tensor{{Name: "token_embd.weight"}, {Name: "enc.blk.4.a"}}}); n != 0 {
		t.Fatalf("Layers = %d for a model with no blk tensors", n)
	}
}
