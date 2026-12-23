// Package slice picks the parts of a single-file GGUF model that a set of
// tensors needs, so that a donor can fetch those tiles and no others.
package slice

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

const headerRole = "header"

// HeaderTile returns the tile holding the GGUF header. Exactly one tile must
// have that role.
func HeaderTile(tiles []manifest.Tile) (manifest.Tile, error) {
	var header manifest.Tile
	found := 0
	for _, t := range tiles {
		if t.Role == headerRole {
			header = t
			found++
		}
	}
	if found != 1 {
		return manifest.Tile{}, fmt.Errorf("slice: %d header tiles, want 1", found)
	}
	return header, nil
}

// Select returns the header tile and every tile that overlaps one of the named
// tensors, in file order and without duplicates. The tiles are those of the
// one file f was parsed from. A tensor that is unknown, or not wholly covered
// by the tiles, is an error.
func Select(f *gguf.File, tiles []manifest.Tile, tensors []string) ([]manifest.Tile, error) {
	if _, err := HeaderTile(tiles); err != nil {
		return nil, err
	}
	if slices.ContainsFunc(tiles, func(t manifest.Tile) bool { return t.File != 0 }) {
		return nil, errors.New("slice: only single-file models are supported")
	}
	named, err := lookup(f, tensors)
	if err != nil {
		return nil, err
	}

	ordered := slices.Clone(tiles)
	slices.SortFunc(ordered, func(a, b manifest.Tile) int { return cmp.Compare(a.Offset, b.Offset) })
	needed := make([]bool, len(ordered))
	for i, t := range ordered {
		needed[i] = t.Role == headerRole
	}
	for _, tensor := range named {
		start := f.DataStart + tensor.Offset
		end := start + tensor.Bytes
		covered := start // the tensor's bytes before this are in a tile
		for i, t := range ordered {
			tileEnd := t.Offset + t.Length
			if tileEnd <= covered || t.Offset >= end {
				continue
			}
			if t.Offset > covered {
				break
			}
			needed[i] = true
			covered = tileEnd
		}
		if covered < end {
			return nil, fmt.Errorf("slice: tensor %q is not covered by the tiles", tensor.Name)
		}
	}

	var out []manifest.Tile
	for i, t := range ordered {
		if needed[i] {
			out = append(out, t)
		}
	}
	return out, nil
}

// Weights returns the total size in bytes of the named tensors, counting each
// once.
func Weights(f *gguf.File, tensors []string) (uint64, error) {
	named, err := lookup(f, tensors)
	if err != nil {
		return 0, err
	}
	var total uint64
	for _, t := range named {
		total += t.Bytes
	}
	return total, nil
}

// lookup finds the named tensors in f, each listed once.
func lookup(f *gguf.File, names []string) ([]gguf.Tensor, error) {
	byName := make(map[string]gguf.Tensor, len(f.Tensors))
	for _, t := range f.Tensors {
		byName[t.Name] = t
	}
	out := make([]gguf.Tensor, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		t, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("slice: unknown tensor %q", name)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, t)
		}
	}
	return out, nil
}

// Layers returns the number of blocks the header's tensors name, as blk.N.*,
// or 0 if none do.
func Layers(f *gguf.File) uint64 {
	var layers uint64
	for _, t := range f.Tensors {
		rest, ok := strings.CutPrefix(t.Name, "blk.")
		if !ok {
			continue
		}
		index, _, _ := strings.Cut(rest, ".")
		if n, err := strconv.ParseUint(index, 10, 32); err == nil {
			layers = max(layers, n+1)
		}
	}
	return layers
}
