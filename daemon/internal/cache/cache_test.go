package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"runtime"
)

func shaHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeSource(t *testing.T, dir, name string, data []byte) SourceFile {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return SourceFile{Name: name, Path: path, SHA256: shaHex(data)}
}

func cacheDirBytes(root string) uint64 {
	var total uint64
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Name() == "index.json" || strings.HasPrefix(d.Name(), ".index") || strings.Contains(path, ".staging-") {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += uint64(info.Size())
		}
		return nil
	})
	return total
}

type fakeDisk struct {
	root     string
	total    uint64
	baseFree uint64
}

func (f *fakeDisk) stat(root string) (DiskStats, error) {
	used := cacheDirBytes(f.root)
	free := uint64(0)
	if f.baseFree > used {
		free = f.baseFree - used
	}
	return DiskStats{TotalBytes: f.total, FreeBytes: free}, nil
}

func TestCacheQuotaLRUEvictionAndTouch(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "cache")
	disk := &fakeDisk{root: root, total: 1000, baseFree: 900}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	m, err := Open(Config{Root: root, MaxBytes: 100, MaxFreePct: 0, Now: func() time.Time { return now }, StatFS: disk.stat})
	if err != nil {
		t.Fatal(err)
	}
	a := writeSource(t, srcDir, "a.bin", []byte(strings.Repeat("a", 40)))
	b := writeSource(t, srcDir, "b.bin", []byte(strings.Repeat("b", 40)))
	c := writeSource(t, srcDir, "c.bin", []byte(strings.Repeat("c", 60)))
	localFile := filepath.Join(dir, "local-model.gguf")
	if err := os.WriteFile(localFile, []byte("user local file"), 0o600); err != nil {
		t.Fatal(err)
	}

	ea, evicted, err := m.AddEntry("entry-a", "man:"+strings.Repeat("ab", 32), []SourceFile{a})
	if err != nil || len(evicted) != 0 || ea.Size != 40 {
		t.Fatalf("add a = %+v evicted=%+v err=%v", ea, evicted, err)
	}
	now = now.Add(time.Minute)
	if _, _, err := m.AddEntry("entry-b", "tile:"+strings.Repeat("cd", 32), []SourceFile{b}); err != nil {
		t.Fatal(err)
	}
	// Touch a so b becomes the LRU eviction candidate.
	now = now.Add(time.Minute)
	if err := m.Touch("entry-a", now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	ec, evicted, err := m.AddEntry("entry-c", "man:"+strings.Repeat("ef", 32), []SourceFile{c})
	if err != nil || ec.Size != 60 {
		t.Fatalf("add c = %+v err=%v", ec, err)
	}
	if len(evicted) != 1 || evicted[0].ID != "entry-b" {
		t.Fatalf("evicted = %+v, want LRU entry-b", evicted)
	}
	if _, ok := m.Lookup("entry-b"); ok {
		t.Fatal("entry-b metadata survived eviction")
	}
	if _, err := os.Stat(filepath.Join(root, "entry-b")); !os.IsNotExist(err) {
		t.Fatalf("entry-b files survived eviction: %v", err)
	}
	if got, err := os.ReadFile(localFile); err != nil || string(got) != "user local file" {
		t.Fatalf("local file touched by cache eviction: %q err=%v", got, err)
	}
	stats := m.Stats()
	if stats.CacheBytes != 100 || stats.Entries != 2 || stats.MaxBytes != 100 {
		t.Fatalf("stats = %+v", stats)
	}
	if got := m.List(); len(got) != 2 || got[0].ID != "entry-c" || got[1].ID != "entry-a" {
		t.Fatalf("list order = %+v", got)
	}
	// Too-large entry rejected before committing.
	big := writeSource(t, srcDir, "big.bin", []byte(strings.Repeat("x", 101)))
	if _, _, err := m.AddEntry("entry-big", "", []SourceFile{big}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize add error = %v", err)
	}
	if _, ok := m.Lookup("entry-big"); ok {
		t.Fatal("oversize entry committed")
	}
	// Persistence and 0600 index.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(root, "index.json"))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("index mode = %v err=%v", info.Mode().Perm(), err)
		}
	}
	reopened, err := Open(Config{Root: root, MaxBytes: 100, MaxFreePct: 0, Now: func() time.Time { return now }, StatFS: disk.stat})
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.List(); len(got) != 2 || got[0].ID != "entry-c" || got[1].ID != "entry-a" {
		t.Fatalf("reopened list = %+v", got)
	}
	removed, err := reopened.Remove("entry-a")
	if err != nil || !removed {
		t.Fatalf("remove = %v err=%v", removed, err)
	}
	if removed, err := reopened.Remove("nope"); err != nil || removed {
		t.Fatalf("remove missing = %v err=%v", removed, err)
	}
}

func TestCacheFreeSpaceReserveEvictsAndRejects(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "cache")
	disk := &fakeDisk{root: root, total: 1000, baseFree: 150}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	m, err := Open(Config{Root: root, MaxBytes: 1000, MaxFreePct: 10, Now: func() time.Time { return now }, StatFS: disk.stat})
	if err != nil {
		t.Fatal(err)
	}
	a := writeSource(t, srcDir, "a.bin", []byte(strings.Repeat("a", 40)))
	if _, _, err := m.AddEntry("entry-a", "", []SourceFile{a}); err != nil {
		t.Fatalf("add a: %v", err)
	}
	now = now.Add(time.Minute)
	b := writeSource(t, srcDir, "b.bin", []byte(strings.Repeat("b", 20)))
	_, evicted, err := m.AddEntry("entry-b", "", []SourceFile{b})
	if err != nil {
		t.Fatalf("add b: %v", err)
	}
	// Adding 20 bytes to 40 cached leaves 90 free (< 100 floor), so LRU a is
	// evicted and b survives.
	if len(evicted) != 1 || evicted[0].ID != "entry-a" {
		t.Fatalf("free-floor evicted = %+v", evicted)
	}
	if _, ok := m.Lookup("entry-b"); !ok {
		t.Fatal("new entry did not survive free-floor eviction")
	}
	// A new entry that cannot fit even after evicting everything is rejected
	// before commit when base free is below the reserve.
	disk.baseFree = 105
	c := writeSource(t, srcDir, "c.bin", []byte(strings.Repeat("c", 10)))
	if _, _, err := m.AddEntry("entry-c", "", []SourceFile{c}); !errors.Is(err, ErrFreeSpaceReserve) {
		t.Fatalf("unmeetable add error = %v", err)
	}
	if _, ok := m.Lookup("entry-c"); ok {
		t.Fatal("unmeetable entry committed")
	}
	// Explicit Enforce evicts all entries when the reserve is breached and
	// reports success if freeing them restores it.
	disk.baseFree = 100
	evicted, err = m.Enforce()
	if err != nil || len(evicted) != 1 || evicted[0].ID != "entry-b" {
		t.Fatalf("enforce = %+v err=%v", evicted, err)
	}
	if stats := m.Stats(); stats.CacheBytes != 0 || stats.Entries != 0 {
		t.Fatalf("stats after enforce = %+v", stats)
	}
}

func TestCacheResolveRejectsTamperedPath(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "cache")
	disk := &fakeDisk{root: root, total: 1000, baseFree: 900}
	m, err := Open(Config{Root: root, MaxBytes: 1000, MaxFreePct: 0, StatFS: disk.stat})
	if err != nil {
		t.Fatal(err)
	}
	file := writeSource(t, srcDir, "slice.bin", []byte("verified-cache"))
	if _, _, err := m.AddEntry("slice-resolve", "", []SourceFile{file}); err != nil {
		t.Fatal(err)
	}
	entry, resolved, ok := m.Resolve("slice-resolve")
	if !ok || entry.ID != "slice-resolve" || len(resolved) != 1 || resolved[0].Name != "slice.bin" || resolved[0].SHA256 != file.SHA256 {
		t.Fatalf("resolve = %+v %+v ok=%v", entry, resolved, ok)
	}
	if _, err := os.Stat(resolved[0].Path); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := m.Resolve("missing"); ok {
		t.Fatal("resolved missing cache entry")
	}
	// Replacing a cached file with a symlink fails closed.
	outside := filepath.Join(dir, "outside")
	if err := os.WriteFile(outside, []byte("verified-cache"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(resolved[0].Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, resolved[0].Path); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := m.Resolve("slice-resolve"); ok {
		t.Fatal("resolved symlinked cache file")
	}
}

func TestCacheValidationHashesAndCorruptIndex(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "cache")
	m, err := Open(Config{Root: root, MaxBytes: 1000, MaxFreePct: 0})
	if err != nil {
		t.Fatal(err)
	}
	good := writeSource(t, srcDir, "good.bin", []byte("good"))
	badHash := good
	badHash.SHA256 = strings.Repeat("00", 32)
	if _, _, err := m.AddEntry("bad-hash", "", []SourceFile{badHash}); err == nil {
		t.Fatal("accepted sha256 mismatch")
	}
	if _, ok := m.Lookup("bad-hash"); ok {
		t.Fatal("mismatched file committed")
	}
	for _, tc := range []struct {
		id string
		sf SourceFile
	}{
		{"../escape", good},
		{"", good},
		{"bad/name", good},
		{".hidden", good},
		{"index.json", good},
		{"ok-id", SourceFile{Name: "../escape", Path: good.Path, SHA256: good.SHA256}},
		{"ok-id", SourceFile{Name: "good.bin", Path: good.Path, SHA256: "nothex"}},
	} {
		if _, _, err := m.AddEntry(tc.id, "", []SourceFile{tc.sf}); err == nil {
			t.Fatalf("accepted invalid cache add %+v", tc)
		}
	}
	if _, _, err := m.AddEntry("good", "badref", []SourceFile{good}); err == nil {
		t.Fatal("accepted invalid manifest ref")
	}
	// Missing file metadata is dropped on reopen; malformed/insecure index
	// fails closed.
	if _, _, err := m.AddEntry("good", "", []SourceFile{good}); err != nil {
		t.Fatal(err)
	}
	entryDir := filepath.Join(root, "good")
	// A symlink in place of a cached file is treated as missing/stale.
	if err := os.Remove(filepath.Join(entryDir, "good.bin")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside")
	if err := os.WriteFile(outside, []byte("good"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(entryDir, "good.bin")); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(Config{Root: root, MaxBytes: 1000, MaxFreePct: 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Lookup("good"); ok {
		t.Fatal("symlinked cache file was retained")
	}

	idx := filepath.Join(root, "index.json")
	if err := os.WriteFile(idx, []byte(`{"schema":0,"entries":[],"extra":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Config{Root: root}); err == nil {
		t.Fatal("loaded index with unknown field")
	}
	if err := os.WriteFile(idx, []byte(`{"schema":1,"entries":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Config{Root: root}); err == nil {
		t.Fatal("loaded unsupported index schema")
	}
	// Malformed duplicate entry IDs fail closed.
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	entry := Entry{
		ID: "dup-id", Files: []File{{Name: "good.bin", Size: 4, SHA256: good.SHA256}},
		Size: 4, CreatedAt: now, LastUsed: now,
	}
	raw, err := json.Marshal(indexRecord{Schema: SchemaVersion, Entries: []Entry{entry, entry}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idx, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Config{Root: root}); err == nil {
		t.Fatal("loaded index with duplicate entry ids")
	}
	// Group/world-readable index fails closed.
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(idx, []byte(`{"schema":0,"entries":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(idx, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(Config{Root: root}); err == nil {
			t.Fatal("loaded group/world-readable cache index")
		}
	}
}

func TestCachePruneOlderThanRetentionHygiene(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "cache")
	disk := &fakeDisk{root: root, total: 2000, baseFree: 1900}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	m, err := Open(Config{Root: root, MaxBytes: 1000, MaxFreePct: 0, Now: func() time.Time { return now }, StatFS: disk.stat})
	if err != nil {
		t.Fatal(err)
	}
	a := writeSource(t, srcDir, "a.bin", []byte(strings.Repeat("a", 20)))
	b := writeSource(t, srcDir, "b.bin", []byte(strings.Repeat("b", 20)))
	if _, _, err := m.AddEntry("old", "man:"+strings.Repeat("aa", 32), []SourceFile{a}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	if _, _, err := m.AddEntry("keep", "man:"+strings.Repeat("bb", 32), []SourceFile{b}); err != nil {
		t.Fatal(err)
	}
	// User local file outside cache must never be touched.
	local := filepath.Join(dir, "local.gguf")
	if err := os.WriteFile(local, []byte("local model"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(6 * 24 * time.Hour)
	evicted, err := m.PruneOlderThan(7 * 24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(evicted) != 1 || evicted[0].ID != "old" {
		t.Fatalf("prune evicted = %+v", evicted)
	}
	if _, ok := m.Lookup("old"); ok {
		t.Fatal("old entry survived prune")
	}
	if _, ok := m.Lookup("keep"); !ok {
		t.Fatal("keep entry was pruned")
	}
	if _, err := os.Stat(filepath.Join(root, "old")); !os.IsNotExist(err) {
		t.Fatalf("old entry dir survived: %v", err)
	}
	if got, err := os.ReadFile(local); err != nil || string(got) != "local model" {
		t.Fatalf("local file touched: %q err=%v", got, err)
	}
	if evicted, err := m.PruneOlderThan(7 * 24 * time.Hour); err != nil || len(evicted) != 0 {
		t.Fatalf("second prune = %+v err=%v", evicted, err)
	}
	if _, err := m.PruneOlderThan(0); !errors.Is(err, ErrInvalidRetention) {
		t.Fatalf("zero retention error = %v", err)
	}
}

func sliceManifestFixture(t *testing.T) (*manifest.Manifest, map[string][]byte) {
	t.Helper()
	embed := []byte("embed-bytes")
	head := []byte("head-bytes-123")
	hash := func(b []byte) string { return shaHex(b) }
	tok := &manifest.TokenizerSpec{
		Format: manifest.TokenizerFormatHFBPE, TokenizerPath: "tokenizer.json", TemplatePath: "tokenizer_config.json",
		TemplateHash: "sha256:" + strings.Repeat("b", 64),
		Files: []manifest.File{
			{Path: "tokenizer.json", Size: 1, SHA256: strings.Repeat("c", 64), Sources: []string{"https://huggingface.co/x/tokenizer.json"}},
			{Path: "tokenizer_config.json", Size: 1, SHA256: strings.Repeat("d", 64), Sources: []string{"https://huggingface.co/x/tokenizer_config.json"}},
		},
	}
	seq := []pipeline.ShapeDim{{Sequence: true}}
	m := &manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: "org/pipeline", Family: "Test", Arch: "test", Params: 1, ContextMax: 1024},
		Variant: manifest.VariantInfo{Format: pipeline.VariantFormat, Name: "onnx", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files: []manifest.File{
			{Path: "embed.onnx", Size: uint64(len(embed)), SHA256: hash(embed), Sources: []string{"https://huggingface.co/x/embed.onnx"}},
			{Path: "head.onnx", Size: uint64(len(head)), SHA256: hash(head), Sources: []string{"https://huggingface.co/x/head.onnx"}},
		},
		Tiles: []manifest.Tile{
			{Role: "embed", File: 0, Offset: 0, Length: uint64(len(embed)), ID: "tile:" + strings.Repeat("1", 64)},
			{Role: "head", File: 1, Offset: 0, Length: uint64(len(head)), ID: "tile:" + strings.Repeat("2", 64)},
		},
		License: manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true}, ContentLabels: []string{"general"},
		Tokenizer: tok,
		Pipeline: &pipeline.Descriptor{
			Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat, AllowedCompression: []string{"none"},
			Stages: []pipeline.Stage{
				{ID: "embed", GraphFile: "embed.onnx",
					Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: seq}},
					Outputs: []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: seq}},
					Ops:     []string{"Gather"}, MaxBatch: 4, ContextMax: 1024},
				{ID: "head", GraphFile: "head.onnx",
					Inputs:  []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: seq}},
					Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: seq}},
					Ops:     []string{"MatMul"}, MaxBatch: 4, ContextMax: 1024},
			},
			Edges: []pipeline.Edge{{From: "embed", To: "head"}},
		},
	}
	if err := manifest.Validate(m); err != nil {
		t.Fatalf("slice manifest invalid: %v", err)
	}
	return m, map[string][]byte{"embed.onnx": embed, "head.onnx": head}
}

func TestCachePopulateSliceIdempotenceAndFailClosed(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mf, contents := sliceManifestFixture(t)
	paths := map[string]string{}
	for name, data := range contents {
		path := filepath.Join(srcDir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		paths[name] = path
	}
	digest, err := manifest.Digest(mf)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "cache")
	disk := &fakeDisk{root: root, total: 10000, baseFree: 8000}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	mgr, err := Open(Config{Root: root, MaxBytes: 10000, MaxFreePct: 0, Now: func() time.Time { return now }, StatFS: disk.stat})
	if err != nil {
		t.Fatal(err)
	}
	entry, evicted, err := mgr.PopulateSlice(mf, "embed", paths)
	if err != nil || len(evicted) != 0 {
		t.Fatalf("populate embed = %+v evicted=%+v err=%v", entry, evicted, err)
	}
	if entry.ID != SliceEntryID(digest, "embed") || entry.Manifest != digest ||
		len(entry.Files) != 1 || entry.Files[0].Name != "embed.onnx" || entry.Files[0].Size != uint64(len(contents["embed.onnx"])) ||
		entry.CreatedAt != now || entry.LastUsed != now {
		t.Fatalf("slice entry = %+v", entry)
	}
	resolvedEntry, resolved, ok := mgr.Resolve(entry.ID)
	if !ok || resolvedEntry.ID != entry.ID || len(resolved) != 1 ||
		resolved[0].Name != "embed.onnx" || resolved[0].SHA256 != entry.Files[0].SHA256 {
		t.Fatalf("resolved slice = %+v %+v ok=%v", resolvedEntry, resolved, ok)
	}
	got, err := os.ReadFile(resolved[0].Path)
	if err != nil || string(got) != string(contents["embed.onnx"]) {
		t.Fatalf("cached slice bytes = %q err=%v", got, err)
	}
	// Idempotent repeat reuses the entry and touches LastUsed without copying.
	now = now.Add(time.Minute)
	again, evicted, err := mgr.PopulateSlice(mf, "embed", paths)
	if err != nil || len(evicted) != 0 || again.ID != entry.ID || !again.LastUsed.After(entry.LastUsed) ||
		again.CreatedAt != entry.CreatedAt {
		t.Fatalf("repeat populate = %+v evicted=%+v err=%v", again, evicted, err)
	}
	// Whole-model population includes all manifest files.
	all, _, err := mgr.PopulateSlice(mf, "", paths)
	if err != nil || len(all.Files) != 2 || all.Manifest != digest {
		t.Fatalf("populate whole = %+v err=%v", all, err)
	}
	// Unknown stage, missing paths, symlink source and wrong bytes fail closed.
	if _, _, err := mgr.PopulateSlice(mf, "missing", paths); !errors.Is(err, ErrSliceUnavailable) {
		t.Fatalf("missing stage error = %v", err)
	}
	if _, _, err := mgr.PopulateSlice(mf, "head", map[string]string{}); !errors.Is(err, ErrSliceUnavailable) {
		t.Fatalf("missing path error = %v", err)
	}
	badPath := filepath.Join(srcDir, "bad.onnx")
	if err := os.WriteFile(badPath, []byte("head-bytes-999"), 0o600); err != nil {
		t.Fatal(err)
	}
	badPaths := map[string]string{"head.onnx": badPath}
	if _, _, err := mgr.PopulateSlice(mf, "head", badPaths); err == nil {
		t.Fatal("accepted wrong-head bytes")
	}
	symlinkPath := filepath.Join(srcDir, "link.onnx")
	if err := os.Symlink(paths["head.onnx"], symlinkPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mgr.PopulateSlice(mf, "head", map[string]string{"head.onnx": symlinkPath}); !errors.Is(err, ErrSliceUnavailable) {
		t.Fatalf("symlink source error = %v", err)
	}
	// Quota refusal does not commit or corrupt existing entries.
	tiny, err := Open(Config{Root: filepath.Join(dir, "tiny"), MaxBytes: 4, MaxFreePct: 0, StatFS: disk.stat})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tiny.PopulateSlice(mf, "embed", paths); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("small quota error = %v", err)
	}
	if _, ok := mgr.Lookup(entry.ID); !ok {
		t.Fatal("existing entry disappeared after failed populate")
	}
}
