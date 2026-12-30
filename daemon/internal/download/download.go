// Package download implements the MVP verified HTTPS range downloader.
// It resolves redirects only through allowlisted HTTPS hosts, verifies each
// tile against its BLAKE3 tile id before writing it into the sparse output
// file, journals completed tiles for resume, and verifies the whole-file
// SHA-256 before marking a model as downloaded.
package download

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"lukechampine.com/blake3"
	"lukechampine.com/blake3/bao"
)

var (
	// ErrSourceNotAllowed and ErrSourceNotHTTPS are permanent refusals for
	// the configured manifest sources; retrying cannot help.
	ErrSourceNotAllowed = errors.New("not allowlisted")
	ErrSourceNotHTTPS   = errors.New("not https")
)

const (
	StatusDownloading = "downloading"
	StatusPaused      = "paused"
	StatusDone        = "done"
	StatusError       = "error"
)

type Job struct {
	ModelID    string  `json:"modelId"`
	Status     string  `json:"status"`
	Progress   float64 `json:"progress"`
	BytesDone  uint64  `json:"bytesDone"`
	TotalBytes uint64  `json:"totalBytes"`
	SpeedMbps  float64 `json:"speedMbps"`
	PeerShare  int     `json:"peerShare"`
	Error      string  `json:"error,omitempty"`
}

type jobState struct {
	job    Job
	cancel context.CancelFunc
	done   chan struct{}
}

// P2P is the optional peer-transfer backend supplied by the transfer sidecar.
type P2P interface {
	DiscoverPeers(ctx context.Context, manDigest string) []json.RawMessage
	FetchTiles(
		ctx context.Context,
		out, manDigest string,
		tiles []manifest.Tile,
		peers []json.RawMessage,
		onTile func(string) error,
		onProgress func(uint64),
	) error
	ModelDownloaded(modelID string)
	ModelRemoved(modelID string)
}

const (
	defaultHTTPSWorkers = 8
	resolveTTL          = time.Hour
)

type Config struct {
	Entries   []catalog.Entry
	Store     *store.Store
	ModelsDir string
	Transport http.RoundTripper
	AllowHost func(string) bool
	Workers   int
	P2P       P2P
	// Activity is the optional metadata-only local activity log.
	Activity *activity.Log
	// RateLimit returns the current cap in bytes/s on fetching slices for
	// Shared mode (0 = unlimited). The user's own downloads have none.
	RateLimit func() uint64
	// Wait sleeps for the rate limiter; optional test hook (nil uses a
	// context-aware timer).
	Wait func(context.Context, time.Duration) error
	// Now is an optional test hook; production uses time.Now.
	Now func() time.Time
	// MirrorBase is the project mirror (e.g. https://mirror.quiltmesh.com).
	// When set, every file is tried first at <MirrorBase>/m/<sha256>, then at
	// its manifest sources. The bytes are verified against the manifest hash
	// either way, so the mirror cannot substitute content.
	MirrorBase string
}

type Manager struct {
	entries      map[string]catalog.Entry
	store        *store.Store
	modelsDir    string
	allowHost    func(string) bool
	mirrorBase   string
	workers      int
	p2p          P2P
	now          func() time.Time
	resolveHTTP  *http.Client
	clientMu     sync.Mutex // guards downloadHTTP and clientNum
	downloadHTTP *http.Client
	clientNum    int
	activity     *activity.Log
	rateLimit    func() uint64
	wait         func(context.Context, time.Duration) error
	rateMu       sync.Mutex
	rateBytes    uint64
	rateStart    time.Time
	rateBps      uint64

	quietLimit, slowWindow time.Duration

	mu   sync.Mutex
	jobs map[string]*jobState
}

// AllowHost is the SPEC §5 source allowlist for the built-in preview
// catalogue (upstream Hugging Face and its CDN hosts). Project mirror hosts
// are added through the signed index list later.
func AllowHost(host string) bool {
	host = strings.ToLower(host)
	return host == "huggingface.co" || (strings.HasSuffix(host, ".hf.co") && len(host) > len(".hf.co"))
}

func New(cfg Config) (*Manager, error) {
	if cfg.Store == nil {
		return nil, errors.New("download: missing store")
	}
	if cfg.ModelsDir == "" {
		return nil, errors.New("download: missing models dir")
	}
	if err := os.MkdirAll(cfg.ModelsDir, 0o700); err != nil {
		return nil, err
	}
	allow := cfg.AllowHost
	if allow == nil {
		allow = AllowHost
	}
	mirrorBase := strings.TrimRight(strings.TrimSpace(cfg.MirrorBase), "/")
	if mirrorBase != "" {
		mu, err := url.Parse(mirrorBase)
		if err != nil || mu.Scheme != "https" || mu.Hostname() == "" || mu.RawQuery != "" || mu.Fragment != "" {
			return nil, fmt.Errorf("download: mirror base must be an https URL, got %q", cfg.MirrorBase)
		}
		mirrorHost := strings.ToLower(mu.Hostname())
		base := allow
		allow = func(h string) bool { return strings.EqualFold(h, mirrorHost) || base(h) }
	}
	transport := cfg.Transport
	if transport == nil {
		tr, ok := http.DefaultTransport.(*http.Transport)
		if ok {
			cl := tr.Clone()
			cl.ResponseHeaderTimeout = 30 * time.Second
			cl.TLSHandshakeTimeout = 10 * time.Second
			cl.MaxIdleConnsPerHost = 16
			transport = cl
		} else {
			transport = http.DefaultTransport
		}
	}
	workers := cfg.Workers
	if workers <= 0 {
		workers = defaultHTTPSWorkers
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	wait := cfg.Wait
	if wait == nil {
		wait = func(ctx context.Context, d time.Duration) error {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	entries := make(map[string]catalog.Entry, len(cfg.Entries))
	for _, e := range cfg.Entries {
		entries[e.ID] = e
	}
	return &Manager{
		entries:    entries,
		store:      cfg.Store,
		modelsDir:  cfg.ModelsDir,
		allowHost:  allow,
		mirrorBase: mirrorBase,
		workers:    workers,
		p2p:        cfg.P2P,
		now:        now,
		activity:   cfg.Activity,
		rateLimit:  cfg.RateLimit,
		wait:       wait,
		resolveHTTP: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		downloadHTTP: &http.Client{
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if req.URL.Scheme != "https" || !allow(req.URL.Hostname()) {
					return fmt.Errorf("redirect to disallowed host %q", req.URL.Host)
				}
				return nil
			},
		},
		quietLimit: quietLimit,
		slowWindow: slowWindow,
		jobs:       map[string]*jobState{},
	}, nil
}

func (m *Manager) entry(id string) (catalog.Entry, bool) {
	e, ok := m.entries[id]
	return e, ok
}

// Job returns a snapshot of a download job.
func (m *Manager) Job(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	js, ok := m.jobs[id]
	if !ok {
		return Job{}, false
	}
	return js.job, true
}

func (m *Manager) Jobs() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, 0, len(m.jobs))
	for _, js := range m.jobs {
		out = append(out, js.job)
	}
	return out
}

func manifestTotalSize(m *manifest.Manifest) uint64 {
	var total uint64
	for _, f := range m.Files {
		total += f.Size
	}
	return total
}

func (m *Manager) targetPaths(id string, e catalog.Entry) ([]string, error) {
	if len(e.Manifest.Files) == 0 {
		return nil, errors.New("manifest has no files")
	}
	out := make([]string, len(e.Manifest.Files))
	for i, f := range e.Manifest.Files {
		if err := manifest.ValidateFileName(f.Path); err != nil {
			return nil, err
		}
		out[i] = filepath.Join(m.modelsDir, id, f.Path)
	}
	return out, nil
}

func localModelPresent(lm store.LocalModel) bool {
	if len(lm.Files) > 0 {
		for _, f := range lm.Files {
			if _, err := os.Stat(f.Path); err != nil {
				return false
			}
		}
		return true
	}
	if lm.Path == "" {
		return false
	}
	_, err := os.Stat(lm.Path)
	return err == nil
}

func tilesForFile(all []manifest.Tile, fi int) []manifest.Tile {
	var out []manifest.Tile
	for _, t := range all {
		if t.File == fi {
			out = append(out, t)
		}
	}
	return out
}

// Start begins or resumes a download, or returns a completed job if the model
// is already present.
func (m *Manager) Start(id string) (Job, error) {
	e, ok := m.entry(id)
	if !ok {
		return Job{}, fmt.Errorf("unknown model %q", id)
	}
	if err := manifest.Validate(&e.Manifest); err != nil {
		return Job{}, fmt.Errorf("invalid manifest: %w", err)
	}
	if local, ok := m.store.LocalModel(id); ok && localModelPresent(local) {
		job := Job{ModelID: id, Status: StatusDone, Progress: 100, BytesDone: local.Size, TotalBytes: local.Size}
		m.mu.Lock()
		existing := m.jobs[id]
		if existing == nil {
			m.jobs[id] = &jobState{job: job}
		} else {
			existing.job = job
		}
		m.mu.Unlock()
		return job, nil
	}
	m.mu.Lock()
	if js, ok := m.jobs[id]; ok {
		switch js.job.Status {
		case StatusDownloading:
			job := js.job
			m.mu.Unlock()
			return job, nil
		case StatusPaused:
			if js.done != nil {
				done := js.done
				m.mu.Unlock()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
				}
				m.mu.Lock()
				js, ok = m.jobs[id]
				if !ok {
					m.mu.Unlock()
					return m.Start(id)
				}
			}
		}
	}
	if js, ok := m.jobs[id]; ok && js.job.Status == StatusDownloading {
		job := js.job
		m.mu.Unlock()
		return job, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	js, ok := m.jobs[id]
	if !ok {
		js = &jobState{job: Job{ModelID: id, Status: StatusDownloading, TotalBytes: manifestTotalSize(&e.Manifest)}}
		m.jobs[id] = js
	} else {
		js.job.Status = StatusDownloading
		js.job.Error = ""
		js.job.SpeedMbps = 0
	}
	js.cancel = cancel
	js.done = make(chan struct{})
	job := js.job
	done := js.done
	m.mu.Unlock()

	go func() {
		defer close(done)
		m.run(ctx, e, js)
	}()
	return job, nil
}

// Pause cancels active transfer goroutines and waits for them to stop,
// preserving the completed-tile journal for a later resume.
func (m *Manager) Pause(id string) (Job, error) {
	m.mu.Lock()
	js, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return Job{}, fmt.Errorf("no download for %q", id)
	}
	if js.job.Status != StatusDownloading {
		job := js.job
		m.mu.Unlock()
		return job, nil
	}
	cancel, done := js.cancel, js.done
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	js, ok = m.jobs[id]
	if !ok {
		return Job{}, fmt.Errorf("download disappeared")
	}
	if js.job.Status == StatusDownloading {
		js.job.Status = StatusPaused
		js.job.SpeedMbps = 0
	}
	return js.job, nil
}

// Cancel stops a download and removes its partial files.
func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	js, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return nil
	}
	cancel, done := js.cancel, js.done
	if cancel != nil {
		cancel()
	}
	m.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	m.mu.Lock()
	delete(m.jobs, id)
	m.mu.Unlock()
	if _, ok := m.store.LocalModel(id); ok {
		return nil
	}
	return os.RemoveAll(filepath.Join(m.modelsDir, id))
}

// RemoveLocal cancels any download and deletes the local model files.
// HasFiles reports whether any of the model's files are on disk, finished or
// not. Unlike Job, it also sees a download left over from an earlier run.
func (m *Manager) HasFiles(id string) bool {
	if _, ok := m.entry(id); !ok {
		return false
	}
	files, err := os.ReadDir(filepath.Join(m.modelsDir, id))
	return err == nil && len(files) > 0
}

func (m *Manager) RemoveLocal(id string) error {
	if m.p2p != nil {
		m.p2p.ModelRemoved(id)
	}
	_ = m.Cancel(id)
	if err := m.store.RemoveLocal(id); err != nil {
		return err
	}
	if e, ok := m.entry(id); ok {
		if digest, err := manifest.Digest(&e.Manifest); err == nil {
			m.recordActivity(activity.Event{Kind: "download", Outcome: "removed", Manifest: digest})
		}
	}
	return os.RemoveAll(filepath.Join(m.modelsDir, id))
}

func (m *Manager) updateJob(id string, fn func(*Job)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if js, ok := m.jobs[id]; ok {
		fn(&js.job)
	}
}

func (m *Manager) setError(id string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if js, ok := m.jobs[id]; ok {
		js.job.Status = StatusError
		js.job.Error = err.Error()
		js.job.SpeedMbps = 0
	}
}

// sourcesFor lists where to fetch f: the project mirror first (by content
// hash) when configured, then the manifest's own sources.
func (m *Manager) sourcesFor(f manifest.File) []string {
	if m.mirrorBase == "" || !isSHA256Hex(f.SHA256) {
		return f.Sources
	}
	first := m.mirrorBase + "/m/" + f.SHA256
	out := []string{first}
	for _, src := range f.Sources {
		if src != first {
			out = append(out, src)
		}
	}
	return out
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (m *Manager) resolve(ctx context.Context, sources []string) (string, error) {
	var lastErr error
	for _, source := range sources {
		cur := source
		for hop := 0; hop < 6; hop++ {
			u, err := url.Parse(cur)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" {
				lastErr = fmt.Errorf("refusing source %q: %w", cur, ErrSourceNotHTTPS)
				break
			}
			if !m.allowHost(u.Hostname()) {
				lastErr = fmt.Errorf("refusing source host %q: %w", u.Hostname(), ErrSourceNotAllowed)
				break
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodHead, cur, nil)
			if err != nil {
				lastErr = err
				break
			}
			resp, err := m.resolveHTTP.Do(req)
			if err != nil {
				lastErr = err
				break
			}
			resp.Body.Close()
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				loc := resp.Header.Get("Location")
				if loc == "" {
					lastErr = errors.New("redirect without Location")
					break
				}
				next, err := u.Parse(loc)
				if err != nil {
					lastErr = err
					break
				}
				cur = next.String()
				continue
			}
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
				return cur, nil
			}
			lastErr = fmt.Errorf("HEAD %s: %s", u.Hostname(), resp.Status)
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no usable HTTPS source")
	}
	return "", lastErr
}

func verifyFileSHA256(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 1<<20)); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fmt.Errorf("whole-file SHA-256 mismatch: got %s, want %s", got, want)
	}
	return nil
}

func journalPath(target string) string { return target + ".have" }

// journalFlushEvery batches resume-journal records with the model-file sync.
// SPEC §7 permits 1-2 s batching: an index is written to .have only after
// flushJournal has synced the model file first.
const journalFlushEvery = time.Second

func removeStaleTileParts(dir string) {
	stale, _ := filepath.Glob(filepath.Join(dir, ".tile-*.part"))
	for _, p := range stale {
		_ = os.Remove(p)
	}
}

func loadJournal(path, digest string, tileCount int) map[int]bool {
	done := map[int]bool{}
	f, err := os.Open(path)
	if err != nil {
		return done
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() || strings.TrimSpace(sc.Text()) != "# "+digest {
		return map[int]bool{}
	}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		i, err := strconv.Atoi(line)
		if err == nil && i >= 0 && i < tileCount {
			done[i] = true
		}
	}
	return done
}

// queueJournal records idx for the next journal flush. The model file is
// synced before any index reaches .have, so a crash can lose at most one
// batch of progress (which is then fetched again), never record bytes that
// are not durable.
func (rs *runState) queueJournal(idx int) error {
	rs.journalMu.Lock()
	rs.journalPending = append(rs.journalPending, idx)
	due := rs.journalFlushedAt.IsZero() || time.Since(rs.journalFlushedAt) >= journalFlushEvery
	rs.journalMu.Unlock()
	if !due {
		return nil
	}
	return rs.flushJournal()
}

// flushJournal syncs the model file, then writes and syncs every pending
// index. It is safe to call concurrently with tile completions; journalMu
// serializes the file and journal writes.
func (rs *runState) flushJournal() error {
	rs.journalMu.Lock()
	defer rs.journalMu.Unlock()
	if len(rs.journalPending) == 0 {
		return nil
	}
	if err := rs.file.Sync(); err != nil {
		return err
	}
	for _, idx := range rs.journalPending {
		if _, err := fmt.Fprintf(rs.journal, "%d\n", idx); err != nil {
			return err
		}
	}
	if err := rs.journal.Sync(); err != nil {
		return err
	}
	rs.journalPending = rs.journalPending[:0]
	rs.journalFlushedAt = time.Now()
	return nil
}

func openJournal(path, digest string, existing map[int]bool) (*os.File, error) {
	if len(existing) == 0 {
		// Start a fresh journal if the file is missing or had a stale digest.
		_ = os.Remove(path)
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		if _, err := fmt.Fprintf(f, "# %s\n", digest); err != nil {
			f.Close()
			return nil, err
		}
		for i := range existing {
			if _, err := fmt.Fprintf(f, "%d\n", i); err != nil {
				f.Close()
				return nil, err
			}
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// pieceSharingP2P is implemented by the transfer service to fetch a parity
// subset of 256 KiB pieces from peers and to retrieve Bao outboard proofs so
// HTTPS range workers can verify complementary pieces against the tile id.
type pieceSharingP2P interface {
	FetchTilesShared(ctx context.Context, out, manDigest string, tiles []manifest.Tile, peers []json.RawMessage, tileParity map[string]uint8, onTile func(string) error, onProgress func(uint64)) error
	TileOutboard(ctx context.Context, tileID string, peers []json.RawMessage) ([]byte, error)
}

const sidecarPieceBytes = 256 << 10
const baoGroup = 4 // 16 KiB chunk groups used by the sidecar

type downloadPiece struct {
	index  int
	offset uint64
	length uint64
}

type sharedTileState struct {
	idx       int
	tile      manifest.Tile
	root      [32]byte
	outboard  []byte
	oddPieces []downloadPiece // fetched over HTTPS; even pieces come from peers
	peerBytes uint64          // bytes supplied by peers (even pieces)
	oddDone   atomic.Int32
	peerDone  bool
	completed bool
}

type sharedTilesCoordinator struct {
	m     *Manager
	rs    *runState
	mu    sync.Mutex
	byID  map[string]*sharedTileState
	byIdx map[int]*sharedTileState
}

func (c *sharedTilesCoordinator) completeIfReady(st *sharedTileState) error {
	c.mu.Lock()
	if st.completed || !st.peerDone || int(st.oddDone.Load()) < len(st.oddPieces) {
		c.mu.Unlock()
		return nil
	}
	st.completed = true
	c.mu.Unlock()
	return c.rs.markSharedTileCompleted(st.idx, st.tile, st.peerBytes)
}

func (c *sharedTilesCoordinator) peerTileDone(tileID string) error {
	c.mu.Lock()
	st := c.byID[tileID]
	if st != nil {
		st.peerDone = true
	}
	c.mu.Unlock()
	if st == nil {
		return nil
	}
	return c.completeIfReady(st)
}

func (c *sharedTilesCoordinator) httpsPieceDone(st *sharedTileState) error {
	st.oddDone.Add(1)
	return c.completeIfReady(st)
}

func tilePieces(length uint64) []downloadPiece {
	if length == 0 {
		return nil
	}
	out := make([]downloadPiece, 0, (length+sidecarPieceBytes-1)/sidecarPieceBytes)
	for off, idx := uint64(0), 0; off < length; idx++ {
		n := uint64(sidecarPieceBytes)
		if length-off < n {
			n = length - off
		}
		out = append(out, downloadPiece{index: idx, offset: off, length: n})
		off += n
	}
	return out
}

func decodeTileRoot(id string) ([32]byte, error) {
	var root [32]byte
	hexID := strings.TrimPrefix(id, "tile:")
	if hexID == id || len(hexID) != 64 {
		return root, fmt.Errorf("bad tile id %q", id)
	}
	raw, err := hex.DecodeString(hexID)
	if err != nil || len(raw) != len(root) {
		return root, fmt.Errorf("bad tile id %q", id)
	}
	copy(root[:], raw)
	return root, nil
}

func (m *Manager) prepareSharedTiles(ctx context.Context, rs *runState, p pieceSharingP2P, missing []int, peers []json.RawMessage) *sharedTilesCoordinator {
	var candidates []int
	for _, idx := range missing {
		if len(tilePieces(rs.tiles[idx].Length)) >= 2 {
			candidates = append(candidates, idx)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	type result struct {
		idx int
		ob  []byte
	}
	results := make(chan result, len(candidates))
	jobs := make(chan int)
	workers := m.workers
	if workers > len(candidates) {
		workers = len(candidates)
	}
	if workers > 4 {
		workers = 4
	}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
				ob, err := p.TileOutboard(tctx, rs.tiles[idx].ID, peers)
				cancel()
				if err != nil || len(ob) < 8 || binary.LittleEndian.Uint64(ob[:8]) != rs.tiles[idx].Length {
					continue
				}
				select {
				case results <- result{idx: idx, ob: ob}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, idx := range candidates {
			select {
			case jobs <- idx:
			case <-ctx.Done():
				return
			}
		}
	}()
	wg.Wait()
	close(results)
	coord := &sharedTilesCoordinator{
		m:     m,
		rs:    rs,
		byID:  map[string]*sharedTileState{},
		byIdx: map[int]*sharedTileState{},
	}
	for res := range results {
		tile := rs.tiles[res.idx]
		root, err := decodeTileRoot(tile.ID)
		if err != nil {
			continue
		}
		pieces := tilePieces(tile.Length)
		st := &sharedTileState{idx: res.idx, tile: tile, root: root, outboard: res.ob}
		for _, piece := range pieces {
			if piece.index%2 == 0 {
				st.peerBytes += piece.length
			} else {
				st.oddPieces = append(st.oddPieces, piece)
			}
		}
		if len(st.oddPieces) == 0 {
			continue
		}
		coord.byID[tile.ID] = st
		coord.byIdx[res.idx] = st
	}
	if len(coord.byIdx) == 0 {
		return nil
	}
	return coord
}

type runState struct {
	file      *os.File
	journal   *os.File
	fileIdx   int
	target    string
	tiles     []manifest.Tile
	journalMu sync.Mutex
	// journalPending holds verified tile indices whose model-file bytes are
	// written but not yet synced and journaled; guarded by journalMu.
	journalPending   []int
	journalFlushedAt time.Time // guarded by journalMu
	completedMu      sync.Mutex
	completed        map[int]bool
	completedByte    atomic.Int64
	inflightByte     atomic.Int64
	p2pVerified      atomic.Int64
	p2pCompleted     atomic.Int64
	totalBytes       uint64
	baseBytes        uint64
	basePeer         int64
	cdnMu            sync.Mutex
	cdnURL           string
	cdnResolvedAt    time.Time
	source           string // the source in use, if not the first
	resolveMu        sync.Mutex
	comparedAt       time.Time     // guarded by resolveMu
	compareWait      time.Duration // guarded by resolveMu
	received         atomic.Int64  // bytes read from HTTPS, wasted ones included
	pace             totalPace
	entry            catalog.Entry
	modelID          string
	modelDir         string
	donated          bool // a slice for Shared mode, held to the rate limit
}

func (r *runState) validURL(now time.Time) (string, bool) {
	r.cdnMu.Lock()
	defer r.cdnMu.Unlock()
	if r.cdnURL == "" || r.cdnResolvedAt.IsZero() {
		return "", false
	}
	if !now.Before(r.cdnResolvedAt.Add(resolveTTL)) {
		return "", false
	}
	return r.cdnURL, true
}

func (r *runState) setURL(u string, at time.Time) {
	r.cdnMu.Lock()
	defer r.cdnMu.Unlock()
	r.cdnURL = u
	r.cdnResolvedAt = at
}

// resolveURL resolves the HTTPS source lazily and refreshes it hourly, as
// signed CDN URLs last about an hour (06 #21). Peers can complete a download
// without HTTPS ever resolving; concurrent HTTPS workers share one attempt.
func (r *runState) resolveURL(ctx context.Context, m *Manager) (string, error) {
	if u, ok := r.validURL(m.now()); ok {
		return u, nil
	}
	r.resolveMu.Lock()
	defer r.resolveMu.Unlock()
	if u, ok := r.validURL(m.now()); ok {
		return u, nil
	}
	u, err := m.resolve(ctx, r.sources(m))
	if err != nil {
		return "", err
	}
	r.setURL(u, m.now())
	return u, nil
}

func (r *runState) allCompleted(n int) bool {
	r.completedMu.Lock()
	defer r.completedMu.Unlock()
	return len(r.completed) >= n
}

func (m *Manager) run(ctx context.Context, e catalog.Entry, js *jobState) {
	modelID := e.ID
	modelDir := filepath.Join(m.modelsDir, modelID)
	if err := os.MkdirAll(modelDir, 0o700); err != nil {
		m.setError(modelID, err)
		return
	}
	// Tile scratch files from a run that was killed (not cancelled) are
	// never resumed: completed tiles are journaled into the target file.
	// Only one run per model exists at a time, so any left here are stale.
	removeStaleTileParts(modelDir)
	totalBytes := manifestTotalSize(&e.Manifest)
	targets, err := m.targetPaths(modelID, e)
	if err != nil {
		m.setError(modelID, err)
		return
	}
	digest, err := manifest.Digest(&e.Manifest)
	if err != nil {
		m.setError(modelID, err)
		return
	}
	startedAt := m.now()
	m.recordActivity(activity.Event{
		Kind:     "download",
		Outcome:  "started",
		Manifest: digest,
		Bytes:    totalBytes,
		Tiles:    uint64(len(e.Manifest.Tiles)),
	})
	var fileRuns []*runState
	closeAll := func() {
		for _, rs := range fileRuns {
			// Persist verified-but-unjournaled tiles before the handles go
			// away, so a paused or failed download resumes where it stopped.
			_ = rs.flushJournal()
			_ = rs.file.Close()
			_ = rs.journal.Close()
		}
	}
	fail := func(err error) {
		closeAll()
		if ctx.Err() == nil {
			m.setError(modelID, err)
			m.recordActivity(activity.Event{
				Kind:       "download",
				Outcome:    "failed",
				Reason:     "download_error",
				Manifest:   digest,
				Bytes:      totalBytes,
				Tiles:      uint64(len(e.Manifest.Tiles)),
				DurationMs: m.now().Sub(startedAt).Milliseconds(),
			})
		} else {
			m.recordActivity(activity.Event{
				Kind:       "download",
				Outcome:    "stopped",
				Reason:     "cancelled_or_paused",
				Manifest:   digest,
				Bytes:      totalBytes,
				Tiles:      uint64(len(e.Manifest.Tiles)),
				DurationMs: m.now().Sub(startedAt).Milliseconds(),
			})
		}
	}
	baseBytes := uint64(0)
	basePeer := int64(0)
	for fi, fs := range e.Manifest.Files {
		target := targets[fi]
		if _, statErr := os.Stat(target); statErr == nil {
			if verifyFileSHA256(target, fs.SHA256) == nil {
				// A complete file from an interrupted run (or pre-seeded
				// test file) is already verified; skip its tiles.
				_ = os.Remove(journalPath(target))
				baseBytes += fs.Size
				continue
			}
		} else {
			_ = os.Remove(journalPath(target))
		}
		localTiles := tilesForFile(e.Manifest.Tiles, fi)
		if len(localTiles) == 0 {
			fail(fmt.Errorf("file %d (%s) has no tiles", fi, fs.Path))
			return
		}
		completed := loadJournal(journalPath(target), digest, len(localTiles))
		f, err := os.OpenFile(target, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			fail(err)
			return
		}
		if err := f.Truncate(int64(fs.Size)); err != nil {
			_ = f.Close()
			fail(err)
			return
		}
		journal, err := openJournal(journalPath(target), digest, completed)
		if err != nil {
			_ = f.Close()
			fail(err)
			return
		}
		rs := &runState{
			file:       f,
			journal:    journal,
			fileIdx:    fi,
			target:     target,
			tiles:      localTiles,
			completed:  completed,
			totalBytes: totalBytes,
			baseBytes:  baseBytes,
			basePeer:   basePeer,
			entry:      e,
			modelID:    modelID,
			modelDir:   modelDir,
		}
		for i := range completed {
			if i >= 0 && i < len(localTiles) {
				rs.completedByte.Add(int64(localTiles[i].Length))
			}
		}
		fileRuns = append(fileRuns, rs)
	}

	var peers []json.RawMessage
	if m.p2p != nil && len(fileRuns) > 0 && ctx.Err() == nil {
		peers = m.p2p.DiscoverPeers(ctx, digest)
	}
	for _, rs := range fileRuns {
		ok, err := m.runFile(ctx, e, rs, peers, digest)
		if err != nil {
			fail(err)
			return
		}
		if !ok {
			// Paused or cancelled: keep partial files and journals for resume.
			closeAll()
			m.recordActivity(activity.Event{
				Kind:       "download",
				Outcome:    "stopped",
				Reason:     "cancelled_or_paused",
				Manifest:   digest,
				Bytes:      totalBytes,
				Tiles:      uint64(len(e.Manifest.Tiles)),
				DurationMs: m.now().Sub(startedAt).Milliseconds(),
			})
			return
		}
		baseBytes += e.Manifest.Files[rs.fileIdx].Size
		basePeer += rs.p2pCompleted.Load()
	}
	if ctx.Err() != nil {
		closeAll()
		m.recordActivity(activity.Event{
			Kind:       "download",
			Outcome:    "stopped",
			Reason:     "cancelled_or_paused",
			Manifest:   digest,
			Bytes:      totalBytes,
			Tiles:      uint64(len(e.Manifest.Tiles)),
			DurationMs: m.now().Sub(startedAt).Milliseconds(),
		})
		return
	}

	var closeErr error
	for _, rs := range fileRuns {
		if err := rs.file.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
		_ = rs.journal.Close()
	}
	if closeErr != nil {
		m.setError(modelID, closeErr)
		return
	}

	lmFiles := make([]store.LocalFile, len(e.Manifest.Files))
	for fi, fs := range e.Manifest.Files {
		lmFiles[fi] = store.LocalFile{Path: targets[fi], Size: fs.Size, SHA256: fs.SHA256}
	}
	lm := store.LocalModel{
		ID:           modelID,
		Path:         targets[0],
		Size:         totalBytes,
		SHA256:       e.Manifest.Files[0].SHA256,
		Tiler:        e.Manifest.Tiler,
		DownloadedAt: time.Now().UTC(),
		Files:        lmFiles,
	}
	if err := m.store.MarkDownloaded(lm); err != nil {
		m.setError(modelID, err)
		m.recordActivity(activity.Event{
			Kind:       "download",
			Outcome:    "failed",
			Reason:     "persist_error",
			Manifest:   digest,
			Bytes:      totalBytes,
			Tiles:      uint64(len(e.Manifest.Tiles)),
			DurationMs: m.now().Sub(startedAt).Milliseconds(),
		})
		return
	}
	for _, target := range targets {
		_ = os.Remove(journalPath(target))
	}
	m.updateJob(modelID, func(j *Job) {
		j.Status = StatusDone
		j.Progress = 100
		j.BytesDone = totalBytes
		j.SpeedMbps = 0
		j.Error = ""
		if totalBytes > 0 {
			j.PeerShare = int(basePeer * 100 / int64(totalBytes))
		}
	})
	m.recordActivity(activity.Event{
		Kind:       "download",
		Outcome:    "completed",
		Manifest:   digest,
		Bytes:      totalBytes,
		Tiles:      uint64(len(e.Manifest.Tiles)),
		DurationMs: m.now().Sub(startedAt).Milliseconds(),
	})
	if m.p2p != nil {
		m.p2p.ModelDownloaded(modelID)
	}
}

// limited reports whether the rate limit holds for r now.
func (r *runState) limited(m *Manager) bool {
	return r.donated && m.rateLimit != nil && m.rateLimit() > 0
}

// rateReader paces the slices fetched for Shared mode.
type rateReader struct {
	ctx context.Context
	mgr *Manager
	r   io.Reader
}

func (r *rateReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		if werr := r.mgr.paceHTTPS(r.ctx, n); werr != nil {
			return n, werr
		}
	}
	return n, err
}

const httpsRateBurst = 250 * time.Millisecond

func (m *Manager) paceHTTPS(ctx context.Context, n int) error {
	if m == nil || m.rateLimit == nil || n <= 0 {
		return nil
	}
	bps := m.rateLimit()
	if bps == 0 {
		m.rateMu.Lock()
		m.rateBytes, m.rateStart, m.rateBps = 0, time.Time{}, 0
		m.rateMu.Unlock()
		return nil
	}
	now := m.now()
	m.rateMu.Lock()
	if m.rateStart.IsZero() || m.rateBps != bps {
		m.rateStart, m.rateBytes, m.rateBps = now, 0, bps
	}
	elapsed := now.Sub(m.rateStart)
	if elapsed < 0 {
		m.rateStart, m.rateBytes, elapsed = now, 0, 0
	}
	scheduled := time.Duration(float64(m.rateBytes) / float64(bps) * float64(time.Second))
	if elapsed > scheduled+httpsRateBurst {
		m.rateStart, m.rateBytes = now.Add(-httpsRateBurst), 0
	}
	m.rateBytes += uint64(n)
	scheduled = time.Duration(float64(m.rateBytes) / float64(bps) * float64(time.Second))
	wait := scheduled - now.Sub(m.rateStart)
	m.rateMu.Unlock()
	if wait <= 0 {
		return nil
	}
	return m.wait(ctx, wait)
}

func (m *Manager) recordActivity(e activity.Event) {
	if m == nil || m.activity == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = m.now().UTC()
	}
	_ = m.activity.Add(e)
}

// runFile downloads and verifies the tiles of one file in the manifest.
// It returns ok=false with nil error when the job was paused or cancelled.
func (m *Manager) runFile(ctx context.Context, e catalog.Entry, rs *runState, peers []json.RawMessage, digest string) (bool, error) {
	modelID := rs.modelID
	// Progress ticker: progress is verified/total while completed bytes and
	// in-flight received bytes are tracked separately.
	stopTicker := make(chan struct{})
	var tickerWG sync.WaitGroup
	tickerWG.Add(1)
	go func() {
		defer tickerWG.Done()
		ticker := time.NewTicker(350 * time.Millisecond)
		defer ticker.Stop()
		var lastBytes int64
		lastTime := time.Now()
		lastFlush := time.Now()
		for {
			select {
			case <-stopTicker:
				return
			case now := <-ticker.C:
				if now.Sub(lastFlush) >= journalFlushEvery {
					_ = rs.flushJournal()
					lastFlush = now
				}
				p2pActive := rs.p2pVerified.Load() - rs.p2pCompleted.Load()
				if p2pActive < 0 {
					p2pActive = 0
				}
				bytes := int64(rs.baseBytes) + rs.completedByte.Load() + rs.inflightByte.Load() + p2pActive
				if bytes < 0 {
					bytes = 0
				}
				if bytes > int64(rs.totalBytes) {
					bytes = int64(rs.totalBytes)
				}
				progress := float64(bytes) / float64(rs.totalBytes) * 100
				if progress > 99 {
					progress = 99
				}
				peerShare := 0
				if rs.totalBytes > 0 {
					peerShare = int((rs.basePeer + rs.p2pCompleted.Load()) * 100 / int64(rs.totalBytes))
					if peerShare > 100 {
						peerShare = 100
					}
				}
				dt := now.Sub(lastTime).Seconds()
				speed := 0.0
				if dt > 0 {
					delta := bytes - lastBytes
					if delta < 0 {
						delta = 0
					}
					speed = float64(delta*8) / dt / 1e6
				}
				lastBytes = bytes
				lastTime = now
				m.updateJob(modelID, func(j *Job) {
					if j.Status != StatusDownloading {
						return
					}
					j.Progress = progress
					j.BytesDone = uint64(bytes)
					j.SpeedMbps = speed
					j.PeerShare = peerShare
				})
			}
		}
	}()
	var stopOnce sync.Once
	stopProgress := func() {
		stopOnce.Do(func() {
			close(stopTicker)
			tickerWG.Wait()
		})
	}
	defer stopProgress()

	n := len(rs.tiles)
	missing := make([]int, 0, n)
	for i := range rs.tiles {
		if !rs.completed[i] {
			missing = append(missing, i)
		}
	}
	httpsIndices := missing
	var sharedCoord *sharedTilesCoordinator
	var shareP2P pieceSharingP2P
	if ps, ok := m.p2p.(pieceSharingP2P); ok && len(missing) > 0 && len(peers) > 0 && ctx.Err() == nil {
		// Share piece work only when the HTTPS fallback source is resolvable;
		// peers alone keep the full-piece path so HTTPS-less peer transfers
		// still complete.
		probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
		if _, err := rs.resolveURL(probeCtx, m); err == nil {
			shareP2P = ps
			sharedCoord = m.prepareSharedTiles(ctx, rs, ps, missing, peers)
		}
		probeCancel()
	}
	var p2pDone chan error
	var p2pCancel context.CancelFunc
	if m.p2p != nil && len(missing) > 0 && len(peers) > 0 && ctx.Err() == nil {
		p2pCtx, cancel := context.WithCancel(ctx)
		p2pCancel = cancel
		p2pDone = make(chan error, 1)
		indexByID := make(map[string]int, len(missing))
		allTiles := make([]manifest.Tile, 0, len(missing))
		for _, idx := range missing {
			tile := rs.tiles[idx]
			indexByID[tile.ID] = idx
			allTiles = append(allTiles, tile)
		}
		parity := map[string]uint8{}
		if sharedCoord != nil {
			for id := range sharedCoord.byID {
				parity[id] = 0 // peers fetch even pieces; HTTPS fetches odd pieces
			}
		}
		target := rs.target
		onPeerTile := func(tileID string) error {
			if sharedCoord != nil {
				if _, ok := sharedCoord.byID[tileID]; ok {
					return sharedCoord.peerTileDone(tileID)
				}
			}
			idx, ok := indexByID[tileID]
			if !ok {
				return nil
			}
			return rs.markExternalTileCompleted(idx, rs.tiles[idx])
		}
		onPeerProgress := func(bytes uint64) {
			rs.p2pVerified.Store(int64(bytes))
		}
		go func() {
			var err error
			if sharedCoord != nil && shareP2P != nil {
				err = shareP2P.FetchTilesShared(p2pCtx, target, digest, allTiles, peers, parity, onPeerTile, onPeerProgress)
			} else {
				err = m.p2p.FetchTiles(p2pCtx, target, digest, allTiles, peers, onPeerTile, onPeerProgress)
			}
			p2pDone <- err
		}()
	}
	// waitP2P joins the peer fetch. With cancelFirst it asks the sidecar to
	// stop (HTTPS already covered everything) and gives it 3s to acknowledge.
	// Without cancelFirst it waits for the peer fetch to finish on its own,
	// which is what happens when HTTPS fails and peers are the remaining hope.
	waitP2P := func(cancelFirst bool) error {
		if p2pDone == nil {
			if cancelFirst && p2pCancel != nil {
				p2pCancel()
				p2pCancel = nil
			}
			return nil
		}
		if cancelFirst {
			if p2pCancel != nil {
				p2pCancel()
			}
			select {
			case err := <-p2pDone:
				p2pDone, p2pCancel = nil, nil
				return err
			case <-time.After(3 * time.Second):
				p2pDone, p2pCancel = nil, nil
				return nil
			}
		}
		select {
		case err := <-p2pDone:
			p2pDone, p2pCancel = nil, nil
			return err
		case <-ctx.Done():
			if p2pCancel != nil {
				p2pCancel()
			}
			select {
			case <-p2pDone:
			case <-time.After(3 * time.Second):
			}
			p2pDone, p2pCancel = nil, nil
			return ctx.Err()
		}
	}
	var httpsErr error
	if sharedCoord != nil {
		httpsErr = m.downloadHTTPSWithShared(ctx, rs, httpsIndices, sharedCoord)
	} else {
		httpsErr = m.downloadHTTPS(ctx, rs, httpsIndices)
	}
	var p2pErr error
	if sharedCoord != nil {
		// Wait for the sidecar's even-piece subsets, then complete shared
		// tiles when both sides arrive. Any remaining tiles fall back to
		// whole-tile HTTPS verification so sharing never reduces completion
		// guarantees.
		if p2pDone != nil {
			p2pErr = waitP2P(false)
		}
		if ctx.Err() != nil {
			return false, nil
		}
		if !rs.allCompleted(n) {
			var fallback []int
			for i := range rs.tiles {
				if !rs.isCompleted(i) {
					fallback = append(fallback, i)
				}
			}
			if fbErr := m.downloadHTTPS(ctx, rs, fallback); fbErr != nil {
				if httpsErr != nil {
					return false, fmt.Errorf("HTTPS piece path: %v; fallback: %v", httpsErr, fbErr)
				}
				if p2pErr != nil && !errors.Is(p2pErr, context.Canceled) && !errors.Is(p2pErr, context.DeadlineExceeded) {
					return false, fmt.Errorf("HTTPS fallback: %v; peers: %v", fbErr, p2pErr)
				}
				return false, fbErr
			}
		}
		if ctx.Err() != nil {
			return false, nil
		}
		if !rs.allCompleted(n) {
			if httpsErr != nil {
				return false, httpsErr
			}
			if p2pErr != nil {
				return false, p2pErr
			}
			return false, errors.New("download finished with missing tiles")
		}
	} else if httpsErr == nil {
		_ = waitP2P(true)
	} else {
		if p2pDone != nil {
			p2pErr = waitP2P(false)
		}
		if ctx.Err() != nil {
			return false, nil
		}
		if !rs.allCompleted(n) {
			if p2pErr != nil && !errors.Is(p2pErr, context.Canceled) {
				return false, fmt.Errorf("HTTPS: %v; peers: %v", httpsErr, p2pErr)
			}
			return false, httpsErr
		}
	}
	if ctx.Err() != nil {
		return false, nil
	}
	if !rs.allCompleted(n) {
		return false, errors.New("download finished with missing tiles")
	}
	rs.p2pVerified.Store(rs.p2pCompleted.Load())
	stopProgress()
	if err := rs.file.Sync(); err != nil {
		return false, err
	}
	if err := verifyFileSHA256(rs.target, e.Manifest.Files[rs.fileIdx].SHA256); err != nil {
		// A stale/corrupt journal must not make future retries loop on the
		// same bytes.
		_ = os.Remove(journalPath(rs.target))
		return false, fmt.Errorf("%s: %w", e.Manifest.Files[rs.fileIdx].Path, err)
	}
	return true, nil
}

func (m *Manager) downloadHTTPS(ctx context.Context, rs *runState, indices []int) error {
	if len(indices) == 0 {
		return nil
	}
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	var firstErr error
	var once sync.Once
	fail := func(err error) {
		once.Do(func() {
			firstErr = err
			runCancel()
		})
	}
	tileCh := make(chan int)
	var wg sync.WaitGroup
	workers := m.workers
	if workers > len(indices) {
		workers = len(indices)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range tileCh {
				if runCtx.Err() != nil {
					return
				}
				if rs.isCompleted(idx) {
					continue // peer transfer already delivered this tile
				}
				tile := rs.tiles[idx]
				temp, err := m.fetchTile(runCtx, rs, tile)
				if err != nil {
					if runCtx.Err() != nil && ctx.Err() == nil {
						return
					}
					if ctx.Err() == nil {
						fail(fmt.Errorf("tile %d (%s): %w", idx, tile.Role, err))
					}
					return
				}
				err = rs.commitTile(idx, tile, temp)
				_ = os.Remove(temp)
				if err != nil {
					if ctx.Err() == nil {
						fail(fmt.Errorf("commit tile %d: %w", idx, err))
					}
					return
				}
			}
		}()
	}
	for _, idx := range indices {
		select {
		case tileCh <- idx:
		case <-runCtx.Done():
			break
		}
		if runCtx.Err() != nil {
			break
		}
	}
	close(tileCh)
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return firstErr
}

// downloadHTTPSWithShared downloads whole tiles for non-shared indices and
// odd 256 KiB pieces for shared tiles, verifying each HTTPS piece with the
// peer-provided Bao outboard against the signed tile id before writing it.
func (m *Manager) downloadHTTPSWithShared(ctx context.Context, rs *runState, indices []int, coord *sharedTilesCoordinator) error {
	type httpsTask struct {
		idx    int
		shared *sharedTileState
		piece  downloadPiece
	}
	var tasks []httpsTask
	for _, idx := range indices {
		if st := coord.byIdx[idx]; st != nil {
			for _, piece := range st.oddPieces {
				tasks = append(tasks, httpsTask{idx: idx, shared: st, piece: piece})
			}
		} else {
			tasks = append(tasks, httpsTask{idx: idx})
		}
	}
	if len(tasks) == 0 {
		return nil
	}
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	var firstErr error
	var once sync.Once
	fail := func(err error) {
		once.Do(func() {
			firstErr = err
			runCancel()
		})
	}
	taskCh := make(chan httpsTask)
	var wg sync.WaitGroup
	workers := m.workers
	if workers > len(tasks) {
		workers = len(tasks)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range taskCh {
				if runCtx.Err() != nil {
					return
				}
				if rs.isCompleted(task.idx) {
					continue
				}
				if task.shared != nil {
					err := m.fetchVerifiedHTTPSPiece(runCtx, rs, task.shared, task.piece)
					if err != nil {
						if runCtx.Err() != nil && ctx.Err() == nil {
							return
						}
						if ctx.Err() == nil {
							fail(fmt.Errorf("tile %d (%s) piece %d: %w", task.idx, task.shared.tile.Role, task.piece.index, err))
						}
						return
					}
					if err := coord.httpsPieceDone(task.shared); err != nil && ctx.Err() == nil {
						fail(fmt.Errorf("complete tile %d: %w", task.idx, err))
						return
					}
					continue
				}
				tile := rs.tiles[task.idx]
				temp, err := m.fetchTile(runCtx, rs, tile)
				if err != nil {
					if runCtx.Err() != nil && ctx.Err() == nil {
						return
					}
					if ctx.Err() == nil {
						fail(fmt.Errorf("tile %d (%s): %w", task.idx, tile.Role, err))
					}
					return
				}
				err = rs.commitTile(task.idx, tile, temp)
				_ = os.Remove(temp)
				if err != nil {
					if ctx.Err() == nil {
						fail(fmt.Errorf("commit tile %d: %w", task.idx, err))
					}
					return
				}
			}
		}()
	}
	for _, task := range tasks {
		select {
		case taskCh <- task:
		case <-runCtx.Done():
			break
		}
		if runCtx.Err() != nil {
			break
		}
	}
	close(taskCh)
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return firstErr
}

// fetchVerifiedHTTPSPiece downloads one tile-relative piece over HTTPS and
// verifies it with Bao `VerifyChunk` against the signed BLAKE3 tile root
// before writing it into the model file.
func (m *Manager) fetchVerifiedHTTPSPiece(ctx context.Context, rs *runState, st *sharedTileState, piece downloadPiece) error {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 300 * time.Millisecond):
			}
		}
		cdn, err := rs.resolveURL(ctx, m)
		if err != nil {
			lastErr = err
			if errors.Is(err, ErrSourceNotAllowed) || errors.Is(err, ErrSourceNotHTTPS) {
				return err
			}
			continue
		}
		start := st.tile.Offset + piece.offset
		end := start + piece.length - 1
		resp, err := m.getRange(ctx, rs, cdn, start, end)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			resp.Body.Close()
			u, rerr := m.resolve(ctx, rs.sources(m))
			if rerr == nil {
				rs.setURL(u, m.now())
			}
			lastErr = fmt.Errorf("HTTP %d (re-resolve)", resp.StatusCode)
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %s", resp.Status)
			continue
		}
		if resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			lastErr = fmt.Errorf("range request returned %s, want 206", resp.Status)
			continue
		}
		buf := make([]byte, piece.length+1)
		n, _ := io.ReadFull(resp.Body, buf)
		resp.Body.Close()
		if uint64(n) != piece.length {
			lastErr = fmt.Errorf("unexpected HTTPS piece read: %d of %d bytes", n, piece.length)
			continue
		}
		body := buf[:piece.length]
		if !bao.VerifyChunk(body, st.outboard, baoGroup, piece.offset, st.root) {
			lastErr = errors.New("tile piece bao verification failed")
			continue
		}
		if _, err := rs.file.WriteAt(body, int64(start)); err != nil {
			return err
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("HTTPS piece download failed")
	}
	return lastErr
}

// markSharedTileCompleted queues a shared tile for the journal once peer even
// pieces and HTTPS odd pieces have all been verified and written.
func (rs *runState) markSharedTileCompleted(idx int, tile manifest.Tile, peerBytes uint64) error {
	rs.completedMu.Lock()
	if rs.completed[idx] {
		rs.completedMu.Unlock()
		return nil
	}
	rs.completedMu.Unlock()
	if err := rs.queueJournal(idx); err != nil {
		return err
	}
	rs.completedMu.Lock()
	if !rs.completed[idx] {
		rs.completed[idx] = true
		rs.completedByte.Add(int64(tile.Length))
		rs.p2pCompleted.Add(int64(peerBytes))
	}
	rs.completedMu.Unlock()
	return nil
}

// markExternalTileCompleted records a tile that the sidecar already wrote and
// verified into the output file. The journal flush syncs the file first.
func (rs *runState) markExternalTileCompleted(idx int, tile manifest.Tile) error {
	rs.completedMu.Lock()
	if rs.completed[idx] {
		rs.completedMu.Unlock()
		return nil
	}
	rs.completedMu.Unlock()
	if err := rs.queueJournal(idx); err != nil {
		return err
	}
	rs.completedMu.Lock()
	if !rs.completed[idx] {
		rs.completed[idx] = true
		rs.completedByte.Add(int64(tile.Length))
		rs.p2pCompleted.Add(int64(tile.Length))
	}
	rs.completedMu.Unlock()
	return nil
}

func (rs *runState) isCompleted(idx int) bool {
	rs.completedMu.Lock()
	defer rs.completedMu.Unlock()
	return rs.completed[idx]
}

// commitTile records a tile fetched over HTTPS.
func (rs *runState) commitTile(idx int, tile manifest.Tile, tempPath string) error {
	if rs.isCompleted(idx) {
		return nil
	}
	src, err := os.Open(tempPath)
	if err != nil {
		return err
	}
	defer src.Close()
	buf := make([]byte, 1<<20)
	off := int64(tile.Offset)
	written := uint64(0)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := rs.file.WriteAt(buf[:n], off+int64(written)); werr != nil {
				return werr
			}
			written += uint64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if written != tile.Length {
		return fmt.Errorf("short tile copy: %d of %d", written, tile.Length)
	}
	if err := rs.queueJournal(idx); err != nil {
		return err
	}
	rs.completedMu.Lock()
	if !rs.completed[idx] {
		rs.completed[idx] = true
		rs.completedByte.Add(int64(tile.Length))
	}
	rs.completedMu.Unlock()
	return nil
}

func (m *Manager) fetchTile(ctx context.Context, rs *runState, tile manifest.Tile) (string, error) {
	wantHash := strings.TrimPrefix(tile.ID, "tile:")
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * 300 * time.Millisecond):
			}
		}
		cdn, err := rs.resolveURL(ctx, m)
		if err != nil {
			lastErr = err
			if errors.Is(err, ErrSourceNotAllowed) || errors.Is(err, ErrSourceNotHTTPS) {
				return "", err
			}
			continue
		}
		resp, err := m.getRange(ctx, rs, cdn, tile.Offset, tile.Offset+tile.Length-1)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			resp.Body.Close()
			u, rerr := m.resolve(ctx, rs.sources(m))
			if rerr == nil {
				rs.setURL(u, m.now())
			}
			lastErr = fmt.Errorf("HTTP %d (re-resolve)", resp.StatusCode)
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %s", resp.Status)
			continue
		}
		if resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			lastErr = fmt.Errorf("range request returned %s, want 206", resp.Status)
			continue
		}
		temp, err := os.CreateTemp(rs.modelDir, ".tile-*.part")
		if err != nil {
			resp.Body.Close()
			return "", err
		}
		bodyReader := io.Reader(resp.Body)
		if rs.donated {
			bodyReader = &rateReader{ctx: ctx, mgr: m, r: resp.Body}
		}
		tempName := temp.Name()
		h := blake3.New(32, nil)
		var received uint64
		readErr := func() error {
			defer resp.Body.Close()
			buf := make([]byte, 64<<10)
			for {
				n, rerr := bodyReader.Read(buf)
				if n > 0 {
					if received+uint64(n) > tile.Length {
						return fmt.Errorf("server sent more than %d bytes", tile.Length)
					}
					if _, werr := temp.Write(buf[:n]); werr != nil {
						return werr
					}
					_, _ = h.Write(buf[:n])
					received += uint64(n)
					rs.inflightByte.Add(int64(n))
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					return rerr
				}
			}
			if received != tile.Length {
				return fmt.Errorf("short range read: %d of %d bytes", received, tile.Length)
			}
			if got := hex.EncodeToString(h.Sum(nil)); got != wantHash {
				return fmt.Errorf("tile hash mismatch")
			}
			return nil
		}()
		if readErr != nil {
			rs.inflightByte.Add(-int64(received))
			_ = temp.Close()
			_ = os.Remove(tempName)
			lastErr = readErr
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			continue
		}
		if err := temp.Sync(); err != nil {
			rs.inflightByte.Add(-int64(received))
			_ = temp.Close()
			_ = os.Remove(tempName)
			return "", err
		}
		if err := temp.Close(); err != nil {
			rs.inflightByte.Add(-int64(received))
			_ = os.Remove(tempName)
			return "", err
		}
		rs.inflightByte.Add(-int64(received))
		return tempName, nil
	}
	if lastErr == nil {
		lastErr = errors.New("tile download failed")
	}
	return "", lastErr
}
