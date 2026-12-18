package s8tiler

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"lukechampine.com/blake3"
)

// TilerVersion goes into every manifest; bump it whenever a cutting rule changes.
const TilerVersion = "qm-tile/0.2.0"

// Tiles longer than MaxTileBytes are cut into PartBytes pieces (role
// suffix "/p<k>"). Found in S8: Gemma 4's per_layer_token_embd tensor is
// 1.93 GB on its own, too coarse a unit for peer "have" maps and resume.
const (
	MaxTileBytes = 256 << 20
	PartBytes    = 128 << 20
)

// Tile is a contiguous byte range of one upstream file (SPEC §2).
type Tile struct {
	Role   string
	Offset uint64
	Length uint64
	ID     string // "tile:" + BLAKE3 hex, filled in by Hash
}

// roleOf maps a tensor name to its tile role (SPEC §2.1). Expert groups
// are not split yet: MoE "_exps" tensors get their own experts/<i> role.
func roleOf(name string) string {
	if strings.HasPrefix(name, "blk.") {
		rest := name[len("blk."):]
		if dot := strings.IndexByte(rest, '.'); dot > 0 {
			if _, err := strconv.ParseUint(rest[:dot], 10, 32); err == nil {
				if strings.Contains(rest[dot:], "_exps") {
					return "experts/" + rest[:dot]
				}
				return "layer/" + rest[:dot]
			}
		}
		return "other"
	}
	switch {
	case strings.HasPrefix(name, "token_embd."):
		return "embed"
	case strings.HasPrefix(name, "output_norm.") || strings.HasPrefix(name, "output."):
		return "head"
	}
	return "other"
}

// Cut splits a validated file into tiles covering [0, Size) exactly.
// Each run of consecutive tensors with the same role is one tile; padding
// belongs to the tile before it; the last tile runs to end of file. A role
// that appears in more than one run gets numbered runs (layer/3/0, ...),
// and "other" runs are always numbered.
func Cut(f *File) []Tile {
	tiles := []Tile{{Role: "header", Offset: 0}}
	if len(f.Tensors) == 0 {
		tiles[0].Length = f.Size
		return tiles
	}
	tiles[0].Length = f.DataStart
	type run struct {
		role  string
		start uint64
	}
	var runs []run
	for _, t := range f.Tensors {
		role := roleOf(t.Name)
		if len(runs) == 0 || runs[len(runs)-1].role != role {
			runs = append(runs, run{role, f.DataStart + t.Offset})
		}
	}
	count := map[string]int{}
	for _, r := range runs {
		count[r.role]++
	}
	seen := map[string]int{}
	for i, r := range runs {
		end := f.Size
		if i+1 < len(runs) {
			end = runs[i+1].start
		}
		name := r.role
		if count[r.role] > 1 || r.role == "other" {
			name = fmt.Sprintf("%s/%d", r.role, seen[r.role])
		}
		seen[r.role]++
		tiles = append(tiles, split(Tile{Role: name, Offset: r.start, Length: end - r.start})...)
	}
	return tiles
}

func split(t Tile) []Tile {
	if t.Length <= MaxTileBytes {
		return []Tile{t}
	}
	var out []Tile
	for k, off := 0, uint64(0); off < t.Length; k, off = k+1, off+PartBytes {
		n := uint64(PartBytes)
		if t.Length-off < n {
			n = t.Length - off
		}
		out = append(out, Tile{Role: fmt.Sprintf("%s/p%d", t.Role, k), Offset: t.Offset + off, Length: n})
	}
	return out
}

// Hash reads the file once, filling in each tile's BLAKE3 id and returning
// the whole-file SHA-256 (SPEC §3).
func Hash(r io.Reader, tiles []Tile) (string, error) {
	whole := sha256.New()
	buf := make([]byte, 4<<20)
	for i := range tiles {
		h := blake3.New(32, nil)
		w := io.MultiWriter(h, whole)
		if _, err := io.CopyBuffer(w, io.LimitReader(r, int64(tiles[i].Length)), buf); err != nil {
			return "", err
		}
		tiles[i].ID = "tile:" + hex.EncodeToString(h.Sum(nil))
	}
	// Tiles must have consumed the whole file.
	if n, _ := r.Read(buf[:1]); n != 0 {
		return "", fmt.Errorf("tiles do not cover the whole file")
	}
	return hex.EncodeToString(whole.Sum(nil)), nil
}

// Manifest returns the tile-relevant part of a SPEC §4 manifest as canonical
// JSON: sorted keys, no whitespace, no HTML escaping (RFC 8785-style for the
// ASCII keys and integer values used here).
func Manifest(path string, f *File, fileSHA string, tiles []Tile) ([]byte, error) {
	ts := make([]any, len(tiles))
	for i, t := range tiles {
		ts[i] = map[string]any{"file": 0, "id": t.ID, "length": t.Length, "offset": t.Offset, "role": t.Role}
	}
	m := map[string]any{
		"schema": 0,
		"tiler":  TilerVersion,
		"files":  []any{map[string]any{"path": filepath.Base(path), "size": f.Size, "sha256": fileSHA}},
		"tiles":  ts,
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// Stats summarises a tiling for the S8 report.
type Stats struct {
	Tiles, SplitRoles          int
	MinLen, MedianLen, MaxLen  uint64
	SmallUnder1MiB, Over256MiB int
}

func Summarise(tiles []Tile) Stats {
	var s Stats
	s.Tiles = len(tiles)
	lens := make([]uint64, 0, len(tiles))
	split := map[string]bool{}
	for _, t := range tiles {
		if t.Role == "header" {
			continue
		}
		lens = append(lens, t.Length)
		if t.Length < 1<<20 {
			s.SmallUnder1MiB++
		}
		if t.Length > 256<<20 {
			s.Over256MiB++
		}
		role := t.Role
		if i := strings.LastIndex(role, "/p"); i > 0 {
			if _, err := strconv.Atoi(role[i+2:]); err == nil {
				role = role[:i]
			}
		}
		if parts := strings.Split(role, "/"); len(parts) == 3 && parts[0] != "other" {
			split[parts[0]+"/"+parts[1]] = true
		}
	}
	s.SplitRoles = len(split)
	if len(lens) > 0 {
		sort.Slice(lens, func(i, j int) bool { return lens[i] < lens[j] })
		s.MinLen, s.MedianLen, s.MaxLen = lens[0], lens[len(lens)/2], lens[len(lens)-1]
	}
	return s
}
