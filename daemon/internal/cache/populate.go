package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

var (
	// ErrSliceUnavailable reports a manifest stage slice that cannot be
	// resolved or verified from the supplied local files.
	ErrSliceUnavailable = errors.New("cache: donor slice unavailable")
)

// ManifestSliceFiles returns the manifest files belonging to one pipeline
// stage (graph + weight files) or the whole manifest when stageID is empty.
func ManifestSliceFiles(m *manifest.Manifest, stageID string) ([]manifest.File, error) {
	if m == nil {
		return nil, ErrSliceUnavailable
	}
	if err := manifest.Validate(m); err != nil {
		return nil, ErrSliceUnavailable
	}
	if stageID == "" {
		return append([]manifest.File(nil), m.Files...), nil
	}
	if m.Pipeline == nil {
		return nil, ErrSliceUnavailable
	}
	stageIndex := -1
	for i := range m.Pipeline.Stages {
		if m.Pipeline.Stages[i].ID == stageID {
			stageIndex = i
			break
		}
	}
	if stageIndex < 0 {
		return nil, ErrSliceUnavailable
	}
	stage := m.Pipeline.Stages[stageIndex]
	byPath := make(map[string]manifest.File, len(m.Files))
	for _, f := range m.Files {
		byPath[f.Path] = f
	}
	names := append([]string{stage.GraphFile}, stage.WeightFiles...)
	seen := map[string]bool{}
	out := make([]manifest.File, 0, len(names))
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		f, ok := byPath[name]
		if !ok {
			return nil, ErrSliceUnavailable
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil, ErrSliceUnavailable
	}
	return out, nil
}

// SliceEntryID derives a stable cache entry id from the signed manifest digest
// and optional pipeline stage id. Empty stageID means the whole manifest.
func SliceEntryID(manifestRef, stageID string) string {
	sum := sha256.Sum256([]byte(manifestRef + "\x00" + stageID))
	return "slice-" + hex.EncodeToString(sum[:16])
}

func (m *Manager) sliceEntryMatches(entry Entry, manifestRef string, files []manifest.File) bool {
	if entry.Manifest != manifestRef || len(entry.Files) != len(files) {
		return false
	}
	for i, f := range files {
		ef := entry.Files[i]
		if ef.Name != f.Path || ef.Size != f.Size || ef.SHA256 != f.SHA256 {
			return false
		}
	}
	return true
}

// PopulateSlice copies verified local files for one manifest stage slice (or
// the whole manifest when stageID is empty) into the donor cache. The entry
// id is deterministic; a matching verified entry is reused and touched
// instead of recopied. Quota/free-space enforcement is delegated to AddEntry.
func (m *Manager) PopulateSlice(mf *manifest.Manifest, stageID string, paths map[string]string) (Entry, []Entry, error) {
	if m == nil || mf == nil {
		return Entry{}, nil, ErrSliceUnavailable
	}
	files, err := ManifestSliceFiles(mf, stageID)
	if err != nil {
		return Entry{}, nil, err
	}
	digest, err := manifest.Digest(mf)
	if err != nil {
		return Entry{}, nil, ErrSliceUnavailable
	}
	sources := make([]SourceFile, 0, len(files))
	for _, f := range files {
		path := paths[f.Path]
		if path == "" {
			return Entry{}, nil, ErrSliceUnavailable
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || uint64(info.Size()) != f.Size {
			return Entry{}, nil, ErrSliceUnavailable
		}
		sources = append(sources, SourceFile{Name: f.Path, Path: path, SHA256: f.SHA256})
	}
	id := SliceEntryID(digest, stageID)
	m.populateMu.Lock()
	defer m.populateMu.Unlock()
	if existing, ok := m.Lookup(id); ok && m.sliceEntryMatches(existing, digest, files) {
		if _, _, ok := m.Resolve(id); ok {
			if err := m.Touch(id, m.now()); err != nil {
				return Entry{}, nil, err
			}
			existing, _ = m.Lookup(id)
			return existing, nil, nil
		}
	}
	entry, evicted, err := m.AddEntry(id, digest, sources)
	if err != nil {
		if errors.Is(err, ErrTooLarge) || errors.Is(err, ErrFreeSpaceReserve) {
			return Entry{}, evicted, err
		}
		return Entry{}, evicted, fmt.Errorf("%w: verification failed", ErrSliceUnavailable)
	}
	return entry, evicted, nil
}
