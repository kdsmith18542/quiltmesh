// Package cache implements the donor-managed cache quota/eviction primitives
// from 11-resource-governor-design.md §4 (Disk). Only files under the private
// cache root are ever touched; user-downloaded/local model files live outside
// this tree and are never eviction candidates. Entries are metadata-indexed
// at 0600, evicted least-recently-used first, and bounded by both the envelope
// maxBytes quota and a free-space floor (maxFreePct of filesystem capacity).
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

const (
	SchemaVersion   = 0
	DefaultMaxBytes = uint64(50 << 30)
	DefaultMaxFree  = 10
	maxEntries      = 4096
	maxIndexBytes   = 4 << 20
)

var (
	ErrNotFound         = errors.New("cache entry not found")
	ErrTooLarge         = errors.New("cache entry exceeds maxBytes")
	ErrFreeSpaceReserve = errors.New("disk free-space reserve cannot be met")
	ErrInvalidRetention = errors.New("cache retention duration must be positive")
)

// File is one verified cache file under an entry directory.
type File struct {
	Name   string `json:"name"`
	Size   uint64 `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// Entry is one donor-managed cached model/stage slice set.
type Entry struct {
	ID        string    `json:"id"`
	Manifest  string    `json:"manifest,omitempty"`
	Files     []File    `json:"files"`
	Size      uint64    `json:"size"`
	CreatedAt time.Time `json:"createdAt"`
	LastUsed  time.Time `json:"lastUsed"`
}

// SourceFile describes a verified source file to copy into the cache.
type SourceFile struct {
	Name   string
	Path   string
	SHA256 string
}

// DiskStats is one filesystem capacity sample.
type DiskStats struct {
	TotalBytes uint64
	FreeBytes  uint64
}

// Stats is metadata for /api/status and /api/cache. CacheBytes is the sum of
// cached entry sizes; disk figures are filesystem capacity for the cache root.
type Stats struct {
	CacheBytes     uint64 `json:"cacheBytes"`
	Entries        int    `json:"entries"`
	MaxBytes       uint64 `json:"maxBytes"`
	MaxFreePct     int    `json:"maxFreePct"`
	DiskTotalBytes uint64 `json:"diskTotalBytes"`
	DiskFreeBytes  uint64 `json:"diskFreeBytes"`
}

// Config configures a cache Manager.
type Config struct {
	Root       string
	MaxBytes   uint64
	MaxFreePct int
	Now        func() time.Time
	StatFS     func(root string) (DiskStats, error)
}

type indexRecord struct {
	Schema  int     `json:"schema"`
	Entries []Entry `json:"entries"`
}

// Manager owns a private cache root and its metadata index.
type Manager struct {
	mu         sync.Mutex
	populateMu sync.Mutex
	root       string
	indexPath  string
	maxBytes   uint64
	maxFreePct int
	now        func() time.Time
	statFS     func(string) (DiskStats, error)
	entries    map[string]Entry
}

// Open creates/loads a donor cache under cfg.Root (0700). The index is strict
// JSON at 0600; malformed/group-readable indexes fail closed. Missing files
// are dropped from stale metadata on load.
func Open(cfg Config) (*Manager, error) {
	if strings.TrimSpace(cfg.Root) == "" {
		return nil, errors.New("cache: missing root")
	}
	if cfg.MaxBytes == 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.MaxFreePct < 0 || cfg.MaxFreePct > 100 {
		return nil, errors.New("cache: maxFreePct must be 0..100")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.StatFS == nil {
		cfg.StatFS = func(root string) (DiskStats, error) {
			total, free := hardware.DiskUsage(root)
			return DiskStats{TotalBytes: total, FreeBytes: free}, nil
		}
	}
	if err := os.MkdirAll(cfg.Root, 0o700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(cfg.Root); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("cache: root must be a real directory")
	}
	if err := os.Chmod(cfg.Root, 0o700); err != nil {
		return nil, err
	}
	m := &Manager{
		root:       cfg.Root,
		indexPath:  filepath.Join(cfg.Root, "index.json"),
		maxBytes:   cfg.MaxBytes,
		maxFreePct: cfg.MaxFreePct,
		now:        cfg.Now,
		statFS:     cfg.StatFS,
		entries:    map[string]Entry{},
	}
	if err := m.load(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) load() error {
	info, err := os.Lstat(m.indexPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cache: stat index: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("cache: index is not a regular file")
	}
	if !securefile.Private(m.indexPath, info) {
		return errors.New("cache: index is group/world accessible (want 0600)")
	}
	if info.Size() > maxIndexBytes {
		return errors.New("cache: index too large")
	}
	raw, err := os.ReadFile(m.indexPath)
	if err != nil {
		return err
	}
	var rec indexRecord
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return errors.New("cache: invalid index JSON")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("cache: trailing data after index")
	}
	if rec.Schema != SchemaVersion {
		return fmt.Errorf("cache: unsupported index schema %d", rec.Schema)
	}
	stale := false
	seenIDs := map[string]bool{}
	for _, e := range rec.Entries {
		if err := validateEntryMeta(&e); err != nil {
			return fmt.Errorf("cache: index entry: %w", err)
		}
		if seenIDs[e.ID] {
			return fmt.Errorf("cache: duplicate index entry id %q", e.ID)
		}
		seenIDs[e.ID] = true
		ok, err := m.entryFilesPresent(e)
		if err != nil {
			return err
		}
		if !ok {
			stale = true
			continue
		}
		m.entries[e.ID] = cloneEntry(e)
	}
	if stale {
		return m.saveLocked()
	}
	return nil
}

func validID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	// IDs are single directory names, must start alphanumeric (no hidden or
	// reserved metadata names) and avoid the index filename.
	if !((id[0] >= 'a' && id[0] <= 'z') || (id[0] >= 'A' && id[0] <= 'Z') || (id[0] >= '0' && id[0] <= '9')) {
		return false
	}
	if id == "index.json" {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func validHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validManifestRef(s string) bool {
	if s == "" {
		return true
	}
	for _, prefix := range []string{"man:", "tile:"} {
		if strings.HasPrefix(s, prefix) {
			rest := s[len(prefix):]
			return len(rest) == 64 && validHash(rest)
		}
	}
	return false
}

func validateEntryMeta(e *Entry) error {
	if e == nil || !validID(e.ID) {
		return errors.New("invalid entry id")
	}
	if !validManifestRef(e.Manifest) {
		return errors.New("invalid manifest reference")
	}
	if len(e.Files) == 0 || len(e.Files) > 256 {
		return errors.New("entry files count out of bounds")
	}
	seen := map[string]bool{}
	var total uint64
	for _, f := range e.Files {
		if manifest.ValidateFileName(f.Name) != nil {
			return errors.New("invalid file name")
		}
		if seen[f.Name] {
			return errors.New("duplicate file name")
		}
		seen[f.Name] = true
		if !validHash(f.SHA256) {
			return errors.New("invalid file sha256")
		}
		if f.Size > ^uint64(0)-total {
			return errors.New("entry size overflow")
		}
		total += f.Size
	}
	if total != e.Size {
		return errors.New("entry size mismatch")
	}
	if e.CreatedAt.IsZero() || e.LastUsed.IsZero() {
		return errors.New("entry timestamps required")
	}
	return nil
}

func (m *Manager) entryDir(id string) string {
	return filepath.Join(m.root, id)
}

func (m *Manager) entryFilesPresent(e Entry) (bool, error) {
	dir := m.entryDir(e.ID)
	st, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return false, errors.New("cache: entry path is not a real directory")
	}
	for _, f := range e.Files {
		fi, err := os.Lstat(filepath.Join(dir, f.Name))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 || uint64(fi.Size()) != f.Size {
			return false, nil
		}
	}
	return true, nil
}

func cloneEntry(e Entry) Entry {
	e.Files = append([]File(nil), e.Files...)
	return e
}

func (m *Manager) saveLocked() error {
	list := make([]Entry, 0, len(m.entries))
	for _, e := range m.entries {
		list = append(list, cloneEntry(e))
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	raw, err := json.MarshalIndent(indexRecord{Schema: SchemaVersion, Entries: list}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(raw) > maxIndexBytes {
		return errors.New("cache: index too large")
	}
	tmp, err := os.CreateTemp(m.root, ".index-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(name)
	}
	if err := securefile.Restrict(name); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, m.indexPath); err != nil {
		_ = os.Remove(name)
		return err
	}
	return securefile.Restrict(m.indexPath)
}

// SetLimits updates the envelope disk policy; call Enforce to evict excess.
func (m *Manager) SetLimits(maxBytes uint64, maxFreePct int) error {
	if maxFreePct < 0 || maxFreePct > 100 {
		return errors.New("cache: maxFreePct must be 0..100")
	}
	if maxBytes == 0 {
		maxBytes = DefaultMaxBytes
	}
	m.mu.Lock()
	m.maxBytes, m.maxFreePct = maxBytes, maxFreePct
	m.mu.Unlock()
	return nil
}

func (m *Manager) totalBytesLocked() uint64 {
	var total uint64
	for _, e := range m.entries {
		total += e.Size
	}
	return total
}

// AddEntry copies verified source files into the cache under id (replacing an
// existing entry), then enforces quota/free-space eviction (LRU). New entries
// are protected from eviction during that call; if the free-space reserve
// cannot be met even after evicting every other entry, AddEntry fails before
// committing.
func (m *Manager) AddEntry(id, manifestRef string, sources []SourceFile) (Entry, []Entry, error) {
	if !validID(id) {
		return Entry{}, nil, errors.New("cache: invalid entry id")
	}
	if !validManifestRef(manifestRef) {
		return Entry{}, nil, errors.New("cache: invalid manifest reference")
	}
	if len(sources) == 0 || len(sources) > 256 {
		return Entry{}, nil, errors.New("cache: invalid source files count")
	}
	seen := map[string]bool{}
	var total uint64
	for _, s := range sources {
		if manifest.ValidateFileName(s.Name) != nil {
			return Entry{}, nil, errors.New("cache: invalid source file name")
		}
		if seen[s.Name] {
			return Entry{}, nil, errors.New("cache: duplicate source file name")
		}
		seen[s.Name] = true
		if !validHash(s.SHA256) {
			return Entry{}, nil, errors.New("cache: source file needs sha256")
		}
	}
	m.mu.Lock()
	maxBytes := m.maxBytes
	m.mu.Unlock()
	staging, err := os.MkdirTemp(m.root, ".staging-*")
	if err != nil {
		return Entry{}, nil, err
	}
	defer os.RemoveAll(staging)
	if err := os.Chmod(staging, 0o700); err != nil {
		return Entry{}, nil, err
	}
	files := make([]File, 0, len(sources))
	for _, s := range sources {
		f, err := copyVerifiedFile(s, filepath.Join(staging, s.Name))
		if err != nil {
			return Entry{}, nil, err
		}
		if f.Size > ^uint64(0)-total {
			return Entry{}, nil, errors.New("cache: entry size overflow")
		}
		total += f.Size
		files = append(files, f)
	}
	if total > maxBytes {
		return Entry{}, nil, ErrTooLarge
	}
	now := m.now().UTC()
	entry := Entry{ID: id, Manifest: manifestRef, Files: files, Size: total, CreatedAt: now, LastUsed: now}
	if err := validateEntryMeta(&entry); err != nil {
		return Entry{}, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, existed := m.entries[id]
	current := m.totalBytesLocked()
	disk, err := m.statFS(m.root)
	if err != nil {
		return Entry{}, nil, err
	}
	floor := uint64(0)
	if disk.TotalBytes > 0 && m.maxFreePct > 0 {
		floor = disk.TotalBytes / 100 * uint64(m.maxFreePct)
	}
	// Even after evicting every current entry, keeping the new entry must
	// satisfy the free-space reserve.
	if disk.FreeBytes+current < total+floor {
		return Entry{}, nil, ErrFreeSpaceReserve
	}
	if len(m.entries) >= maxEntries && !existed {
		return Entry{}, nil, errors.New("cache: entry limit reached")
	}
	if existed {
		if err := removeTree(m.entryDir(id)); err != nil {
			return Entry{}, nil, err
		}
		delete(m.entries, id)
	}
	if err := os.Rename(staging, m.entryDir(id)); err != nil {
		return Entry{}, nil, err
	}
	m.entries[id] = entry
	evicted, err := m.enforceLocked(id)
	if err != nil {
		return Entry{}, evicted, err
	}
	return cloneEntry(entry), evicted, nil
}

func copyVerifiedFile(src SourceFile, dst string) (File, error) {
	info, err := os.Lstat(src.Path)
	if err != nil {
		return File{}, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return File{}, errors.New("cache: source is not a regular file")
	}
	in, err := os.Open(src.Path)
	if err != nil {
		return File{}, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return File{}, err
	}
	if err := securefile.Restrict(dst); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return File{}, err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, int64(info.Size())+1))
	if copyErr == nil && n != info.Size() {
		copyErr = errors.New("cache: source size changed during copy")
	}
	if copyErr == nil {
		copyErr = out.Sync()
	}
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return File{}, copyErr
	}
	if closeErr != nil {
		return File{}, closeErr
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != strings.ToLower(src.SHA256) {
		_ = os.Remove(dst)
		return File{}, errors.New("cache: source sha256 mismatch")
	}
	return File{Name: src.Name, Size: uint64(n), SHA256: got}, nil
}

func removeTree(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("cache: refusing to remove non-directory entry path")
	}
	return os.RemoveAll(path)
}

// Enforce evicts LRU entries until cache bytes <= maxBytes and filesystem free
// space >= maxFreePct% of total capacity. It never touches paths outside the
// cache root.
func (m *Manager) Enforce() ([]Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enforceLocked("")
}

func (m *Manager) enforceLocked(protect string) ([]Entry, error) {
	disk, err := m.statFS(m.root)
	if err != nil {
		return nil, err
	}
	floor := uint64(0)
	if disk.TotalBytes > 0 && m.maxFreePct > 0 {
		floor = disk.TotalBytes / 100 * uint64(m.maxFreePct)
	}
	total := m.totalBytesLocked()
	// Current free excludes cache files; evicting an entry projects free up by
	// its size. Cache bytes and projected free must both satisfy policy.
	candidates := make([]Entry, 0, len(m.entries))
	for _, e := range m.entries {
		if e.ID == protect {
			continue
		}
		candidates = append(candidates, cloneEntry(e))
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].LastUsed.Equal(candidates[j].LastUsed) {
			return candidates[i].LastUsed.Before(candidates[j].LastUsed)
		}
		return candidates[i].ID < candidates[j].ID
	})
	freed := uint64(0)
	var evicted []Entry
	for _, e := range candidates {
		if total-freed <= m.maxBytes && disk.FreeBytes+freed >= floor {
			break
		}
		if err := removeTree(m.entryDir(e.ID)); err != nil {
			_ = m.saveLocked()
			return evicted, err
		}
		delete(m.entries, e.ID)
		freed += e.Size
		evicted = append(evicted, e)
	}
	if err := m.saveLocked(); err != nil {
		return evicted, err
	}
	if total-freed > m.maxBytes || disk.FreeBytes+freed < floor {
		return evicted, ErrFreeSpaceReserve
	}
	return evicted, nil
}

// PruneOlderThan evicts cache entries whose LastUsed is older than maxAge
// relative to the manager clock. It only touches the private cache root and
// never touches user local model files. Entries are returned in LRU order.
func (m *Manager) PruneOlderThan(maxAge time.Duration) ([]Entry, error) {
	if m == nil || maxAge <= 0 {
		return nil, ErrInvalidRetention
	}
	now := m.now().UTC()
	cutoff := now.Add(-maxAge)
	m.mu.Lock()
	defer m.mu.Unlock()
	candidates := make([]Entry, 0, len(m.entries))
	for _, e := range m.entries {
		if !e.LastUsed.After(cutoff) {
			candidates = append(candidates, cloneEntry(e))
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].LastUsed.Equal(candidates[j].LastUsed) {
			return candidates[i].LastUsed.Before(candidates[j].LastUsed)
		}
		return candidates[i].ID < candidates[j].ID
	})
	evicted := make([]Entry, 0, len(candidates))
	for _, e := range candidates {
		if err := removeTree(m.entryDir(e.ID)); err != nil {
			_ = m.saveLocked()
			return evicted, err
		}
		delete(m.entries, e.ID)
		evicted = append(evicted, e)
	}
	if len(evicted) == 0 {
		return []Entry{}, nil
	}
	if err := m.saveLocked(); err != nil {
		return evicted, err
	}
	return evicted, nil
}

// Touch marks an entry recently used (seed/serve success) so LRU eviction
// keeps hot entries longer.
func (m *Manager) Touch(id string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok {
		return ErrNotFound
	}
	if now.IsZero() {
		now = m.now()
	}
	e.LastUsed = now.UTC()
	m.entries[id] = e
	return m.saveLocked()
}

// Remove deletes one cache entry on explicit user/policy action.
func (m *Manager) Remove(id string) (bool, error) {
	if !validID(id) {
		return false, errors.New("cache: invalid entry id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok {
		return false, nil
	}
	if err := removeTree(m.entryDir(e.ID)); err != nil {
		return false, err
	}
	delete(m.entries, id)
	if err := m.saveLocked(); err != nil {
		return false, err
	}
	return true, nil
}

// ResolvedFile is one verified cached file's on-disk path inside the cache
// root, returned only for valid private entries.
type ResolvedFile struct {
	Name   string
	Path   string
	Size   uint64
	SHA256 string
}

// Resolve returns the cache entry metadata and verified regular-file paths
// under the private cache root. Symlinks/missing/size-mismatched files fail
// closed so callers never seed or serve a tampered path.
func (m *Manager) Resolve(id string) (Entry, []ResolvedFile, bool) {
	if m == nil || !validID(id) {
		return Entry{}, nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[id]
	if !ok {
		return Entry{}, nil, false
	}
	dir := m.entryDir(id)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Entry{}, nil, false
	}
	files := make([]ResolvedFile, 0, len(entry.Files))
	for _, f := range entry.Files {
		path := filepath.Join(dir, f.Name)
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 || uint64(fi.Size()) != f.Size {
			return Entry{}, nil, false
		}
		files = append(files, ResolvedFile{Name: f.Name, Path: path, Size: f.Size, SHA256: f.SHA256})
	}
	return cloneEntry(entry), files, true
}

// Lookup returns a copy of a cached entry.
func (m *Manager) Lookup(id string) (Entry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	return cloneEntry(e), ok
}

// List returns entries sorted by LastUsed descending then ID.
func (m *Manager) List() []Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Entry, 0, len(m.entries))
	for _, e := range m.entries {
		out = append(out, cloneEntry(e))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastUsed.Equal(out[j].LastUsed) {
			return out[i].LastUsed.After(out[j].LastUsed)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Stats returns metadata-only cache/disk accounting.
func (m *Manager) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	disk, _ := m.statFS(m.root)
	return Stats{
		CacheBytes:     m.totalBytesLocked(),
		Entries:        len(m.entries),
		MaxBytes:       m.maxBytes,
		MaxFreePct:     m.maxFreePct,
		DiskTotalBytes: disk.TotalBytes,
		DiskFreeBytes:  disk.FreeBytes,
	}
}
