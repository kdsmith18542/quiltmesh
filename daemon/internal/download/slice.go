package download

// A slice is a sparse file of a model's full size holding only some of its
// tiles. It lives where the caller puts it and is not part of the library: it
// gets no job, no local-model record and no seeding.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"lukechampine.com/blake3"
)

// ErrNoSparseFiles means the disk would allocate a slice file in full.
var ErrNoSparseFiles = errors.New("this disk cannot hold a partial model file")

// sliceRecordPath names the JSON list of the IDs of a slice's verified tiles.
func sliceRecordPath(path string) string { return path + ".tiles" }

// FetchSliceTiles puts the given tiles of a single-file model into the slice
// at path, creating it if absent. Tiles the slice's record names are not
// fetched again, so a call can follow an interrupted or narrower one. Bytes
// reach the file only after they match their tile ID, but the call does not
// reread what the file already held: nothing in the slice is to be used until
// VerifySliceTiles has passed it. Calls for one path must not overlap.
func (m *Manager) FetchSliceTiles(ctx context.Context, modelID, path string, tiles []manifest.Tile) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e, ok := m.entry(modelID)
	if !ok {
		return fmt.Errorf("download: unknown model %q", modelID)
	}
	if len(e.Manifest.Files) != 1 {
		return fmt.Errorf("download: a slice needs a single-file model, %q has %d files", modelID, len(e.Manifest.Files))
	}
	size := e.Manifest.Files[0].Size
	for _, t := range tiles {
		if t.File != 0 || t.Offset > size || t.Length == 0 || t.Length > size-t.Offset {
			return fmt.Errorf("download: tile %s is outside the model file", t.ID)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, fresh, err := openSlice(path, int64(size))
	if err != nil {
		return err
	}
	defer f.Close()

	// A new file holds none of what an old record names.
	var held map[string]bool
	if !fresh {
		held = SliceRecord(path)
	}
	recorded := maps.Clone(held)
	if recorded == nil {
		recorded = map[string]bool{}
	}
	if err := saveSliceRecord(path, e.Manifest.Tiles, recorded); err != nil {
		return err
	}

	// Tiles in flight get their own directory, so that leftovers of an
	// interrupted call can be cleared without touching other downloads.
	parts := path + ".parts"
	if err := os.RemoveAll(parts); err != nil {
		return err
	}
	if err := os.Mkdir(parts, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(parts)

	sources := m.sliceSources(e, modelID, parts)
	for _, t := range tiles {
		// Identical tiles share an ID, so only what was held on entry is
		// skipped: each of them is written where it belongs.
		if held[t.ID] {
			continue
		}
		temp, err := m.fetchFromSources(ctx, sources, t)
		if err != nil {
			return fmt.Errorf("download: tile %s (%s): %w", t.ID, t.Role, err)
		}
		if err := copyTile(f, t, temp); err != nil {
			return err
		}
		_ = os.Remove(temp)
		recorded[t.ID] = true
		if err := saveSliceRecord(path, e.Manifest.Tiles, recorded); err != nil {
			return err
		}
	}
	return nil
}

// VerifySliceTiles rehashes each tile from the slice at path and returns those
// whose bytes do not match their ID, dropping them from the record so that the
// next fetch replaces them. It stops when ctx is done.
func VerifySliceTiles(ctx context.Context, path string, tiles []manifest.Tile) (bad []manifest.Tile, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	for _, t := range tiles {
		ok, err := hashMatches(ctx, f, t)
		if err != nil {
			return nil, err
		}
		if !ok {
			bad = append(bad, t)
		}
	}
	if len(bad) > 0 {
		if err := dropFromSliceRecord(path, bad); err != nil {
			return nil, err
		}
	}
	return bad, nil
}

func dropFromSliceRecord(path string, tiles []manifest.Tile) error {
	held := SliceRecord(path)
	for _, t := range tiles {
		delete(held, t.ID)
	}
	return writeSliceRecord(path, slices.Sorted(maps.Keys(held)))
}

// contextReader fails once its context is done, so that a long hash can stop.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func hashMatches(ctx context.Context, f *os.File, t manifest.Tile) (bool, error) {
	h := blake3.New(32, nil)
	src := contextReader{ctx, io.NewSectionReader(f, int64(t.Offset), int64(t.Length))}
	n, err := io.CopyBuffer(h, src, make([]byte, 1<<20))
	if err != nil {
		return false, err
	}
	return uint64(n) == t.Length && hex.EncodeToString(h.Sum(nil)) == strings.TrimPrefix(t.ID, "tile:"), nil
}

// openSlice opens the slice at path. A missing file, or one of the wrong size,
// is replaced by an empty sparse file that appears at path only once it has its
// full size and the disk is known to keep it sparse; fresh reports that. An existing slice is not
// checked for sparseness, as its fetched tiles take up disk.
func openSlice(path string, size int64) (file *os.File, fresh bool, err error) {
	info, err := os.Stat(path)
	if err == nil && info.Size() == size {
		f, err := os.OpenFile(path, os.O_RDWR, 0o600)
		return f, false, err
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".new-*")
	if err != nil {
		return nil, false, err
	}
	tmp := f.Name()
	err = markSparse(f)
	if err == nil {
		err = f.Truncate(size)
	}
	if err == nil {
		err = sparseSupported(f, size)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		// Windows cannot rename a file with an open handle.
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return nil, false, err
	}
	f, err = os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// sliceSources returns one download state per source, in the order to try them.
// Each starts with its own source and leaves it only for a faster one, so that
// a source with wrong bytes can be told from the others.
func (m *Manager) sliceSources(e catalog.Entry, modelID, parts string) []*runState {
	var out []*runState
	all := m.sourcesFor(e.Manifest.Files[0])
	for i := range all {
		one := e
		file := e.Manifest.Files[0]
		// Without a content hash, sourcesFor adds no mirror of its own.
		file.SHA256, file.Sources = "", slices.Concat(all[i:], all[:i])
		one.Manifest.Files = []manifest.File{file}
		out = append(out, &runState{entry: one, modelID: modelID, modelDir: parts, donated: true})
	}
	return out
}

// fetchFromSources returns a temporary file holding the verified tile. A source
// that fails moves to the back, so that later tiles try the others first.
func (m *Manager) fetchFromSources(ctx context.Context, sources []*runState, tile manifest.Tile) (string, error) {
	lastErr := errors.New("no usable HTTPS source")
	for range sources {
		temp, err := m.fetchTile(ctx, sources[0], tile)
		if err == nil {
			return temp, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		lastErr = err
		first := sources[0]
		copy(sources, sources[1:])
		sources[len(sources)-1] = first
	}
	return "", lastErr
}

// copyTile writes a verified tile into the slice and flushes it to disk, so
// that the record never gets ahead of the file.
func copyTile(f *os.File, tile manifest.Tile, temp string) error {
	src, err := os.Open(temp)
	if err != nil {
		return err
	}
	defer src.Close()
	n, err := io.CopyBuffer(io.NewOffsetWriter(f, int64(tile.Offset)), src, make([]byte, 1<<20))
	if err != nil {
		return err
	}
	if uint64(n) != tile.Length {
		return fmt.Errorf("download: short tile copy: %d of %d", n, tile.Length)
	}
	return f.Sync()
}

// SliceRecord returns the recorded tile IDs. A missing or unreadable record
// is empty, which only means fetching again.
func SliceRecord(path string) map[string]bool {
	var ids []string
	if raw, err := os.ReadFile(sliceRecordPath(path)); err == nil {
		if json.Unmarshal(raw, &ids) != nil {
			ids = nil
		}
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// saveSliceRecord replaces the record, listing IDs in manifest order.
func saveSliceRecord(path string, tiles []manifest.Tile, verified map[string]bool) error {
	ids := []string{}
	for _, t := range tiles {
		if verified[t.ID] && !slices.Contains(ids, t.ID) {
			ids = append(ids, t.ID)
		}
	}
	return writeSliceRecord(path, ids)
}

// writeSliceRecord replaces the record in one step.
func writeSliceRecord(path string, ids []string) error {
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".record-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // nothing to remove after the rename
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), sliceRecordPath(path))
}
