package attest

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
)

const ImagePayloadType = "application/vnd.quiltmesh.attested-image+json; v=0"

var (
	hex64RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	logIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ImageRecord is the signed, transparency-logged image measurement and
// rollback epoch authorizing an attested private-network server image.
type ImageRecord struct {
	V                int       `json:"v"`
	ImageDigest      string    `json:"image_digest"` // sha256:<64hex>
	Platform         string    `json:"platform"`
	RollbackEpoch    uint64    `json:"rollback_epoch"`
	PublishedAt      time.Time `json:"published_at"`
	ExpiresAt        time.Time `json:"expires_at"`
	BuildEvidenceURL string    `json:"build_evidence_url"`
	Emergency        bool      `json:"emergency,omitempty"`
	Revoked          bool      `json:"revoked,omitempty"`
}

func validHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return false
	}
	return true
}

// ValidateImageRecord checks structural, URL, digest and lifetime bounds.
func ValidateImageRecord(r *ImageRecord) error {
	if r == nil || r.V != SchemaVersion || !digestRE.MatchString(r.ImageDigest) ||
		!platformRE.MatchString(r.Platform) || r.RollbackEpoch == 0 ||
		r.PublishedAt.IsZero() || r.ExpiresAt.IsZero() ||
		!r.ExpiresAt.After(r.PublishedAt) || r.ExpiresAt.Sub(r.PublishedAt) > MaxImageTTL ||
		!validHTTPS(r.BuildEvidenceURL) {
		return ErrInvalidImageRecord
	}
	return nil
}

// SignImageRecord combines hybrid signer identities into one DSSE envelope
// over the canonical image record payload.
func SignImageRecord(signers []*provenance.Signer, rec *ImageRecord) (*provenance.Envelope, error) {
	if err := ValidateImageRecord(rec); err != nil {
		return nil, err
	}
	if len(signers) == 0 || len(signers) > MaxPinnedUpdateKeys {
		return nil, ErrThreshold
	}
	payload, err := manifest.CanonicalJSON(rec)
	if err != nil {
		return nil, ErrInvalidImageRecord
	}
	var env *provenance.Envelope
	seen := map[string]bool{}
	for _, s := range signers {
		if s == nil || len(s.Ed25519) == 0 || s.MLDSA65 == nil {
			return nil, ErrThreshold
		}
		part, err := s.Sign(ImagePayloadType, payload)
		if err != nil {
			return nil, err
		}
		if env == nil {
			env = &provenance.Envelope{PayloadType: ImagePayloadType, Payload: part.Payload}
		} else if env.Payload != part.Payload {
			return nil, ErrInvalidImageRecord
		}
		for _, sig := range part.Signatures {
			if seen[sig.KeyID] {
				return nil, ErrThreshold
			}
			seen[sig.KeyID] = true
			env.Signatures = append(env.Signatures, sig)
		}
	}
	return env, nil
}

// VerifiedImage is a threshold-verified image record.
type VerifiedImage struct {
	Record   ImageRecord
	SignedBy []string
}

func validPinnedKeys(pinned []provenance.SignerKeys) error {
	if len(pinned) < NormalThreshold || len(pinned) > MaxPinnedUpdateKeys {
		return ErrThreshold
	}
	seen := map[provenance.SignerKeys]bool{}
	for _, k := range pinned {
		if err := provenance.ValidateSignerKeys(k); err != nil || seen[k] {
			return ErrThreshold
		}
		seen[k] = true
	}
	return nil
}

func verifyImageEnvelope(env *provenance.Envelope, pinned []provenance.SignerKeys, now time.Time, enforceValidity bool) (*VerifiedImage, error) {
	if err := validPinnedKeys(pinned); err != nil {
		return nil, err
	}
	verified, err := provenance.VerifyEnvelope(env, ImagePayloadType)
	if err != nil {
		return nil, ErrImageNotTrusted
	}
	var rec ImageRecord
	if err := json.Unmarshal(verified.Payload, &rec); err != nil {
		return nil, ErrInvalidImageRecord
	}
	canonical, err := manifest.CanonicalJSON(&rec)
	if err != nil || !bytes.Equal(canonical, verified.Payload) {
		return nil, provenance.ErrCanonicalMismatch
	}
	if err := ValidateImageRecord(&rec); err != nil {
		return nil, err
	}
	if rec.PublishedAt.After(now.Add(MaxClockSkew)) {
		return nil, ErrImageFuture
	}
	knownEd := map[string]bool{}
	knownML := map[string]bool{}
	for _, k := range pinned {
		knownEd[k.Ed25519] = true
		knownML[k.MLDSA65] = true
	}
	for id := range verified.Ed25519 {
		if !knownEd[id] {
			return nil, ErrUnknownSigner
		}
	}
	for id := range verified.MLDSA65 {
		if !knownML[id] {
			return nil, ErrUnknownSigner
		}
	}
	signedBy := make([]string, 0, len(pinned))
	for i, k := range pinned {
		if verified.HasSigner(k) {
			signedBy = append(signedBy, fmt.Sprintf("pinned-%d", i))
		}
	}
	if rec.Emergency {
		if len(pinned) < EmergencyThreshold || len(signedBy) != len(pinned) {
			return nil, ErrEmergencyThreshold
		}
	} else if len(signedBy) < NormalThreshold {
		return nil, ErrThreshold
	}
	if enforceValidity {
		if rec.Revoked {
			return nil, ErrImageRevoked
		}
		if !rec.ExpiresAt.After(now) {
			return nil, ErrImageExpired
		}
	}
	return &VerifiedImage{Record: rec, SignedBy: signedBy}, nil
}

// VerifyImageRecord checks canonical payload, pinned-key threshold signatures
// (all pinned keys for emergency records), expiry and revocation at now.
func VerifyImageRecord(env *provenance.Envelope, pinned []provenance.SignerKeys, now time.Time) (*VerifiedImage, error) {
	if now.IsZero() {
		now = time.Now()
	}
	return verifyImageEnvelope(env, pinned, now.UTC(), true)
}

// ImageProof is an RFC 6962 inclusion proof bundle binding an image digest to
// a pinned transparency-log checkpoint.
type ImageProof struct {
	Schema      int                  `json:"schema"`
	LogID       string               `json:"log_id"`
	ImageDigest string               `json:"image_digest"`
	LeafIndex   uint64               `json:"leaf_index"`
	TreeSize    uint64               `json:"tree_size"`
	Hashes      []string             `json:"hashes,omitempty"`
	Checkpoint  *provenance.Envelope `json:"checkpoint"`
}

// ValidateImageProof checks fixed fields, bounds and hex encodings without
// verifying signatures/checkpoint freshness.
func ValidateImageProof(p *ImageProof) error {
	if p == nil || p.Schema != SchemaVersion || !logIDRE.MatchString(p.LogID) ||
		!digestRE.MatchString(p.ImageDigest) || p.TreeSize == 0 || p.LeafIndex >= p.TreeSize ||
		p.Checkpoint == nil || len(p.Hashes) > 64 {
		return ErrImageProof
	}
	for _, h := range p.Hashes {
		if !hex64RE.MatchString(h) {
			return ErrImageProof
		}
	}
	return nil
}

// VerifyImageProof verifies the proof bundle under pinned log roots at now and
// binds it to expectedDigest.
func VerifyImageProof(p *ImageProof, expectedDigest string, roots []transparency.LogRoot, now time.Time) error {
	if err := ValidateImageProof(p); err != nil {
		return err
	}
	if expectedDigest != "" {
		if !digestRE.MatchString(expectedDigest) || p.ImageDigest != expectedDigest {
			return ErrImageProof
		}
	}
	if len(roots) == 0 {
		return ErrImageProof
	}
	if now.IsZero() {
		now = time.Now()
	}
	verified, err := transparency.VerifyCheckpoint(p.Checkpoint, roots, now.UTC())
	if err != nil {
		return ErrImageProof
	}
	if verified.Checkpoint.LogID != p.LogID || verified.Checkpoint.TreeSize != p.TreeSize {
		return ErrImageProof
	}
	hashes := make([][32]byte, 0, len(p.Hashes))
	for _, h := range p.Hashes {
		raw, err := hex.DecodeString(h)
		if err != nil || len(raw) != 32 {
			return ErrImageProof
		}
		var digest [32]byte
		copy(digest[:], raw)
		hashes = append(hashes, digest)
	}
	leaf := transparency.LeafHash([]byte(p.ImageDigest))
	if err := transparency.VerifyInclusion(leaf, verified.RootHash, p.LeafIndex, p.TreeSize, hashes); err != nil {
		return ErrImageProof
	}
	return nil
}

// ImageBundle pairs one signed image record with its transparency-log proof.
type ImageBundle struct {
	Record *provenance.Envelope `json:"record"`
	Proof  *ImageProof          `json:"proof"`
}

// Policy holds pinned update keys, transparency-log roots and image bundles.
// Authorize re-verifies records and proofs at request time so expiry,
// revocation and rollback always fail closed.
type Policy struct {
	UpdateKeys []provenance.SignerKeys `json:"update_keys"`
	LogRoots   []transparency.LogRoot  `json:"log_roots"`
	Bundles    []ImageBundle           `json:"bundles"`
}

// NewPolicy validates pinned keys, log roots and bundle structure.
func NewPolicy(updateKeys []provenance.SignerKeys, logRoots []transparency.LogRoot, bundles []ImageBundle) (*Policy, error) {
	if err := validPinnedKeys(updateKeys); err != nil {
		return nil, ErrInvalidPolicy
	}
	if len(logRoots) == 0 {
		return nil, ErrInvalidPolicy
	}
	names := map[string]bool{}
	ids := map[string]bool{}
	keys := map[provenance.SignerKeys]bool{}
	for _, r := range logRoots {
		if err := transparency.ValidateRoot(r); err != nil || names[r.Name] || ids[r.LogID] || keys[r.Keys] {
			return nil, ErrInvalidPolicy
		}
		names[r.Name] = true
		ids[r.LogID] = true
		keys[r.Keys] = true
	}
	if len(bundles) == 0 || len(bundles) > MaxImageBundles {
		return nil, ErrInvalidPolicy
	}
	for _, b := range bundles {
		if b.Record == nil || b.Record.PayloadType != ImagePayloadType || b.Proof == nil {
			return nil, ErrInvalidPolicy
		}
		if err := ValidateImageProof(b.Proof); err != nil {
			return nil, ErrInvalidPolicy
		}
	}
	p := &Policy{
		UpdateKeys: append([]provenance.SignerKeys(nil), updateKeys...),
		LogRoots:   append([]transparency.LogRoot(nil), logRoots...),
		Bundles:    make([]ImageBundle, len(bundles)),
	}
	for i, b := range bundles {
		p.Bundles[i] = ImageBundle{
			Record: &provenance.Envelope{
				PayloadType: b.Record.PayloadType,
				Payload:     b.Record.Payload,
				Signatures:  append([]provenance.Signature(nil), b.Record.Signatures...),
			},
			Proof: b.Proof,
		}
	}
	return p, nil
}

// Authorize finds the latest threshold-signed record for imageDigest/platform,
// enforces that it is not expired/revoked, verifies its transparency proof and
// rejects rollback epochs lower than the latest record published for the
// platform.
func (p *Policy) Authorize(imageDigest, platform string, now time.Time) (*VerifiedImage, error) {
	if p == nil || validPinnedKeys(p.UpdateKeys) != nil || len(p.LogRoots) == 0 || len(p.Bundles) == 0 {
		return nil, ErrInvalidPolicy
	}
	if !digestRE.MatchString(imageDigest) || !platformRE.MatchString(platform) {
		return nil, ErrInvalidImageRecord
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	var maxEpoch uint64
	type candidate struct {
		bundle ImageBundle
		sig    *VerifiedImage
	}
	var matches []candidate
	for _, b := range p.Bundles {
		// Verify signatures/structure for rollback epoch scanning even if a
		// published record is expired or marked revoked.
		sig, err := verifyImageEnvelope(b.Record, p.UpdateKeys, now, false)
		if err != nil {
			continue
		}
		if sig.Record.Platform == platform && sig.Record.RollbackEpoch > maxEpoch {
			maxEpoch = sig.Record.RollbackEpoch
		}
		if sig.Record.ImageDigest == imageDigest && sig.Record.Platform == platform {
			matches = append(matches, candidate{bundle: b, sig: sig})
		}
	}
	if len(matches) == 0 {
		return nil, ErrImageNotTrusted
	}
	var candidateEpoch uint64
	for _, c := range matches {
		if c.sig.Record.RollbackEpoch > candidateEpoch {
			candidateEpoch = c.sig.Record.RollbackEpoch
		}
	}
	if candidateEpoch < maxEpoch {
		return nil, ErrImageRollback
	}
	lastErr := error(ErrImageNotTrusted)
	for _, c := range matches {
		if c.sig.Record.RollbackEpoch != candidateEpoch {
			continue
		}
		if c.sig.Record.Revoked {
			return nil, ErrImageRevoked
		}
		if !c.sig.Record.ExpiresAt.After(now) {
			lastErr = ErrImageExpired
			continue
		}
		if err := VerifyImageProof(c.bundle.Proof, imageDigest, p.LogRoots, now); err != nil {
			lastErr = ErrImageProof
			continue
		}
		return &VerifiedImage{Record: c.sig.Record, SignedBy: append([]string(nil), c.sig.SignedBy...)}, nil
	}
	return nil, lastErr
}

// DecodePolicyJSON strict-decodes an image policy JSON document (unknown
// fields and trailing data fail closed).
func DecodePolicyJSON(raw []byte) (*Policy, error) {
	if len(raw) == 0 || len(raw) > 8<<20 {
		return nil, ErrInvalidPolicy
	}
	var doc struct {
		Schema     int                     `json:"schema"`
		UpdateKeys []provenance.SignerKeys `json:"update_keys"`
		LogRoots   []transparency.LogRoot  `json:"log_roots"`
		Bundles    []ImageBundle           `json:"bundles"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, ErrInvalidPolicy
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidPolicy
	}
	if doc.Schema != SchemaVersion {
		return nil, ErrInvalidPolicy
	}
	return NewPolicy(doc.UpdateKeys, doc.LogRoots, doc.Bundles)
}
