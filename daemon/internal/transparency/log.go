package transparency

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

const (
	logFileVersion = 1
	MaxLogLeaves   = 1 << 18
	maxLogFileSize = 16 << 20
)

var (
	ErrInvalidLog = errors.New("transparency: invalid local log")
	ErrDuplicate  = errors.New("transparency: manifest already in log")
	ErrNotFound   = errors.New("transparency: manifest not in log")
)

type logLeaf struct {
	Manifest string    `json:"manifest"`
	AddedAt  time.Time `json:"added_at"`
}

type logFile struct {
	Version int       `json:"version"`
	Leaves  []logLeaf `json:"leaves"`
}

// LocalLog is an append-only local transparency log of manifest digests used
// to produce signed checkpoints and inclusion proofs. It stores metadata only
// (manifest digests and timestamps) in a strict 0600 file inside its dir.
type LocalLog struct {
	mu     sync.Mutex
	dir    string
	path   string
	leaves []logLeaf
	hashes [][32]byte
	index  map[string]uint64
}

// OpenLocalLog loads or creates a local log directory (0700, log.json 0600).
func OpenLocalLog(dir string) (*LocalLog, error) {
	if dir == "" {
		return nil, ErrInvalidLog
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrInvalidLog
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	l := &LocalLog{dir: dir, path: filepath.Join(dir, "log.json"), index: map[string]uint64{}}
	fi, err := os.Lstat(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || !securefile.Private(l.path, fi) || fi.Size() > maxLogFileSize {
		return nil, ErrInvalidLog
	}
	raw, err := os.ReadFile(l.path)
	if err != nil {
		return nil, err
	}
	var f logFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, ErrInvalidLog
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidLog
	}
	if f.Version != logFileVersion || len(f.Leaves) > MaxLogLeaves {
		return nil, ErrInvalidLog
	}
	for _, leaf := range f.Leaves {
		if !manifestRE.MatchString(leaf.Manifest) || leaf.AddedAt.IsZero() {
			return nil, ErrInvalidLog
		}
		if _, dup := l.index[leaf.Manifest]; dup {
			return nil, ErrInvalidLog
		}
		hash, err := ManifestLeafHash(leaf.Manifest)
		if err != nil {
			return nil, ErrInvalidLog
		}
		l.index[leaf.Manifest] = uint64(len(l.leaves))
		l.leaves = append(l.leaves, leaf)
		l.hashes = append(l.hashes, hash)
	}
	return l, nil
}

func (l *LocalLog) saveLocked() error {
	raw, err := json.MarshalIndent(logFile{Version: logFileVersion, Leaves: l.leaves}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(raw) > maxLogFileSize {
		return ErrInvalidLog
	}
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := securefile.Restrict(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, l.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return securefile.Restrict(l.path)
}

// Append adds one manifest digest at the end of the log and persists it.
func (l *LocalLog) Append(manifestDigest string, now time.Time) (uint64, error) {
	if l == nil || !manifestRE.MatchString(manifestDigest) {
		return 0, ErrInvalidLog
	}
	if now.IsZero() {
		now = time.Now()
	}
	hash, err := ManifestLeafHash(manifestDigest)
	if err != nil {
		return 0, ErrInvalidLog
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, dup := l.index[manifestDigest]; dup {
		return 0, ErrDuplicate
	}
	if len(l.leaves) >= MaxLogLeaves {
		return 0, ErrInvalidLog
	}
	idx := uint64(len(l.leaves))
	l.leaves = append(l.leaves, logLeaf{Manifest: manifestDigest, AddedAt: now.UTC()})
	l.hashes = append(l.hashes, hash)
	l.index[manifestDigest] = idx
	if err := l.saveLocked(); err != nil {
		delete(l.index, manifestDigest)
		l.leaves = l.leaves[:len(l.leaves)-1]
		l.hashes = l.hashes[:len(l.hashes)-1]
		return 0, err
	}
	return idx, nil
}

// TreeSize returns the number of leaves.
func (l *LocalLog) TreeSize() uint64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return uint64(len(l.leaves))
}

// Index returns the leaf index of a manifest digest.
func (l *LocalLog) Index(manifestDigest string) (uint64, bool) {
	if l == nil {
		return 0, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	idx, ok := l.index[manifestDigest]
	return idx, ok
}

func merkleRoot(leaves [][32]byte) [32]byte {
	if len(leaves) == 1 {
		return leaves[0]
	}
	k := 1
	for k*2 < len(leaves) {
		k *= 2
	}
	return NodeHash(merkleRoot(leaves[:k]), merkleRoot(leaves[k:]))
}

func merkleProof(leaves [][32]byte, index int) [][32]byte {
	if len(leaves) == 1 {
		return nil
	}
	k := 1
	for k*2 < len(leaves) {
		k *= 2
	}
	if index < k {
		proof := merkleProof(leaves[:k], index)
		return append(proof, merkleRoot(leaves[k:]))
	}
	proof := merkleProof(leaves[k:], index-k)
	return append(proof, merkleRoot(leaves[:k]))
}

// RootHash returns the RFC 6962 Merkle root of the current tree.
func (l *LocalLog) RootHash() ([32]byte, error) {
	var zero [32]byte
	if l == nil {
		return zero, ErrInvalidLog
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hashes) == 0 {
		return zero, ErrInvalidLog
	}
	return merkleRoot(l.hashes), nil
}

// InclusionProof returns the leaf index, tree size, root hash and sibling
// hashes (leaf-to-root uppercase/lowercase hex) for a manifest digest.
func (l *LocalLog) InclusionProof(manifestDigest string) (uint64, uint64, string, []string, error) {
	if l == nil {
		return 0, 0, "", nil, ErrInvalidLog
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	idx, ok := l.index[manifestDigest]
	if !ok {
		return 0, 0, "", nil, ErrNotFound
	}
	if len(l.hashes) == 0 {
		return 0, 0, "", nil, ErrInvalidLog
	}
	root := merkleRoot(l.hashes)
	proof := merkleProof(l.hashes, int(idx))
	hashes := make([]string, len(proof))
	for i, h := range proof {
		hashes[i] = hex.EncodeToString(h[:])
	}
	return idx, uint64(len(l.hashes)), hex.EncodeToString(root[:]), hashes, nil
}

// ProofBundle creates a signed checkpoint and strict inclusion-proof bundle
// for manifestDigest using signer as the pinned log key.
func (l *LocalLog) ProofBundle(manifestDigest, logID, origin string, signer *provenance.Signer, now time.Time, ttl time.Duration) (*ManifestInclusionProof, error) {
	if l == nil || signer == nil {
		return nil, ErrInvalidLog
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if ttl <= 0 {
		ttl = time.Hour
	}
	idx, size, rootHex, hashes, err := l.InclusionProof(manifestDigest)
	if err != nil {
		return nil, err
	}
	if ttl > MaxCheckpointTTL {
		return nil, ErrInvalidLog
	}
	cp := Checkpoint{
		V: SchemaVersion, LogID: logID, Origin: origin, TreeSize: size, RootHash: rootHex,
		IssuedAt: now, ExpiresAt: now.Add(ttl),
	}
	if err := ValidateCheckpoint(&cp); err != nil {
		return nil, ErrInvalidLog
	}
	env, err := SignCheckpoint(signer, &cp)
	if err != nil {
		return nil, err
	}
	bundle := &ManifestInclusionProof{
		Schema: SchemaVersion, LogID: logID, Manifest: manifestDigest,
		LeafIndex: idx, TreeSize: size, Hashes: hashes, Checkpoint: env,
	}
	if err := ValidateProofBundle(bundle); err != nil {
		return nil, err
	}
	return bundle, nil
}
