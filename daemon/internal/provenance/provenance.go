// Package provenance implements the MVP cryptographic layer: DSSE
// envelopes over canonical manifests, hybrid Ed25519 + ML-DSA-65 signatures,
// and signed tiler trust lists. Rekor transparency-log inclusion proofs (S7)
// and production key custody (06 #13) are separate integration steps.
package provenance

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

const (
	ManifestPayloadType  = "application/vnd.quiltmesh.manifest+json; v=0"
	TilerListPayloadType = "application/vnd.quiltmesh.tilerlist+json; v=0"
	TombstonePayloadType = "application/vnd.quiltmesh.tombstone+json; v=0"
)

var (
	ErrUntrustedSigner     = errors.New("manifest signer is not in the tiler trust list")
	ErrTrustListExpired    = errors.New("tiler list has expired")
	ErrCanonicalMismatch   = errors.New("signed payload is not canonical JSON")
	ErrInsufficientSigAlgs = errors.New("envelope needs at least one valid ed25519 and one valid mldsa65 signature")
	ErrDuplicateSignature  = errors.New("envelope has duplicate signature key id")
)

// Signature is a DSSE signature entry. KeyID is the signer key identifier
// ("ed25519:<base64url>" or "mldsa65:<base64url>").
type Signature struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"`
}

// Envelope is a DSSE envelope carrying one or more signatures over the same
// PAE bytes.
type Envelope struct {
	PayloadType string      `json:"payloadType"`
	Payload     string      `json:"payload"`
	Signatures  []Signature `json:"signatures"`
}

// SignerKeys is one signer identity: both public verification keys.
type SignerKeys struct {
	Ed25519 string `json:"ed25519"`
	MLDSA65 string `json:"mldsa65"`
}

// TrustedTiler is an entry from a signed tiler list.
type TrustedTiler struct {
	Name string     `json:"name"`
	Keys SignerKeys `json:"keys"`
}

// TilerList is the payload published by a followed index (SPEC §4.3).
type TilerList struct {
	Schema  int            `json:"schema"`
	Tilers  []TrustedTiler `json:"tilers"`
	Hosts   []string       `json:"hosts,omitempty"`
	Expires time.Time      `json:"expires"`
}

// Tombstone is a signed delisting record (SPEC §4.2). It stops seeding and
// hides the manifest from the catalogue; it never deletes a local copy.
type Tombstone struct {
	Manifest string    `json:"tombstone"`
	Reason   string    `json:"reason"`
	By       string    `json:"by"`
	Time     time.Time `json:"time"`
}

var manifestDigestRE = regexp.MustCompile(`^man:[0-9a-f]{64}$`)

// Signer holds one Ed25519 and one ML-DSA-65 private key that form one
// signer identity.
type Signer struct {
	Ed25519 ed25519.PrivateKey
	MLDSA65 *mldsa65.PrivateKey
}

func GenerateSigner(r io.Reader) (*Signer, error) {
	if r == nil {
		r = rand.Reader
	}
	_, edPriv, err := ed25519.GenerateKey(r)
	if err != nil {
		return nil, err
	}
	_, mlPriv, err := mldsa65.GenerateKey(r)
	if err != nil {
		return nil, err
	}
	return &Signer{Ed25519: edPriv, MLDSA65: mlPriv}, nil
}

func encodeKey(prefix string, raw []byte) string {
	return prefix + ":" + base64.RawURLEncoding.EncodeToString(raw)
}

func (s *Signer) Keys() SignerKeys {
	edPub := s.Ed25519.Public().(ed25519.PublicKey)
	mlPub := s.MLDSA65.Public().(*mldsa65.PublicKey)
	return SignerKeys{
		Ed25519: encodeKey("ed25519", edPub),
		MLDSA65: encodeKey("mldsa65", mlPub.Bytes()),
	}
}

func parseEdKey(s string) (ed25519.PublicKey, error) {
	const prefix = "ed25519:"
	if len(s) <= len(prefix) || s[:len(prefix)] != prefix {
		return nil, fmt.Errorf("bad ed25519 key id %q", s)
	}
	raw, err := base64.RawURLEncoding.DecodeString(s[len(prefix):])
	if err != nil {
		return nil, err
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("ed25519 public key length %d", len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

func parseMLKey(s string) (*mldsa65.PublicKey, error) {
	const prefix = "mldsa65:"
	if len(s) <= len(prefix) || s[:len(prefix)] != prefix {
		return nil, fmt.Errorf("bad mldsa65 key id %q", s)
	}
	raw, err := base64.RawURLEncoding.DecodeString(s[len(prefix):])
	if err != nil {
		return nil, err
	}
	if len(raw) != mldsa65.PublicKeySize {
		return nil, fmt.Errorf("mldsa65 public key length %d", len(raw))
	}
	var pk mldsa65.PublicKey
	if err := pk.UnmarshalBinary(raw); err != nil {
		return nil, err
	}
	return &pk, nil
}

func PAE(payloadType string, payload []byte) []byte {
	// DSSE v1 pre-authentication encoding.
	out := make([]byte, 0, len(payloadType)+len(payload)+32)
	out = append(out, "DSSEv1 "...)
	out = append(out, fmt.Sprintf("%d %s %d ", len(payloadType), payloadType, len(payload))...)
	out = append(out, payload...)
	return out
}

func (s *Signer) Sign(envType string, payload []byte) (*Envelope, error) {
	if s == nil || len(s.Ed25519) == 0 || s.MLDSA65 == nil {
		return nil, errors.New("signer is missing a private key")
	}
	pae := PAE(envType, payload)
	edSig := ed25519.Sign(s.Ed25519, pae)
	mlSig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(s.MLDSA65, pae, nil, false, mlSig); err != nil {
		return nil, err
	}
	keys := s.Keys()
	return &Envelope{
		PayloadType: envType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
		Signatures: []Signature{
			{KeyID: keys.Ed25519, Sig: base64.StdEncoding.EncodeToString(edSig)},
			{KeyID: keys.MLDSA65, Sig: base64.StdEncoding.EncodeToString(mlSig)},
		},
	}, nil
}

// VerifiedEnvelope is an envelope whose signatures all verified. Co-signed
// envelopes carry several independent hybrid signer identities; the trust
// policy is applied by the caller against the verified key sets.
type VerifiedEnvelope struct {
	PayloadType string
	Payload     []byte
	Ed25519     map[string]bool
	MLDSA65     map[string]bool
}

// HasSigner reports whether both algorithm keys of one signer identity are
// present among the verified signatures.
func (v *VerifiedEnvelope) HasSigner(k SignerKeys) bool {
	return v != nil && v.Ed25519[k.Ed25519] && v.MLDSA65[k.MLDSA65]
}

// HasAnySigner reports whether any of the allowed signer identities has both
// algorithm keys present among the verified signatures.
func (v *VerifiedEnvelope) HasAnySigner(allowed []SignerKeys) bool {
	for _, k := range allowed {
		if v.HasSigner(k) {
			return true
		}
	}
	return false
}

// Digest returns man:<sha256> of the exact payload bytes (SPEC §3).
func (v *VerifiedEnvelope) Digest() string {
	sum := sha256.Sum256(v.Payload)
	return "man:" + hex.EncodeToString(sum[:])
}

// VerifyEnvelope checks every hybrid signature over the same PAE bytes. At
// least one verified ed25519 and one verified mldsa65 key are required; a
// signer identity only counts once a trust policy matches both of its keys.
func VerifyEnvelope(env *Envelope, expectedType string) (*VerifiedEnvelope, error) {
	if env == nil {
		return nil, errors.New("nil envelope")
	}
	if env.PayloadType != expectedType {
		return nil, fmt.Errorf("payloadType %q, want %q", env.PayloadType, expectedType)
	}
	payload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		return nil, fmt.Errorf("decode payload: %w", err)
	}
	if len(payload) > 64<<20 {
		return nil, errors.New("payload too large")
	}
	pae := PAE(env.PayloadType, payload)
	edVerified := map[string]bool{}
	mlVerified := map[string]bool{}
	seenKeyIDs := map[string]bool{}
	for _, sig := range env.Signatures {
		if seenKeyIDs[sig.KeyID] {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateSignature, sig.KeyID)
		}
		seenKeyIDs[sig.KeyID] = true
		rawSig, err := base64.StdEncoding.DecodeString(sig.Sig)
		if err != nil {
			return nil, fmt.Errorf("decode signature: %w", err)
		}
		switch {
		case strings.HasPrefix(sig.KeyID, "ed25519:"):
			pub, err := parseEdKey(sig.KeyID)
			if err != nil {
				return nil, err
			}
			if !ed25519.Verify(pub, pae, rawSig) {
				return nil, errors.New("ed25519 signature did not verify")
			}
			edVerified[sig.KeyID] = true
		case strings.HasPrefix(sig.KeyID, "mldsa65:"):
			pub, err := parseMLKey(sig.KeyID)
			if err != nil {
				return nil, err
			}
			if !mldsa65.Verify(pub, pae, nil, rawSig) {
				return nil, errors.New("mldsa65 signature did not verify")
			}
			mlVerified[sig.KeyID] = true
		default:
			return nil, fmt.Errorf("unknown key id prefix in %q", sig.KeyID)
		}
	}
	if len(edVerified) == 0 || len(mlVerified) == 0 {
		return nil, ErrInsufficientSigAlgs
	}
	return &VerifiedEnvelope{PayloadType: env.PayloadType, Payload: payload, Ed25519: edVerified, MLDSA65: mlVerified}, nil
}

func SignManifest(s *Signer, m *manifest.Manifest) (*Envelope, error) {
	if err := manifest.Validate(m); err != nil {
		return nil, err
	}
	payload, err := manifest.CanonicalJSON(m)
	if err != nil {
		return nil, err
	}
	return s.Sign(ManifestPayloadType, payload)
}

// VerifyManifest verifies the envelope's hybrid signatures, canonical payload,
// manifest structural rules, and that the signer matches one trusted tiler.
func VerifyManifest(env *Envelope, trusted []TrustedTiler) (*manifest.Manifest, *TrustedTiler, error) {
	verified, err := VerifyEnvelope(env, ManifestPayloadType)
	if err != nil {
		return nil, nil, err
	}
	var m manifest.Manifest
	if err := json.Unmarshal(verified.Payload, &m); err != nil {
		return nil, nil, fmt.Errorf("decode manifest: %w", err)
	}
	canonical, err := manifest.CanonicalJSON(&m)
	if err != nil {
		return nil, nil, err
	}
	if string(canonical) != string(verified.Payload) {
		return nil, nil, ErrCanonicalMismatch
	}
	if err := manifest.Validate(&m); err != nil {
		return nil, nil, err
	}
	for i := range trusted {
		t := &trusted[i]
		if verified.HasSigner(t.Keys) {
			return &m, t, nil
		}
	}
	return nil, nil, ErrUntrustedSigner
}

// ValidateTombstone checks the tombstone record fields.
func ValidateTombstone(t *Tombstone) error {
	if t == nil {
		return errors.New("nil tombstone")
	}
	if !manifestDigestRE.MatchString(t.Manifest) {
		return fmt.Errorf("bad tombstone manifest digest %q", t.Manifest)
	}
	if strings.TrimSpace(t.Reason) == "" || len(t.Reason) > 128 {
		return errors.New("tombstone reason must be 1..128 bytes")
	}
	if strings.TrimSpace(t.By) == "" || len(t.By) > 256 {
		return errors.New("tombstone by must be 1..256 bytes")
	}
	if t.Time.IsZero() {
		return errors.New("tombstone missing time")
	}
	return nil
}

// SignTombstone signs a canonical tombstone record.
func SignTombstone(s *Signer, t *Tombstone) (*Envelope, error) {
	if err := ValidateTombstone(t); err != nil {
		return nil, err
	}
	payload, err := manifest.CanonicalJSON(t)
	if err != nil {
		return nil, err
	}
	return s.Sign(TombstonePayloadType, payload)
}

// VerifyTombstone verifies the hybrid signatures and canonical payload of a
// tombstone envelope. The caller applies the trust policy (manifest tiler or
// followed index) via the returned VerifiedEnvelope.
func VerifyTombstone(env *Envelope) (*Tombstone, *VerifiedEnvelope, error) {
	verified, err := VerifyEnvelope(env, TombstonePayloadType)
	if err != nil {
		return nil, nil, err
	}
	var t Tombstone
	if err := json.Unmarshal(verified.Payload, &t); err != nil {
		return nil, nil, fmt.Errorf("decode tombstone: %w", err)
	}
	canonical, err := manifest.CanonicalJSON(&t)
	if err != nil {
		return nil, nil, err
	}
	if string(canonical) != string(verified.Payload) {
		return nil, nil, ErrCanonicalMismatch
	}
	if err := ValidateTombstone(&t); err != nil {
		return nil, nil, err
	}
	return &t, verified, nil
}

func ValidateSignerKeys(keys SignerKeys) error {
	if _, err := parseEdKey(keys.Ed25519); err != nil {
		return err
	}
	if _, err := parseMLKey(keys.MLDSA65); err != nil {
		return err
	}
	return nil
}

func ValidateTrustedTiler(t TrustedTiler) error {
	if t.Name == "" {
		return errors.New("trusted tiler has empty name")
	}
	return ValidateSignerKeys(t.Keys)
}

// SignTilerList signs the list payload with an index key.
func SignTilerList(s *Signer, list *TilerList) (*Envelope, error) {
	if list.Schema != 0 {
		return nil, fmt.Errorf("unsupported tiler list schema %d", list.Schema)
	}
	for _, t := range list.Tilers {
		if err := ValidateTrustedTiler(t); err != nil {
			return nil, err
		}
	}
	payload, err := manifest.CanonicalJSON(list)
	if err != nil {
		return nil, err
	}
	return s.Sign(TilerListPayloadType, payload)
}

// VerifyTilerList verifies a signed tiler list from a trusted index identity,
// requires it to be unexpired, and validates every tiler key pair.
func VerifyTilerList(env *Envelope, indexKeys []SignerKeys, now time.Time) (*TilerList, error) {
	if now.IsZero() {
		now = time.Now()
	}
	verified, err := VerifyEnvelope(env, TilerListPayloadType)
	if err != nil {
		return nil, err
	}
	trustedIndex := false
	for _, k := range indexKeys {
		if verified.HasSigner(k) {
			trustedIndex = true
			break
		}
	}
	if !trustedIndex {
		return nil, errors.New("tiler list signer is not a trusted index key")
	}
	var list TilerList
	if err := json.Unmarshal(verified.Payload, &list); err != nil {
		return nil, fmt.Errorf("decode tiler list: %w", err)
	}
	canonical, err := manifest.CanonicalJSON(&list)
	if err != nil {
		return nil, err
	}
	if string(canonical) != string(verified.Payload) {
		return nil, ErrCanonicalMismatch
	}
	if list.Schema != 0 {
		return nil, fmt.Errorf("unsupported tiler list schema %d", list.Schema)
	}
	if !list.Expires.After(now) {
		return nil, ErrTrustListExpired
	}
	if len(list.Tilers) == 0 {
		return nil, errors.New("tiler list has no tilers")
	}
	for _, t := range list.Tilers {
		if err := ValidateTrustedTiler(t); err != nil {
			return nil, err
		}
	}
	return &list, nil
}
