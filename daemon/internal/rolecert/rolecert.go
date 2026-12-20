// Package rolecert implements the Phase 3 operator role-certificate primitives
// from 12-identity-reciprocity-credits.md §2.1: per-node role certificates
// (boost/premium/relay) signed by trusted project/operator roots with coarse
// privacy/capability claims and bounded lifetime, plus signed revocation lists
// and node-key possession proofs. Certificates never carry user data, prompts,
// request IDs or hardware fingerprints.
package rolecert

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

const (
	CertificatePayloadType    = "application/vnd.quiltmesh.rolecert+json; v=0"
	RevocationListPayloadType = "application/vnd.quiltmesh.revocationlist+json; v=0"
	SchemaVersion             = 0
	// MaxCertificateTTL bounds operator node certificates so rotation and
	// revocation stay short-lived.
	MaxCertificateTTL = 7 * 24 * time.Hour
	// MaxRevocationListTTL bounds how long a signed revocation snapshot can be
	// reused without rotation.
	MaxRevocationListTTL = 30 * 24 * time.Hour
	// MaxClockSkew tolerates small clock drift for issued_at only; expiry is
	// checked strictly (now < expires_at).
	MaxClockSkew = 5 * time.Minute

	maxCapabilities = 32
	maxRevoked      = 10000
	maxRootsFile    = 1 << 20
)

var (
	ErrUntrustedRoot       = errors.New("role certificate signer is not a trusted operator root")
	ErrCertificateExpired  = errors.New("role certificate expired")
	ErrCertificateNotValid = errors.New("role certificate not yet valid")
	ErrRevocationExpired   = errors.New("revocation list expired")
	ErrRevocationNotValid  = errors.New("revocation list not yet valid")
	ErrRevoked             = errors.New("role certificate is revoked")
	ErrNodeProof           = errors.New("invalid node-key possession proof")
)

// Role is the operator node's protocol role.
type Role string

const (
	RoleBoost   Role = "boost"
	RolePremium Role = "premium"
	RoleRelay   Role = "relay"
)

// PrivacyClass is the issuer's claim about the deployment's intended mode.
// Runtime hardware attestation is still required before showing an
// attested-private tier; a certificate alone never proves it.
type PrivacyClass string

const (
	PrivacySharedDonorReadable PrivacyClass = "shared-donor-readable"
	PrivacyOperatorReadable    PrivacyClass = "operator-readable"
	PrivacyRelayOnly           PrivacyClass = "relay-only"
	PrivacyAttestedPrivate     PrivacyClass = "attested-private"
)

// Certificate is the signed role-certificate payload. Fields are fixed
// metadata only; unknown fields are rejected by canonical payload checks.
type Certificate struct {
	V             int          `json:"v"`
	Role          Role         `json:"role"`
	NodeKey       string       `json:"node_key"`
	PrivacyClass  PrivacyClass `json:"privacy_class"`
	Capabilities  []string     `json:"capabilities,omitempty"`
	IssuedAt      time.Time    `json:"issued_at"`
	ExpiresAt     time.Time    `json:"expires_at"`
	Serial        string       `json:"serial"`
	RevocationRef string       `json:"revocation_ref"`
}

// RevocationList is a short-lived signed snapshot of revoked certificate
// serials.
type RevocationList struct {
	V         int       `json:"v"`
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Revoked   []string  `json:"revoked"`
}

// Root is a pinned project/operator trust root. Project distinguishes project
// boost/premium nodes from third-party operator roots for label derivation.
type Root struct {
	Name    string                `json:"name"`
	Project bool                  `json:"project,omitempty"`
	Keys    provenance.SignerKeys `json:"keys"`
}

// VerifiedCertificate is a certificate whose hybrid root signature, canonical
// payload, structure, expiry and pinned root have all been checked.
type VerifiedCertificate struct {
	Certificate Certificate
	Root        Root
	NodeKey     ed25519.PublicKey
}

// NodeKeyID returns the certificate node key in canonical ed25519:<base64url>
// form.
func (v *VerifiedCertificate) NodeKeyID() string {
	if v == nil {
		return ""
	}
	return FormatNodeKey(v.NodeKey)
}

// VerifiedRevocationList is a revocation snapshot checked against a pinned
// operator root.
type VerifiedRevocationList struct {
	List RevocationList
	Root Root
}

var (
	serialRE        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	revocationRefRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/?#&=%+-]{0,255}$`)
	capabilityRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,63}$`)
	rootNameRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._/-]{0,63}$`)
)

func validRole(r Role) bool {
	return r == RoleBoost || r == RolePremium || r == RoleRelay
}

func validPrivacy(p PrivacyClass) bool {
	return p == PrivacySharedDonorReadable || p == PrivacyOperatorReadable ||
		p == PrivacyRelayOnly || p == PrivacyAttestedPrivate
}

// FormatNodeKey encodes an Ed25519 public key as ed25519:<base64url>.
func FormatNodeKey(pub ed25519.PublicKey) string {
	return "ed25519:" + base64.RawURLEncoding.EncodeToString(pub)
}

// ParseNodeKey parses an ed25519:<base64url> public key.
func ParseNodeKey(s string) (ed25519.PublicKey, error) {
	const prefix = "ed25519:"
	if len(s) <= len(prefix) || s[:len(prefix)] != prefix {
		return nil, errors.New("node key must be ed25519:<base64url>")
	}
	raw, err := base64.RawURLEncoding.DecodeString(s[len(prefix):])
	if err != nil {
		return nil, errors.New("node key is not valid base64url")
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("node key length %d, want %d", len(raw), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// ParseRoots parses an operator-roots JSON document:
//
//	{"schema":0,"operator_roots":[{"name":"project","project":true,"keys":{...}}]}
//
// Unknown fields, empty roots, duplicate names/keys and invalid signer keys
// fail closed.
func ParseRoots(raw []byte) ([]Root, error) {
	if len(raw) > maxRootsFile {
		return nil, errors.New("operator roots file too large")
	}
	var f struct {
		Schema        int    `json:"schema"`
		OperatorRoots []Root `json:"operator_roots"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, errors.New("invalid operator roots JSON")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing data after operator roots")
	}
	if f.Schema != SchemaVersion {
		return nil, fmt.Errorf("unsupported operator roots schema %d", f.Schema)
	}
	if len(f.OperatorRoots) == 0 {
		return nil, errors.New("operator roots file has no roots")
	}
	names := map[string]bool{}
	keys := map[provenance.SignerKeys]bool{}
	for i, r := range f.OperatorRoots {
		if err := ValidateRoot(r); err != nil {
			return nil, fmt.Errorf("operator root %d: %w", i, err)
		}
		if names[r.Name] {
			return nil, fmt.Errorf("duplicate operator root name %q", r.Name)
		}
		if keys[r.Keys] {
			return nil, errors.New("duplicate operator root keys")
		}
		names[r.Name] = true
		keys[r.Keys] = true
	}
	return append([]Root(nil), f.OperatorRoots...), nil
}

// LoadRootsFile reads and validates pinned operator roots.
func LoadRootsFile(path string) ([]Root, error) {
	if path == "" {
		return nil, errors.New("empty operator roots path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("operator roots must be a regular file")
	}
	if info.Size() > maxRootsFile {
		return nil, errors.New("operator roots file too large")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseRoots(raw)
}

// ValidateRoot checks a pinned operator root record.
func ValidateRoot(r Root) error {
	if !rootNameRE.MatchString(r.Name) {
		return errors.New("invalid root name")
	}
	return provenance.ValidateSignerKeys(r.Keys)
}

// ValidateCertificate checks structure and policy bounds; callers also verify
// the signature and time window via VerifyCertificate.
func ValidateCertificate(c *Certificate) error {
	if c == nil {
		return errors.New("nil role certificate")
	}
	if c.V != SchemaVersion {
		return fmt.Errorf("unsupported role certificate version %d", c.V)
	}
	if !validRole(c.Role) {
		return fmt.Errorf("unknown role %q", c.Role)
	}
	if _, err := ParseNodeKey(c.NodeKey); err != nil {
		return err
	}
	if !validPrivacy(c.PrivacyClass) {
		return fmt.Errorf("unknown privacy class %q", c.PrivacyClass)
	}
	if c.Role == RoleRelay && c.PrivacyClass != PrivacyRelayOnly {
		return errors.New("relay role must use relay-only privacy class")
	}
	if c.Role != RoleRelay && c.PrivacyClass == PrivacyRelayOnly {
		return errors.New("compute role cannot use relay-only privacy class")
	}
	if len(c.Capabilities) > maxCapabilities {
		return fmt.Errorf("too many capabilities (%d)", len(c.Capabilities))
	}
	seen := map[string]bool{}
	for _, cap := range c.Capabilities {
		if !capabilityRE.MatchString(cap) {
			return errors.New("invalid capability")
		}
		if seen[cap] {
			return errors.New("duplicate capability")
		}
		seen[cap] = true
	}
	if c.IssuedAt.IsZero() || c.ExpiresAt.IsZero() {
		return errors.New("issued_at and expires_at are required")
	}
	if !c.ExpiresAt.After(c.IssuedAt) {
		return errors.New("expires_at must be after issued_at")
	}
	if c.ExpiresAt.Sub(c.IssuedAt) > MaxCertificateTTL {
		return fmt.Errorf("certificate lifetime exceeds %s", MaxCertificateTTL)
	}
	if !serialRE.MatchString(c.Serial) {
		return errors.New("invalid certificate serial")
	}
	if !revocationRefRE.MatchString(c.RevocationRef) {
		return errors.New("invalid revocation_ref")
	}
	return nil
}

// SignCertificate signs a canonical role certificate with a hybrid
// Ed25519+ML-DSA-65 operator root key.
func SignCertificate(s *provenance.Signer, c *Certificate) (*provenance.Envelope, error) {
	if err := ValidateCertificate(c); err != nil {
		return nil, err
	}
	payload, err := manifest.CanonicalJSON(c)
	if err != nil {
		return nil, err
	}
	return s.Sign(CertificatePayloadType, payload)
}

// VerifyCertificate verifies the hybrid signatures, canonical payload,
// structural rules, pinned root and strict expiry window at now.
func VerifyCertificate(env *provenance.Envelope, roots []Root, now time.Time) (*VerifiedCertificate, error) {
	if now.IsZero() {
		now = time.Now()
	}
	verified, err := provenance.VerifyEnvelope(env, CertificatePayloadType)
	if err != nil {
		return nil, err
	}
	var cert Certificate
	if err := json.Unmarshal(verified.Payload, &cert); err != nil {
		return nil, errors.New("decode role certificate")
	}
	canonical, err := manifest.CanonicalJSON(&cert)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, verified.Payload) {
		return nil, provenance.ErrCanonicalMismatch
	}
	if err := ValidateCertificate(&cert); err != nil {
		return nil, err
	}
	if !cert.ExpiresAt.After(now) {
		return nil, ErrCertificateExpired
	}
	if cert.IssuedAt.After(now.Add(MaxClockSkew)) {
		return nil, ErrCertificateNotValid
	}
	var matched *Root
	for i := range roots {
		if verified.HasSigner(roots[i].Keys) {
			matched = &roots[i]
			break
		}
	}
	if matched == nil {
		return nil, ErrUntrustedRoot
	}
	pub, _ := ParseNodeKey(cert.NodeKey)
	return &VerifiedCertificate{Certificate: cert, Root: *matched, NodeKey: pub}, nil
}

func validSerialSet(serials []string) error {
	if len(serials) > maxRevoked {
		return fmt.Errorf("too many revoked serials (%d)", len(serials))
	}
	seen := map[string]bool{}
	for _, s := range serials {
		if !serialRE.MatchString(s) {
			return errors.New("invalid revoked serial")
		}
		if seen[s] {
			return errors.New("duplicate revoked serial")
		}
		seen[s] = true
	}
	return nil
}

// ValidateRevocationList checks structure and lifetime bounds.
func ValidateRevocationList(l *RevocationList) error {
	if l == nil {
		return errors.New("nil revocation list")
	}
	if l.V != SchemaVersion {
		return fmt.Errorf("unsupported revocation list version %d", l.V)
	}
	if l.IssuedAt.IsZero() || l.ExpiresAt.IsZero() {
		return errors.New("issued_at and expires_at are required")
	}
	if !l.ExpiresAt.After(l.IssuedAt) {
		return errors.New("expires_at must be after issued_at")
	}
	if l.ExpiresAt.Sub(l.IssuedAt) > MaxRevocationListTTL {
		return fmt.Errorf("revocation list lifetime exceeds %s", MaxRevocationListTTL)
	}
	return validSerialSet(l.Revoked)
}

// SignRevocationList signs a canonical revocation snapshot.
func SignRevocationList(s *provenance.Signer, l *RevocationList) (*provenance.Envelope, error) {
	if err := ValidateRevocationList(l); err != nil {
		return nil, err
	}
	payload, err := manifest.CanonicalJSON(l)
	if err != nil {
		return nil, err
	}
	return s.Sign(RevocationListPayloadType, payload)
}

// VerifyRevocationList verifies a signed revocation snapshot, its trusted
// root and strict expiry window at now.
func VerifyRevocationList(env *provenance.Envelope, roots []Root, now time.Time) (*VerifiedRevocationList, error) {
	if now.IsZero() {
		now = time.Now()
	}
	verified, err := provenance.VerifyEnvelope(env, RevocationListPayloadType)
	if err != nil {
		return nil, err
	}
	var list RevocationList
	if err := json.Unmarshal(verified.Payload, &list); err != nil {
		return nil, errors.New("decode revocation list")
	}
	canonical, err := manifest.CanonicalJSON(&list)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, verified.Payload) {
		return nil, provenance.ErrCanonicalMismatch
	}
	if err := ValidateRevocationList(&list); err != nil {
		return nil, err
	}
	if !list.ExpiresAt.After(now) {
		return nil, ErrRevocationExpired
	}
	if list.IssuedAt.After(now.Add(MaxClockSkew)) {
		return nil, ErrRevocationNotValid
	}
	var matched *Root
	for i := range roots {
		if verified.HasSigner(roots[i].Keys) {
			matched = &roots[i]
			break
		}
	}
	if matched == nil {
		return nil, ErrUntrustedRoot
	}
	return &VerifiedRevocationList{List: list, Root: *matched}, nil
}

// RevocationSet is the union of verified revocation lists.
type RevocationSet struct {
	revoked map[string]struct{}
}

// Revoked reports whether serial appears in a verified list.
func (s *RevocationSet) Revoked(serial string) bool {
	if s == nil {
		return false
	}
	_, ok := s.revoked[serial]
	return ok
}

// VerifyRevocations verifies every supplied signed revocation list and builds
// their union. Any invalid, expired or untrusted list fails closed.
func VerifyRevocations(envs []*provenance.Envelope, roots []Root, now time.Time) (*RevocationSet, error) {
	set := &RevocationSet{revoked: map[string]struct{}{}}
	for i, env := range envs {
		verified, err := VerifyRevocationList(env, roots, now)
		if err != nil {
			return nil, fmt.Errorf("revocation list %d: %w", i, err)
		}
		for _, serial := range verified.List.Revoked {
			set.revoked[serial] = struct{}{}
		}
	}
	return set, nil
}

// VerifyCertificateWithRevocations verifies a role certificate plus every
// supplied revocation list and rejects revoked serials.
func VerifyCertificateWithRevocations(env *provenance.Envelope, roots []Root, revocations []*provenance.Envelope, now time.Time) (*VerifiedCertificate, error) {
	v, err := VerifyCertificate(env, roots, now)
	if err != nil {
		return nil, err
	}
	set, err := VerifyRevocations(revocations, roots, now)
	if err != nil {
		return nil, err
	}
	if set.Revoked(v.Certificate.Serial) {
		return nil, ErrRevoked
	}
	return v, nil
}

const possessionDomain = "quiltmesh/node-possession/v0\x00"

// SignPossession signs a domain-separated node-key possession challenge used
// in the session handshake. context should bind the challenge nonce/session
// and role certificate serial.
func SignPossession(priv ed25519.PrivateKey, context []byte) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid node private key length")
	}
	if len(context) > 4096 {
		return nil, errors.New("possession context too large")
	}
	msg := append([]byte(possessionDomain), context...)
	return ed25519.Sign(priv, msg), nil
}

// VerifyPossession checks a node-key possession signature against the public
// key certified by the role certificate.
func VerifyPossession(pub ed25519.PublicKey, context, sig []byte) error {
	if len(pub) != ed25519.PublicKeySize || len(context) > 4096 || len(sig) != ed25519.SignatureSize {
		return ErrNodeProof
	}
	msg := append([]byte(possessionDomain), context...)
	if !ed25519.Verify(pub, msg, sig) {
		return ErrNodeProof
	}
	return nil
}
