package download

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/slice"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/slice/slicetest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

type sliceFixture struct {
	mgr    *Manager
	store  *store.Store
	data   []byte
	path   string
	header manifest.Tile
	tiles  []manifest.Tile // the header and two tensors
	other  manifest.Tile   // a tile outside tiles
}

// newSliceFixture serves slicetest.Model through handler. A true
// mirror makes the server the mirror too.
func newSliceFixture(t *testing.T, handler func(data []byte) http.Handler, mirror bool, edit func(*manifest.Manifest)) sliceFixture {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("slices are written on Linux and Windows only")
	}
	data, m := slicetest.Model(2)
	f, err := gguf.Parse(bytes.NewReader(data), uint64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	tiles, err := slice.Select(f, m.Tiles, []string{"token_embd.weight", "output_norm.weight"})
	if err != nil {
		t.Fatal(err)
	}
	header, err := slice.HeaderTile(m.Tiles)
	if err != nil {
		t.Fatal(err)
	}
	other := m.Tiles[slices.IndexFunc(m.Tiles, func(x manifest.Tile) bool { return !slices.Contains(tiles, x) })]

	srv := httptest.NewTLSServer(handler(data))
	t.Cleanup(srv.Close)
	m.Files[0].Sources = []string{srv.URL + "/resolve"}
	if edit != nil {
		edit(&m)
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Entries:   []catalog.Entry{{ID: "slicetest", Manifest: m}},
		Store:     st,
		ModelsDir: filepath.Join(dir, "models"),
		Transport: srv.Client().Transport,
		AllowHost: func(string) bool { return true },
	}
	if mirror {
		cfg.MirrorBase = srv.URL
	}
	mgr, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return sliceFixture{mgr, st, data, filepath.Join(dir, "slices", "slicetest.gguf"), header, tiles, other}
}

func serving(rs *rangeServer) func([]byte) http.Handler {
	return func(data []byte) http.Handler {
		rs.data = data
		return rs
	}
}

func (f sliceFixture) fetch(tiles ...manifest.Tile) error {
	return f.mgr.FetchSliceTiles(context.Background(), "slicetest", f.path, tiles)
}

func rangesOf(tiles ...manifest.Tile) []string {
	var out []string
	for _, t := range tiles {
		out = append(out, fmt.Sprintf("bytes=%d-%d", t.Offset, t.Offset+t.Length-1))
	}
	return out
}

func recordedTiles(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path + ".tiles")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

// assertSlice checks that the file holds exactly the given tiles of the model,
// with zeros everywhere else.
func assertSlice(t *testing.T, f sliceFixture, tiles ...manifest.Tile) {
	t.Helper()
	want := make([]byte, len(f.data))
	var ids []string
	for _, tile := range tiles {
		end := tile.Offset + tile.Length
		copy(want[tile.Offset:end], f.data[tile.Offset:end])
		ids = append(ids, tile.ID)
	}
	got, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("slice file differs: %d bytes, want %d", len(got), len(want))
	}
	recorded := recordedTiles(t, f.path)
	slices.Sort(recorded)
	slices.Sort(ids)
	if !slices.Equal(recorded, ids) {
		t.Fatalf("record = %v, want %v", recorded, ids)
	}
	entries, err := os.ReadDir(filepath.Dir(f.path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("leftovers beside the slice: %v", entries)
	}
}

func TestFetchSliceRequestsOnlyItsTiles(t *testing.T) {
	rs := &rangeServer{}
	f := newSliceFixture(t, serving(rs), false, nil)
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	if want := rangesOf(f.tiles...); !slices.Equal(rs.ranges, want) {
		t.Fatalf("ranges = %v, want %v", rs.ranges, want)
	}
	assertSlice(t, f, f.tiles...)
}

func TestFetchSliceRejectsWrongBytes(t *testing.T) {
	rs := &rangeServer{bad: true} // wrong bytes for the header only
	f := newSliceFixture(t, serving(rs), false, nil)
	if err := f.fetch(f.other, f.header); err == nil {
		t.Fatal("wrong bytes accepted")
	}
	assertSlice(t, f, f.other)
}

func TestFetchSliceTriesTheNextSource(t *testing.T) {
	mirror := &rangeServer{bad: true}
	source := &rangeServer{}
	f := newSliceFixture(t, func(data []byte) http.Handler {
		mirror.data, source.data = data, data
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(r.URL.Path) > 3 && r.URL.Path[:3] == "/m/" {
				r.URL.Path = "/file"
				mirror.ServeHTTP(w, r)
				return
			}
			source.ServeHTTP(w, r)
		})
	}, true, nil)
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	assertSlice(t, f, f.tiles...)
	// The failed mirror is not asked again for the tiles that follow.
	for _, rng := range mirror.ranges {
		if rng != rangesOf(f.header)[0] {
			t.Fatalf("mirror was asked for %s after it failed", rng)
		}
	}
	if len(mirror.ranges) == 0 || !slices.Equal(source.ranges, rangesOf(f.tiles...)) {
		t.Fatalf("mirror = %v, source = %v", mirror.ranges, source.ranges)
	}
}

func TestFetchSliceLeavesAQuietSource(t *testing.T) {
	var quiet atomic.Int64
	source := &rangeServer{}
	f := newSliceFixture(t, func(data []byte) http.Handler {
		source.data = data
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/m/") {
				if r.URL.Path = "/file"; r.Method == http.MethodGet {
					quiet.Add(1)
					w.WriteHeader(http.StatusPartialContent)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
			}
			source.ServeHTTP(w, r)
		})
	}, true, nil)
	f.mgr.quietLimit = 200 * time.Millisecond
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	assertSlice(t, f, f.tiles...)
	// One try and two measurements, the second on a new connection; the tiles
	// that follow stay with the other source.
	if n := quiet.Load(); n != 3 {
		t.Errorf("the quiet mirror was asked %d times", n)
	}
}

func TestFetchSliceResumes(t *testing.T) {
	rs := &rangeServer{}
	f := newSliceFixture(t, serving(rs), false, nil)
	if err := f.fetch(f.header); err != nil {
		t.Fatal(err)
	}
	rs.ranges = nil
	if err := f.fetch(f.header, f.other); err != nil {
		t.Fatal(err)
	}
	if want := rangesOf(f.other); !slices.Equal(rs.ranges, want) {
		t.Fatalf("ranges = %v, want %v", rs.ranges, want)
	}
	assertSlice(t, f, f.header, f.other)

	// A call for other tiles keeps what is already recorded.
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	all := append(slices.Clone(f.tiles), f.other)
	assertSlice(t, f, all...)
}

func TestFetchSliceResumesAFilledFile(t *testing.T) {
	rs := &rangeServer{}
	f := newSliceFixture(t, serving(rs), false, nil)
	all := append(slices.Clone(f.tiles), f.other)
	if err := f.fetch(all...); err != nil {
		t.Fatal(err)
	}
	// Allocate every block, as on a slice that is mostly fetched.
	got, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, got, 0o600); err != nil {
		t.Fatal(err)
	}
	rs.ranges = nil
	if err := f.fetch(all...); err != nil {
		t.Fatal(err)
	}
	if len(rs.ranges) != 0 {
		t.Fatalf("refetched %v", rs.ranges)
	}
}

func TestFetchSliceRefetchesACorruptedTile(t *testing.T) {
	rs := &rangeServer{}
	f := newSliceFixture(t, serving(rs), false, nil)
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	victim := f.tiles[1]
	file, err := os.OpenFile(f.path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte{f.data[victim.Offset] ^ 0xff}, int64(victim.Offset)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	bad, err := VerifySliceTiles(context.Background(), f.path, f.tiles)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(bad, []manifest.Tile{victim}) {
		t.Fatalf("bad = %v, want %v", bad, victim)
	}
	rs.ranges = nil
	// A call for another tile drops the damaged one from the record.
	if err := f.fetch(f.header); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(recordedTiles(t, f.path), victim.ID) {
		t.Fatal("record still names the damaged tile")
	}
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	if want := rangesOf(victim); !slices.Equal(rs.ranges, want) {
		t.Fatalf("ranges = %v, want %v", rs.ranges, want)
	}
	assertSlice(t, f, f.tiles...)
}

func TestFetchSliceLeavesTheLibraryAlone(t *testing.T) {
	f := newSliceFixture(t, serving(&rangeServer{}), false, nil)
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	if got := f.store.LocalModels(); len(got) != 0 {
		t.Fatalf("local models = %v", got)
	}
	if got := f.mgr.Jobs(); len(got) != 0 {
		t.Fatalf("jobs = %v", got)
	}
}

func TestFetchSliceRefusesMultiFileModels(t *testing.T) {
	rs := &rangeServer{}
	f := newSliceFixture(t, serving(rs), false, func(m *manifest.Manifest) {
		m.Files = append(m.Files, m.Files[0])
	})
	if err := f.fetch(f.header); err == nil {
		t.Fatal("multi-file model accepted")
	}
	if _, err := os.Stat(f.path); !errors.Is(err, os.ErrNotExist) || len(rs.ranges) != 0 {
		t.Fatalf("stat = %v, ranges = %v", err, rs.ranges)
	}
}

func TestSparseSupported(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("slices are written on Linux and Windows only")
	}
	const size = 1 << 20
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := markSparse(f); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := sparseSupported(f, size); err != nil {
		t.Fatalf("sparse file: %v", err)
	}
	if _, err := f.Write(bytes.Repeat([]byte{1}, size)); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := sparseSupported(f, size); !errors.Is(err, ErrNoSparseFiles) {
		t.Fatalf("allocated file: %v", err)
	}
}

// Rehashing a large slice takes long enough to need stopping.
func TestVerifySliceTilesStopsWhenCancelled(t *testing.T) {
	f := newSliceFixture(t, serving(&rangeServer{}), false, nil)
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := VerifySliceTiles(ctx, f.path, f.tiles); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if err := f.mgr.FetchSliceTiles(ctx, "slicetest", f.path, f.tiles); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	// A cancelled call must not forget what the slice holds.
	if got := recordedTiles(t, f.path); len(got) != len(f.tiles) {
		t.Fatalf("record = %v", got)
	}
}

// Rehashing is left to VerifySliceTiles, which forgets what fails.
func TestFetchSliceTrustsTheRecordUntilVerified(t *testing.T) {
	rs := &rangeServer{}
	f := newSliceFixture(t, serving(rs), false, nil)
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	victim := f.tiles[1]
	file, err := os.OpenFile(f.path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteAt([]byte{f.data[victim.Offset] ^ 0xff}, int64(victim.Offset))
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	rs.ranges = nil
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	if len(rs.ranges) != 0 {
		t.Fatalf("ranges = %v", rs.ranges)
	}
	if _, err := VerifySliceTiles(context.Background(), f.path, f.tiles); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(recordedTiles(t, f.path), victim.ID) {
		t.Fatal("record still names the damaged tile")
	}
}

// A record without its file says nothing about the new one.
func TestFetchSliceRefillsAFileThatIsGone(t *testing.T) {
	rs := &rangeServer{}
	f := newSliceFixture(t, serving(rs), false, nil)
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	rs.ranges = nil
	if err := f.fetch(f.tiles...); err != nil {
		t.Fatal(err)
	}
	if want := rangesOf(f.tiles...); !slices.Equal(rs.ranges, want) {
		t.Fatalf("ranges = %v, want %v", rs.ranges, want)
	}
	assertSlice(t, f, f.tiles...)
}
