package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"lukechampine.com/blake3"
)

func makeEntry(t *testing.T, id string, data []byte, tileSizes []int, source string) catalog.Entry {
	t.Helper()
	sum := sha256.Sum256(data)
	m := manifest.Manifest{
		Schema:  0,
		Tiler:   "qm-tile/0.2.0",
		Model:   manifest.ModelInfo{ID: "test/" + id, Family: "test", Arch: "test", Params: 1, ContextMax: 1024},
		Variant: manifest.VariantInfo{Format: "gguf", Name: "test", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files: []manifest.File{{
			Path:    id + ".gguf",
			Size:    uint64(len(data)),
			SHA256:  hex.EncodeToString(sum[:]),
			Sources: []string{source},
		}},
		License:       manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true},
		ContentLabels: []string{"general"},
	}
	off := 0
	for i, size := range tileSizes {
		if off+size > len(data) {
			t.Fatalf("tile %d size %d exceeds data %d", i, size, len(data))
		}
		h := blake3.Sum256(data[off : off+size])
		m.Tiles = append(m.Tiles, manifest.Tile{
			Role:   fmt.Sprintf("tile%d", i),
			File:   0,
			Offset: uint64(off),
			Length: uint64(size),
			ID:     "tile:" + hex.EncodeToString(h[:]),
		})
		off += size
	}
	if off != len(data) {
		t.Fatalf("tiles cover %d of %d", off, len(data))
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatal(err)
	}
	return catalog.Entry{
		ID:          id,
		Name:        id,
		Family:      "test",
		Variant:     "test",
		Description: "test model",
		License:     "Apache-2.0",
		Source:      "test",
		Trust:       "test",
		Manifest:    m,
	}
}

type rangeServer struct {
	data   []byte
	mu     sync.Mutex
	ranges []string
	bad    bool
}

func (s *rangeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/resolve":
		w.Header().Set("Location", "/file")
		w.WriteHeader(http.StatusFound)
		return
	case "/file":
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		if !strings.HasPrefix(rng, "bytes=") {
			http.Error(w, "missing range", http.StatusBadRequest)
			return
		}
		parts := strings.Split(strings.TrimPrefix(rng, "bytes="), "-")
		start, err1 := strconv.Atoi(parts[0])
		end, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || start < 0 || end >= len(s.data) || start > end {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		s.mu.Lock()
		s.ranges = append(s.ranges, rng)
		s.mu.Unlock()
		body := append([]byte(nil), s.data[start:end+1]...)
		if s.bad && start == 0 {
			body[0] ^= 0xff
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(s.data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body)
		return
	default:
		http.NotFound(w, r)
	}
}

func waitJob(t *testing.T, m *Manager, id string) Job {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if job, ok := m.Job(id); ok {
			if job.Status == StatusDone || job.Status == StatusError {
				return job
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	job, _ := m.Job(id)
	t.Fatalf("download did not finish: %+v", job)
	return Job{}
}

func TestDownloadVerifiedAndResumesFromJournal(t *testing.T) {
	data := make([]byte, 1200)
	for i := range data {
		data[i] = byte(i * 31)
	}
	srv := httptest.NewTLSServer(&rangeServer{data: data})
	defer srv.Close()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	modelsDir := filepath.Join(dir, "models")
	entry := makeEntry(t, "resume-test", data, []int{400, 400, 400}, srv.URL+"/resolve")
	mgr, err := New(Config{
		Entries:   []catalog.Entry{entry},
		Store:     st,
		ModelsDir: modelsDir,
		Transport: srv.Client().Transport,
		AllowHost: func(string) bool { return true },
		Workers:   2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pre-seed tile 0 in the output and journal; the downloader must skip it.
	target := filepath.Join(modelsDir, entry.ID, entry.Manifest.Files[0].Path)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	partial := make([]byte, len(data))
	copy(partial[0:400], data[0:400])
	if err := os.WriteFile(target, partial, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journalPath(target), []byte("# "+digest+"\n0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	job, err := mgr.Start(entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != StatusDownloading && job.Status != StatusDone {
		t.Fatalf("initial job = %+v", job)
	}
	job = waitJob(t, mgr, entry.ID)
	if job.Status != StatusDone || job.Progress != 100 {
		t.Fatalf("final job = %+v", job)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(data) {
		t.Fatal("downloaded file content differs")
	}
	local, ok := st.LocalModel(entry.ID)
	if !ok || local.SHA256 != entry.Manifest.Files[0].SHA256 || local.Size != uint64(len(data)) {
		t.Fatalf("store local model = %+v ok=%v", local, ok)
	}
	if _, err := os.Stat(journalPath(target)); !os.IsNotExist(err) {
		t.Fatalf("journal not removed after completion: %v", err)
	}
	// Tile 0 was already complete and must not have been requested again.
	rs := srv.Config.Handler.(*rangeServer)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.ranges) != 2 {
		t.Fatalf("requested ranges = %v, want only tiles 1 and 2", rs.ranges)
	}
	for _, rng := range rs.ranges {
		if rng == "bytes=0-399" {
			t.Fatalf("already-complete tile 0 was re-requested: %v", rs.ranges)
		}
	}
}

func TestDownloadRejectsCorruptTile(t *testing.T) {
	data := []byte(strings.Repeat("verified-content-", 20))
	srv := httptest.NewTLSServer(&rangeServer{data: data, bad: true})
	defer srv.Close()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entry := makeEntry(t, "corrupt-test", data, []int{len(data)}, srv.URL+"/resolve")
	mgr, err := New(Config{
		Entries:   []catalog.Entry{entry},
		Store:     st,
		ModelsDir: filepath.Join(dir, "models"),
		Transport: srv.Client().Transport,
		AllowHost: func(string) bool { return true },
		Workers:   1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(entry.ID); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, mgr, entry.ID)
	if job.Status != StatusError || !strings.Contains(job.Error, "hash mismatch") {
		t.Fatalf("job = %+v, want hash mismatch error", job)
	}
	if _, ok := st.LocalModel(entry.ID); ok {
		t.Fatal("corrupt model was marked downloaded")
	}
}

func TestDownloadRejectsDisallowedHost(t *testing.T) {
	data := []byte("some data")
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entry := makeEntry(t, "host-test", data, []int{len(data)}, "https://evil.example/file")
	mgr, err := New(Config{
		Entries:   []catalog.Entry{entry},
		Store:     st,
		ModelsDir: filepath.Join(dir, "models"),
		AllowHost: AllowHost,
		Workers:   1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(entry.ID); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, mgr, entry.ID)
	if job.Status != StatusError || !strings.Contains(job.Error, "allowlisted") {
		t.Fatalf("job = %+v, want allowlist rejection", job)
	}
}

func TestAllowHost(t *testing.T) {
	cases := map[string]bool{
		"huggingface.co":      true,
		"HUGGINGFACE.CO":      true,
		"us.aws.cdn.hf.co":    true,
		"hf.co":               false,
		"not-huggingface.co":  false,
		"huggingface.co.evil": false,
		"cdn.hf.co.evil.test": false,
	}
	for host, want := range cases {
		if got := AllowHost(host); got != want {
			t.Errorf("AllowHost(%q) = %v, want %v", host, got, want)
		}
	}
}

type fakeP2P struct {
	peers      []json.RawMessage
	fetchFn    func(ctx context.Context, out, digest string, tiles []manifest.Tile, peers []json.RawMessage, onTile func(string) error, onProgress func(uint64)) error
	mu         sync.Mutex
	downloaded []string
	removed    []string
}

func (f *fakeP2P) DiscoverPeers(ctx context.Context, digest string) []json.RawMessage { return f.peers }
func (f *fakeP2P) FetchTiles(ctx context.Context, out, digest string, tiles []manifest.Tile, peers []json.RawMessage, onTile func(string) error, onProgress func(uint64)) error {
	if f.fetchFn != nil {
		return f.fetchFn(ctx, out, digest, tiles, peers, onTile, onProgress)
	}
	return errors.New("peer unavailable")
}
func (f *fakeP2P) ModelDownloaded(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.downloaded = append(f.downloaded, id)
}

func (f *fakeP2P) ModelRemoved(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, id)
}

// waitDownloaded returns the ModelDownloaded calls once at least one has
// arrived. The manager marks the job done before it notifies P2P, so a test
// that has just seen StatusDone must wait for the callback.
func (f *fakeP2P) waitDownloaded(t *testing.T) []string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		got := append([]string(nil), f.downloaded...)
		f.mu.Unlock()
		if len(got) > 0 || time.Now().After(deadline) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDownloadFallsBackToHTTPSWhenPeersFail(t *testing.T) {
	data := make([]byte, 1800)
	for i := range data {
		data[i] = byte(i*13 + i/900)
	}
	srv := httptest.NewTLSServer(&rangeServer{data: data})
	defer srv.Close()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entry := makeEntry(t, "fallback-test", data, []int{len(data) / 2, len(data) - len(data)/2}, srv.URL+"/resolve")
	p2p := &fakeP2P{peers: []json.RawMessage{json.RawMessage(`{"id":"peer"}`)}}
	mgr, err := New(Config{
		Entries:   []catalog.Entry{entry},
		Store:     st,
		ModelsDir: filepath.Join(dir, "models"),
		Transport: srv.Client().Transport,
		AllowHost: func(string) bool { return true },
		Workers:   2,
		P2P:       p2p,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(entry.ID); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, mgr, entry.ID)
	if job.Status != StatusDone || job.Progress != 100 {
		t.Fatalf("job = %+v", job)
	}
	got, err := os.ReadFile(filepath.Join(mgr.modelsDir, entry.ID, entry.Manifest.Files[0].Path))
	if err != nil || string(got) != string(data) {
		t.Fatalf("fallback download mismatch: err=%v len=%d", err, len(got))
	}
	if downloaded := p2p.waitDownloaded(t); len(downloaded) != 1 || downloaded[0] != entry.ID {
		t.Fatalf("ModelDownloaded callbacks = %v", downloaded)
	}
}

func TestDownloadAcceptsPeerCompletedTiles(t *testing.T) {
	data := make([]byte, 2048)
	for i := range data {
		data[i] = byte(i*7 + i/1024)
	}
	srv := httptest.NewTLSServer(&rangeServer{data: data})
	defer srv.Close()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entry := makeEntry(t, "peer-test", data, []int{1024, 1024}, srv.URL+"/resolve")
	outPath := filepath.Join(dir, "models", entry.ID, entry.Manifest.Files[0].Path)
	p2p := &fakeP2P{
		peers: []json.RawMessage{json.RawMessage(`{"id":"peer"}`)},
		fetchFn: func(ctx context.Context, out, digest string, tiles []manifest.Tile, peers []json.RawMessage, onTile func(string) error, onProgress func(uint64)) error {
			f, err := os.OpenFile(out, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			for _, tile := range tiles {
				if _, err := f.WriteAt(data[tile.Offset:tile.Offset+tile.Length], int64(tile.Offset)); err != nil {
					return err
				}
				if err := onTile(tile.ID); err != nil {
					return err
				}
			}
			onProgress(uint64(len(data)))
			return nil
		},
	}
	mgr, err := New(Config{
		Entries:   []catalog.Entry{entry},
		Store:     st,
		ModelsDir: filepath.Join(dir, "models"),
		Transport: srv.Client().Transport,
		AllowHost: func(string) bool { return true },
		Workers:   1,
		P2P:       p2p,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(entry.ID); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, mgr, entry.ID)
	if job.Status != StatusDone || job.Progress != 100 {
		t.Fatalf("job = %+v", job)
	}
	got, err := os.ReadFile(outPath)
	if err != nil || string(got) != string(data) {
		t.Fatalf("peer download mismatch: err=%v len=%d path=%s", err, len(got), outPath)
	}
}

func TestDownloadSucceedsFromPeersWhenHTTPSUnavailable(t *testing.T) {
	data := make([]byte, 2048)
	for i := range data {
		data[i] = byte(i*17 + i/1024*31 + 3)
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entry := makeEntry(t, "peer-only", data, []int{1024, 1024}, "https://blocked.example/peer-only.gguf")
	var allowCalls int
	var allowMu sync.Mutex
	p2p := &fakeP2P{
		peers: []json.RawMessage{json.RawMessage(`{"id":"peer"}`)},
		fetchFn: func(ctx context.Context, out, digest string, tiles []manifest.Tile, peers []json.RawMessage, onTile func(string) error, onProgress func(uint64)) error {
			select {
			case <-time.After(150 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			f, err := os.OpenFile(out, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			for _, tile := range tiles {
				if _, err := f.WriteAt(data[tile.Offset:tile.Offset+tile.Length], int64(tile.Offset)); err != nil {
					return err
				}
				if err := onTile(tile.ID); err != nil {
					return err
				}
			}
			onProgress(uint64(len(data)))
			return nil
		},
	}
	mgr, err := New(Config{
		Entries:   []catalog.Entry{entry},
		Store:     st,
		ModelsDir: filepath.Join(dir, "models"),
		AllowHost: func(string) bool {
			allowMu.Lock()
			allowCalls++
			allowMu.Unlock()
			return false
		},
		Workers: 2,
		P2P:     p2p,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(entry.ID); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, mgr, entry.ID)
	if job.Status != StatusDone || job.Progress != 100 {
		t.Fatalf("job = %+v, want done from peers despite HTTPS failure", job)
	}
	got, err := os.ReadFile(filepath.Join(mgr.modelsDir, entry.ID, entry.Manifest.Files[0].Path))
	if err != nil || string(got) != string(data) {
		t.Fatalf("peer-only content mismatch: err=%v len=%d", err, len(got))
	}
	if downloaded := p2p.waitDownloaded(t); len(downloaded) != 1 || downloaded[0] != entry.ID {
		t.Fatalf("ModelDownloaded = %v", downloaded)
	}
	allowMu.Lock()
	calls := allowCalls
	allowMu.Unlock()
	if calls == 0 {
		t.Fatal("HTTPS was never attempted; test did not exercise the fallback ordering")
	}
}

type multiRangeServer struct {
	files map[string][]byte
	mu    sync.Mutex
	reqs  map[string][]string
}

func (s *multiRangeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	data, ok := s.files[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return
	}
	rng := r.Header.Get("Range")
	if !strings.HasPrefix(rng, "bytes=") {
		http.Error(w, "missing range", http.StatusBadRequest)
		return
	}
	parts := strings.Split(strings.TrimPrefix(rng, "bytes="), "-")
	start, err1 := strconv.Atoi(parts[0])
	end, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || start < 0 || end >= len(data) || start > end {
		http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	s.mu.Lock()
	if s.reqs == nil {
		s.reqs = map[string][]string{}
	}
	s.reqs[name] = append(s.reqs[name], rng)
	s.mu.Unlock()
	body := data[start : end+1]
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(body)
}

func makeMultiEntry(t *testing.T, id string, files [][]byte, tileSizes [][]int, sourceBase string) catalog.Entry {
	t.Helper()
	m := manifest.Manifest{
		Schema:        0,
		Tiler:         "qm-tile/0.2.0",
		Model:         manifest.ModelInfo{ID: "test/" + id, Family: "test", Arch: "test", Params: 1, ContextMax: 1024},
		Variant:       manifest.VariantInfo{Format: "gguf", Name: "test", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		License:       manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true},
		ContentLabels: []string{"general"},
	}
	for fi, data := range files {
		sum := sha256.Sum256(data)
		path := fmt.Sprintf("part-%d.gguf", fi)
		m.Files = append(m.Files, manifest.File{
			Path: path, Size: uint64(len(data)), SHA256: hex.EncodeToString(sum[:]),
			Sources: []string{sourceBase + "/" + path},
		})
		off := 0
		for ti, size := range tileSizes[fi] {
			if off+size > len(data) {
				t.Fatalf("file %d tile %d out of bounds", fi, ti)
			}
			h := blake3.Sum256(data[off : off+size])
			m.Tiles = append(m.Tiles, manifest.Tile{
				Role: fmt.Sprintf("file%d/tile%d", fi, ti), File: fi,
				Offset: uint64(off), Length: uint64(size), ID: "tile:" + hex.EncodeToString(h[:]),
			})
			off += size
		}
		if off != len(data) {
			t.Fatalf("file %d tiles cover %d of %d", fi, off, len(data))
		}
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatal(err)
	}
	return catalog.Entry{
		ID: id, Name: id, Family: "test", Variant: "test", Description: "multi-file test",
		License: "Apache-2.0", Source: "test", Trust: "test", Manifest: m,
	}
}

func TestDownloadMultiFileModel(t *testing.T) {
	d0 := make([]byte, 1200)
	d1 := make([]byte, 2300)
	for i := range d0 {
		d0[i] = byte(i*7 + 1)
	}
	for i := range d1 {
		d1[i] = byte(i*11 + 9)
	}
	srv := httptest.NewTLSServer(&multiRangeServer{files: map[string][]byte{"part-0.gguf": d0, "part-1.gguf": d1}})
	defer srv.Close()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entry := makeMultiEntry(t, "multi-test", [][]byte{d0, d1}, [][]int{{400, 800}, {1000, 1300}}, srv.URL)
	modelsDir := filepath.Join(dir, "models")
	mgr, err := New(Config{
		Entries:   []catalog.Entry{entry},
		Store:     st,
		ModelsDir: modelsDir,
		Transport: srv.Client().Transport,
		AllowHost: func(string) bool { return true },
		Workers:   2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(entry.ID); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, mgr, entry.ID)
	if job.Status != StatusDone || job.Progress != 100 || job.TotalBytes != uint64(len(d0)+len(d1)) || job.BytesDone != job.TotalBytes {
		t.Fatalf("multi-file job = %+v", job)
	}
	for fi, want := range [][]byte{d0, d1} {
		got, err := os.ReadFile(filepath.Join(modelsDir, entry.ID, fmt.Sprintf("part-%d.gguf", fi)))
		if err != nil || string(got) != string(want) {
			t.Fatalf("file %d mismatch: err=%v len=%d", fi, err, len(got))
		}
	}
	local, ok := st.LocalModel(entry.ID)
	if !ok || len(local.Files) != 2 || local.Size != uint64(len(d0)+len(d1)) || local.Path != filepath.Join(modelsDir, entry.ID, "part-0.gguf") {
		t.Fatalf("local model = %+v ok=%v", local, ok)
	}
	for fi, lf := range local.Files {
		if lf.Path != filepath.Join(modelsDir, entry.ID, fmt.Sprintf("part-%d.gguf", fi)) || lf.SHA256 != entry.Manifest.Files[fi].SHA256 {
			t.Fatalf("local file %d = %+v", fi, lf)
		}
		if _, err := os.Stat(journalPath(lf.Path)); !os.IsNotExist(err) {
			t.Fatalf("journal %d not removed: %v", fi, err)
		}
	}
}

func TestDownloadMultiFileResumesSkippingVerifiedFile(t *testing.T) {
	d0 := make([]byte, 1200)
	d1 := make([]byte, 2300)
	for i := range d0 {
		d0[i] = byte(i*13 + 5)
	}
	for i := range d1 {
		d1[i] = byte(i*17 + 3)
	}
	handler := &multiRangeServer{files: map[string][]byte{"part-0.gguf": d0, "part-1.gguf": d1}}
	srv := httptest.NewTLSServer(handler)
	defer srv.Close()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entry := makeMultiEntry(t, "multi-resume", [][]byte{d0, d1}, [][]int{{400, 800}, {1000, 1300}}, srv.URL)
	modelDir := filepath.Join(dir, "models", entry.ID)
	if err := os.MkdirAll(modelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// File 0 is already complete; file 1 has tile 0 done and journaled.
	if err := os.WriteFile(filepath.Join(modelDir, "part-0.gguf"), d0, 0o600); err != nil {
		t.Fatal(err)
	}
	partial := make([]byte, len(d1))
	copy(partial[:1000], d1[:1000])
	if err := os.WriteFile(filepath.Join(modelDir, "part-1.gguf"), partial, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journalPath(filepath.Join(modelDir, "part-1.gguf")), []byte("# "+digest+"\n0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := New(Config{
		Entries:   []catalog.Entry{entry},
		Store:     st,
		ModelsDir: filepath.Join(dir, "models"),
		Transport: srv.Client().Transport,
		AllowHost: func(string) bool { return true },
		Workers:   2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(entry.ID); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, mgr, entry.ID)
	if job.Status != StatusDone || job.Progress != 100 {
		t.Fatalf("resume job = %+v", job)
	}
	handler.mu.Lock()
	defer handler.mu.Unlock()
	if len(handler.reqs["part-0.gguf"]) != 0 {
		t.Fatalf("verified file 0 was re-fetched: %v", handler.reqs["part-0.gguf"])
	}
	if reqs := handler.reqs["part-1.gguf"]; len(reqs) != 1 || reqs[0] != "bytes=1000-2299" {
		t.Fatalf("file 1 ranges = %v, want only remaining tile", reqs)
	}
}

// expiringServer answers the first range request for one file with 403, as
// the upstream CDN does when a signed URL expires, then serves normally.
type expiringServer struct {
	*multiRangeServer
	expire  string
	expired sync.Once
	hit     bool
}

func (s *expiringServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.TrimPrefix(r.URL.Path, "/") == s.expire {
		forbid := false
		s.expired.Do(func() { forbid = true })
		if forbid {
			s.mu.Lock()
			s.hit = true
			s.mu.Unlock()
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
	}
	s.multiRangeServer.ServeHTTP(w, r)
}

func TestDownloadMultiFileReResolvesCurrentFileOn403(t *testing.T) {
	d0 := make([]byte, 1200)
	d1 := make([]byte, 2300)
	for i := range d0 {
		d0[i] = byte(i*19 + 2)
	}
	for i := range d1 {
		d1[i] = byte(i*23 + 7)
	}
	handler := &expiringServer{
		multiRangeServer: &multiRangeServer{files: map[string][]byte{"part-0.gguf": d0, "part-1.gguf": d1}},
		expire:           "part-1.gguf",
	}
	srv := httptest.NewTLSServer(handler)
	defer srv.Close()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entry := makeMultiEntry(t, "multi-reresolve", [][]byte{d0, d1}, [][]int{{400, 800}, {1000, 1300}}, srv.URL)
	modelsDir := filepath.Join(dir, "models")
	mgr, err := New(Config{
		Entries:   []catalog.Entry{entry},
		Store:     st,
		ModelsDir: modelsDir,
		Transport: srv.Client().Transport,
		AllowHost: func(string) bool { return true },
		Workers:   1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(entry.ID); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, mgr, entry.ID)
	handler.mu.Lock()
	hit := handler.hit
	part0 := append([]string(nil), handler.reqs["part-0.gguf"]...)
	handler.mu.Unlock()
	if !hit {
		t.Fatal("403 was never served; test did not exercise re-resolve")
	}
	if job.Status != StatusDone || job.Progress != 100 {
		t.Fatalf("job = %+v, want done after re-resolving file 1", job)
	}
	for _, rng := range part0 {
		if rng == "bytes=0-999" || rng == "bytes=1000-2299" {
			t.Fatalf("file 1 tile range %s was requested from file 0's URL: %v", rng, part0)
		}
	}
	got, err := os.ReadFile(filepath.Join(modelsDir, entry.ID, "part-1.gguf"))
	if err != nil || string(got) != string(d1) {
		t.Fatalf("file 1 mismatch: err=%v len=%d", err, len(got))
	}
}
