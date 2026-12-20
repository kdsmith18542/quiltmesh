// Package transparency implements the client-side transparency-log acceptance
// primitives from SPEC §4.1/§5 step 3: RFC 6962-style Merkle inclusion proofs,
// hybrid-signed checkpoints, pinned log roots and strict proof-bundle parsing.
// The public Rekor SPIKE (S7) and production log deployment remain separate
// operational steps; these primitives let a client fail closed on an untrusted
// root, bad signature, expired checkpoint or tampered inclusion path.
package transparency

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

const (
	SchemaVersion         = 0
	CheckpointPayloadType = "application/vnd.quiltmesh.transparency.checkpoint+json; v=0"
	MaxCheckpointTTL      = 7 * 24 * time.Hour
	MaxClockSkew          = 5 * time.Minute
	maxRootsFileBytes     = 1 << 20
	maxProofBytes         = 8 << 20
	maxProofHashes        = 64
)

var (
	ErrUntrustedLog          = errors.New("transparency log is not pinned/trusted")
	ErrCheckpointExpired     = errors.New("transparency checkpoint expired")
	ErrCheckpointNotYetValid = errors.New("transparency checkpoint not yet valid")
	ErrInvalidRoots          = errors.New("invalid transparency log roots")
	ErrInvalidProofBundle    = errors.New("invalid transparency proof bundle")
	ErrInclusionProof        = errors.New("invalid transparency inclusion proof")
)

var (
	sha256HexRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	manifestRE  = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	logIDRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	rootNameRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._/-]{0,63}$`)
	originRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._/:-]{0,255}$`)
)

// LogRoot is one pinned transparency-log trust root.
type LogRoot struct {
	Name   string                `json:"name"`
	LogID  string                `json:"log_id"`
	Origin string                `json:"origin"`
	Keys   provenance.SignerKeys `json:"keys"`
}

// ValidateRoot checks one pinned log root record.
func ValidateRoot(r LogRoot) error {
	if !rootNameRE.MatchString(r.Name) {
		return fmt.Errorf("%w: invalid root name", ErrInvalidRoots)
	}
	if !logIDRE.MatchString(r.LogID) {
		return fmt.Errorf("%w: invalid log_id", ErrInvalidRoots)
	}
	if !originRE.MatchString(r.Origin) {
		return fmt.Errorf("%w: invalid origin", ErrInvalidRoots)
	}
	if err := provenance.ValidateSignerKeys(r.Keys); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRoots, err)
	}
	return nil
}

// ParseRoots parses a strict pinned-log-roots JSON document:
//
//	{"schema":0,"logs":[{"name":"project","log_id":"project-log",
//	 "origin":"project/quiltmesh/transparency/v0","keys":{...}}]}
func ParseRoots(raw []byte) ([]LogRoot, error) {
	if len(raw) > maxRootsFileBytes {
		return nil, fmt.Errorf("%w: file too large", ErrInvalidRoots)
	}
	var f struct {
		Schema int       `json:"schema"`
		Logs   []LogRoot `json:"logs"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%w: invalid JSON", ErrInvalidRoots)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing data", ErrInvalidRoots)
	}
	if f.Schema != SchemaVersion {
		return nil, fmt.Errorf("%w: unsupported schema %d", ErrInvalidRoots, f.Schema)
	}
	if len(f.Logs) == 0 {
		return nil, fmt.Errorf("%w: no logs", ErrInvalidRoots)
	}
	names := map[string]bool{}
	ids := map[string]bool{}
	keys := map[provenance.SignerKeys]bool{}
	out := make([]LogRoot, 0, len(f.Logs))
	for i, r := range f.Logs {
		if err := ValidateRoot(r); err != nil {
			return nil, fmt.Errorf("log %d: %w", i, err)
		}
		if names[r.Name] || ids[r.LogID] || keys[r.Keys] {
			return nil, fmt.Errorf("%w: duplicate log root", ErrInvalidRoots)
		}
		names[r.Name] = true
		ids[r.LogID] = true
		keys[r.Keys] = true
		out = append(out, r)
	}
	return out, nil
}

// LoadRootsFile reads and validates pinned transparency-log roots.
func LoadRootsFile(path string) ([]LogRoot, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%w: empty roots path", ErrInvalidRoots)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: roots must be a regular file", ErrInvalidRoots)
	}
	if info.Size() > maxRootsFileBytes {
		return nil, fmt.Errorf("%w: roots file too large", ErrInvalidRoots)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseRoots(raw)
}

// Checkpoint is a signed tree head over a transparency log. RootHash is the
// lowercase hex Merkle root.
type Checkpoint struct {
	V         int       `json:"v"`
	LogID     string    `json:"log_id"`
	Origin    string    `json:"origin"`
	TreeSize  uint64    `json:"tree_size"`
	RootHash  string    `json:"root_hash"`
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// VerifiedCheckpoint is a checkpoint whose hybrid signatures, canonical
// payload, pinned root, log identity/origin, expiry and size bounds checked.
type VerifiedCheckpoint struct {
	Checkpoint Checkpoint
	Root       LogRoot
	RootHash   [32]byte
}

// ValidateCheckpoint checks structural and lifetime bounds.
func ValidateCheckpoint(c *Checkpoint) error {
	if c == nil {
		return errors.New("nil transparency checkpoint")
	}
	if c.V != SchemaVersion {
		return fmt.Errorf("unsupported transparency checkpoint version %d", c.V)
	}
	if !logIDRE.MatchString(c.LogID) {
		return errors.New("invalid checkpoint log_id")
	}
	if !originRE.MatchString(c.Origin) {
		return errors.New("invalid checkpoint origin")
	}
	if c.TreeSize == 0 {
		return errors.New("checkpoint tree_size must be positive")
	}
	if _, err := parseHash(c.RootHash); err != nil {
		return errors.New("invalid checkpoint root_hash")
	}
	if c.IssuedAt.IsZero() || c.ExpiresAt.IsZero() {
		return errors.New("checkpoint issued_at and expires_at are required")
	}
	if !c.ExpiresAt.After(c.IssuedAt) {
		return errors.New("checkpoint expires_at must be after issued_at")
	}
	if c.ExpiresAt.Sub(c.IssuedAt) > MaxCheckpointTTL {
		return fmt.Errorf("checkpoint lifetime exceeds %s", MaxCheckpointTTL)
	}
	return nil
}

// SignCheckpoint signs a canonical checkpoint with a hybrid log signer.
func SignCheckpoint(s *provenance.Signer, c *Checkpoint) (*provenance.Envelope, error) {
	if err := ValidateCheckpoint(c); err != nil {
		return nil, err
	}
	payload, err := manifest.CanonicalJSON(c)
	if err != nil {
		return nil, err
	}
	return s.Sign(CheckpointPayloadType, payload)
}

// VerifyCheckpoint verifies hybrid signatures, canonical payload, pinned log
// root, log_id/origin binding and strict expiry at now.
func VerifyCheckpoint(env *provenance.Envelope, roots []LogRoot, now time.Time) (*VerifiedCheckpoint, error) {
	if len(roots) == 0 {
		return nil, fmt.Errorf("%w: no pinned log roots", ErrUntrustedLog)
	}
	if now.IsZero() {
		now = time.Now()
	}
	verified, err := provenance.VerifyEnvelope(env, CheckpointPayloadType)
	if err != nil {
		return nil, err
	}
	var cp Checkpoint
	if err := json.Unmarshal(verified.Payload, &cp); err != nil {
		return nil, errors.New("decode transparency checkpoint")
	}
	canonical, err := manifest.CanonicalJSON(&cp)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, verified.Payload) {
		return nil, provenance.ErrCanonicalMismatch
	}
	if err := ValidateCheckpoint(&cp); err != nil {
		return nil, err
	}
	if !cp.ExpiresAt.After(now) {
		return nil, ErrCheckpointExpired
	}
	if cp.IssuedAt.After(now.Add(MaxClockSkew)) {
		return nil, ErrCheckpointNotYetValid
	}
	var matched *LogRoot
	for i := range roots {
		r := roots[i]
		if r.LogID == cp.LogID && r.Origin == cp.Origin && verified.HasSigner(r.Keys) {
			matched = &roots[i]
			break
		}
	}
	if matched == nil {
		return nil, ErrUntrustedLog
	}
	rootHash, err := parseHash(cp.RootHash)
	if err != nil {
		return nil, errors.New("invalid checkpoint root_hash")
	}
	return &VerifiedCheckpoint{Checkpoint: cp, Root: *matched, RootHash: rootHash}, nil
}

func parseHash(s string) ([32]byte, error) {
	var out [32]byte
	if !sha256HexRE.MatchString(s) || strings.ToLower(s) != s {
		return out, errors.New("hash must be 64 lowercase hex characters")
	}
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != 32 {
		return out, errors.New("invalid hash")
	}
	copy(out[:], raw)
	return out, nil
}

// LeafHash is RFC 6962 leaf hashing: SHA256(0x00 || data).
func LeafHash(data []byte) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte{0x00})
	_, _ = h.Write(data)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// NodeHash is RFC 6962 internal-node hashing: SHA256(0x01 || left || right).
func NodeHash(left, right [32]byte) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte{0x01})
	_, _ = h.Write(left[:])
	_, _ = h.Write(right[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// ManifestLeafHash hashes the canonical leaf record for a signed manifest
// digest ("man:<hex>" ASCII bytes) with RFC 6962 leaf framing.
func ManifestLeafHash(digest string) ([32]byte, error) {
	var zero [32]byte
	if !manifestRE.MatchString(digest) {
		return zero, errors.New("invalid manifest digest")
	}
	return LeafHash([]byte(digest)), nil
}

// VerifyInclusion verifies an RFC 6962 Merkle inclusion proof for leafHash at
// leafIndex in a tree of treeSize leaves with the given rootHash and sibling
// hashes in leaf-to-root order.
func VerifyInclusion(leafHash, rootHash [32]byte, leafIndex, treeSize uint64, proof [][32]byte) error {
	if treeSize == 0 || leafIndex >= treeSize {
		return ErrInclusionProof
	}
	if len(proof) > maxProofHashes {
		return ErrInclusionProof
	}
	fn := leafIndex
	sn := treeSize - 1
	r := leafHash
	for _, p := range proof {
		if sn == 0 {
			return ErrInclusionProof
		}
		if fn&1 == 1 || fn == sn {
			r = NodeHash(p, r)
			for fn&1 == 0 && fn != 0 {
				fn >>= 1
				sn >>= 1
			}
		} else {
			r = NodeHash(r, p)
		}
		fn >>= 1
		sn >>= 1
	}
	if sn != 0 {
		return ErrInclusionProof
	}
	if subtle.ConstantTimeCompare(r[:], rootHash[:]) != 1 {
		return ErrInclusionProof
	}
	return nil
}

// ManifestInclusionProof is the JSON proof bundle carried next to a signed
// manifest envelope (propagated outside the signed payload). Checkpoint is the
// hybrid-signed tree head that binds the inclusion path to a pinned log.
type ManifestInclusionProof struct {
	Schema     int                  `json:"schema"`
	LogID      string               `json:"log_id"`
	Manifest   string               `json:"manifest"`
	LeafIndex  uint64               `json:"leaf_index"`
	TreeSize   uint64               `json:"tree_size"`
	Hashes     []string             `json:"hashes,omitempty"`
	Checkpoint *provenance.Envelope `json:"checkpoint"`
}

// ValidateProofBundle checks fixed fields, bounds and hex encodings without
// verifying signatures/checkpoint freshness.
func ValidateProofBundle(p *ManifestInclusionProof) error {
	if p == nil {
		return fmt.Errorf("%w: nil proof", ErrInvalidProofBundle)
	}
	if p.Schema != SchemaVersion {
		return fmt.Errorf("%w: unsupported schema %d", ErrInvalidProofBundle, p.Schema)
	}
	if !logIDRE.MatchString(p.LogID) {
		return fmt.Errorf("%w: invalid log_id", ErrInvalidProofBundle)
	}
	if !manifestRE.MatchString(p.Manifest) {
		return fmt.Errorf("%w: invalid manifest digest", ErrInvalidProofBundle)
	}
	if p.Checkpoint == nil {
		return fmt.Errorf("%w: missing checkpoint", ErrInvalidProofBundle)
	}
	if p.Checkpoint.PayloadType != CheckpointPayloadType || p.Checkpoint.Payload == "" || len(p.Checkpoint.Signatures) == 0 {
		return fmt.Errorf("%w: malformed checkpoint envelope", ErrInvalidProofBundle)
	}
	if p.TreeSize == 0 || p.LeafIndex >= p.TreeSize {
		return fmt.Errorf("%w: invalid leaf_index/tree_size", ErrInvalidProofBundle)
	}
	if len(p.Hashes) > maxProofHashes {
		return fmt.Errorf("%w: too many proof hashes", ErrInvalidProofBundle)
	}
	for _, h := range p.Hashes {
		if _, err := parseHash(h); err != nil {
			return fmt.Errorf("%w: invalid inclusion hash", ErrInvalidProofBundle)
		}
	}
	return nil
}

// DecodeProof strict-decodes a proof bundle; unknown fields, trailing JSON
// and oversized bundles fail closed.
func DecodeProof(raw []byte) (*ManifestInclusionProof, error) {
	if len(raw) > maxProofBytes {
		return nil, fmt.Errorf("%w: proof too large", ErrInvalidProofBundle)
	}
	var p ManifestInclusionProof
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%w: invalid JSON", ErrInvalidProofBundle)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing data", ErrInvalidProofBundle)
	}
	if err := ValidateProofBundle(&p); err != nil {
		return nil, err
	}
	return &p, nil
}

// VerifyManifestProof verifies a proof bundle against expectedManifest (if
// non-empty), pinned log roots and now. The checkpoint must be unexpired and
// signer-pinned, match the bundle's log_id and tree_size, and the inclusion
// path must prove the manifest leaf digest under the checkpoint root.
func VerifyManifestProof(p *ManifestInclusionProof, expectedManifest string, roots []LogRoot, now time.Time) error {
	if err := ValidateProofBundle(p); err != nil {
		return err
	}
	if expectedManifest != "" {
		if !manifestRE.MatchString(expectedManifest) {
			return errors.New("invalid expected manifest digest")
		}
		if p.Manifest != expectedManifest {
			return fmt.Errorf("%w: manifest digest mismatch", ErrInclusionProof)
		}
	}
	verified, err := VerifyCheckpoint(p.Checkpoint, roots, now)
	if err != nil {
		return err
	}
	if verified.Checkpoint.LogID != p.LogID || verified.Checkpoint.TreeSize != p.TreeSize {
		return fmt.Errorf("%w: checkpoint does not match proof bundle", ErrInclusionProof)
	}
	leaf, err := ManifestLeafHash(p.Manifest)
	if err != nil {
		return err
	}
	hashes := make([][32]byte, 0, len(p.Hashes))
	for _, h := range p.Hashes {
		parsed, err := parseHash(h)
		if err != nil {
			return fmt.Errorf("%w: invalid inclusion hash", ErrInclusionProof)
		}
		hashes = append(hashes, parsed)
	}
	if err := VerifyInclusion(leaf, verified.RootHash, p.LeafIndex, p.TreeSize, hashes); err != nil {
		return err
	}
	return nil
}

// VerifyManifestProofFile reads a strict proof bundle from path and verifies
// it for expectedManifest.
func VerifyManifestProofFile(path, expectedManifest string, roots []LogRoot, now time.Time) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: empty proof path", ErrInvalidProofBundle)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: proof must be a regular file", ErrInvalidProofBundle)
	}
	if info.Size() > maxProofBytes {
		return fmt.Errorf("%w: proof too large", ErrInvalidProofBundle)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	p, err := DecodeProof(raw)
	if err != nil {
		return err
	}
	return VerifyManifestProof(p, expectedManifest, roots, now)
}
