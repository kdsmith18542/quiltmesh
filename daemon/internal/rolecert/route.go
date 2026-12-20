package rolecert

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

const maxRouteArtifactBytes = 8 << 20

// DecodeEnvelope parses one DSSE envelope strictly: unknown fields, trailing
// JSON and oversized artifacts fail closed.
func DecodeEnvelope(raw []byte) (*provenance.Envelope, error) {
	if len(raw) > maxRouteArtifactBytes {
		return nil, errors.New("rolecert: envelope too large")
	}
	var env provenance.Envelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return nil, errors.New("rolecert: invalid envelope JSON")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("rolecert: trailing data after envelope")
	}
	if env.PayloadType == "" || env.Payload == "" || len(env.Signatures) == 0 {
		return nil, errors.New("rolecert: incomplete envelope")
	}
	return &env, nil
}

func readEnvelope(path, label string) (*provenance.Envelope, error) {
	if path == "" {
		return nil, fmt.Errorf("rolecert: empty %s path", label)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("rolecert: %s must be a regular file", label)
	}
	if info.Size() > maxRouteArtifactBytes {
		return nil, fmt.Errorf("rolecert: %s too large", label)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	env, err := DecodeEnvelope(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	return env, nil
}

// RouteVerifier holds pinned operator roots plus one optional node role
// certificate and any signed revocation lists. Verification happens on every
// Labels call so expiry and revocation fail closed to ordinary-donor status.
type RouteVerifier struct {
	roots       []Root
	cert        *provenance.Envelope
	revocations []*provenance.Envelope
}

// NewRouteVerifier validates roots, certificate and revocation-list envelope
// structure. Signatures, expiry and revocation are checked per request by
// Labels/Verified so an expired or revoked certificate silently loses operator
// trust instead of raising it.
func NewRouteVerifier(roots []Root, cert *provenance.Envelope, revocations []*provenance.Envelope) (*RouteVerifier, error) {
	if len(roots) == 0 {
		return nil, errors.New("rolecert: route verifier needs at least one pinned root")
	}
	names := map[string]bool{}
	keys := map[provenance.SignerKeys]bool{}
	copiedRoots := make([]Root, 0, len(roots))
	for i, r := range roots {
		if err := ValidateRoot(r); err != nil {
			return nil, fmt.Errorf("rolecert: root %d: %w", i, err)
		}
		if names[r.Name] {
			return nil, fmt.Errorf("rolecert: duplicate root name %q", r.Name)
		}
		if keys[r.Keys] {
			return nil, errors.New("rolecert: duplicate root keys")
		}
		names[r.Name] = true
		keys[r.Keys] = true
		copiedRoots = append(copiedRoots, r)
	}
	if cert != nil {
		if cert.PayloadType != CertificatePayloadType {
			return nil, errors.New("rolecert: operator certificate has wrong payload type")
		}
	}
	copiedRevs := make([]*provenance.Envelope, 0, len(revocations))
	for i, env := range revocations {
		if env == nil || env.PayloadType != RevocationListPayloadType {
			return nil, fmt.Errorf("rolecert: revocation list %d has wrong payload type", i)
		}
		copied := *env
		copied.Signatures = append([]provenance.Signature(nil), env.Signatures...)
		copiedRevs = append(copiedRevs, &copied)
	}
	var certCopy *provenance.Envelope
	if cert != nil {
		c := *cert
		c.Signatures = append([]provenance.Signature(nil), cert.Signatures...)
		certCopy = &c
	}
	return &RouteVerifier{roots: copiedRoots, cert: certCopy, revocations: copiedRevs}, nil
}

// LoadRouteVerifier loads strict pinned roots, an optional role certificate
// and optional signed revocation lists from disk. File/config errors fail
// startup; expired, revoked or invalid certificates fall back to ordinary
// donor labels at request time.
func LoadRouteVerifier(rootsPath, certPath string, revocationPaths []string) (*RouteVerifier, error) {
	roots, err := LoadRootsFile(rootsPath)
	if err != nil {
		return nil, err
	}
	var cert *provenance.Envelope
	if certPath != "" {
		cert, err = readEnvelope(certPath, "operator certificate")
		if err != nil {
			return nil, err
		}
	}
	revs := make([]*provenance.Envelope, 0, len(revocationPaths))
	for _, path := range revocationPaths {
		env, err := readEnvelope(path, "operator revocation list")
		if err != nil {
			return nil, err
		}
		revs = append(revs, env)
	}
	return NewRouteVerifier(roots, cert, revs)
}

// CertificateEnvelope returns a defensive copy of the configured route role
// certificate envelope (nil when none is configured). Callers must still
// verify it and prove possession of its node key before trusting or forwarding
// it as an operator credential.
func (v *RouteVerifier) CertificateEnvelope() *provenance.Envelope {
	if v == nil || v.cert == nil {
		return nil
	}
	c := *v.cert
	c.Signatures = append([]provenance.Signature(nil), v.cert.Signatures...)
	return &c
}

// VerifyRouteOperator verifies a peer's role certificate against this
// verifier's pinned operator roots and revocation lists, including the
// session-bound node-key possession challenge. It is used by Shared route
// verification to derive daemon-owned operator labels and fails closed.
func (v *RouteVerifier) VerifyRouteOperator(certEnv *provenance.Envelope, possessionContext, possessionSig []byte, now time.Time) (*VerifiedCertificate, error) {
	if v == nil || len(v.roots) == 0 {
		return nil, ErrUntrustedRoot
	}
	return VerifyRouteOperator(certEnv, v.roots, v.revocations, possessionContext, possessionSig, now)
}

// Verified returns the currently valid operator certificate for this route,
// or nil if the certificate is absent, unknown-root, malformed, expired or
// revoked. Revocation-list errors also fail closed (nil).
func (v *RouteVerifier) Verified(now time.Time) *VerifiedCertificate {
	if v == nil || v.cert == nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	verified, err := VerifyCertificateWithRevocations(v.cert, v.roots, v.revocations, now)
	if err != nil {
		return nil
	}
	return verified
}

// Labels derives three independent labels from the actual route facts and the
// currently valid certificate. Invalid/expired/revoked certificates fall back
// to ordinary-donor status; Local routes never carry operator labels.
func (v *RouteVerifier) Labels(in LabelInput, now time.Time) (Labels, error) {
	in.Operator = nil
	if !in.Local {
		in.Operator = v.Verified(now)
	}
	return DeriveLabels(in)
}

// RouteLabeler adapts a RouteVerifier to the daemon API without exposing
// certificate internals; unknown modes fail closed to Local/ordinary.
type RouteLabeler struct {
	Verifier *RouteVerifier
	Now      func() time.Time
}

// NewRouteLabeler constructs a daemon labeler with an injectable clock for
// tests (nil uses time.Now).
func NewRouteLabeler(v *RouteVerifier, now func() time.Time) *RouteLabeler {
	if now == nil {
		now = time.Now
	}
	return &RouteLabeler{Verifier: v, Now: now}
}

// Labels implements the api.RouteLabeler contract. local routes always derive
// local-private labels; shared routes use the verified operator certificate
// when present and otherwise ordinary-donor labels.
func (l *RouteLabeler) Labels(local, manifestSigned, attestationVerified bool, spotCheck string) (Labels, error) {
	in := LabelInput{
		Local:               local,
		ManifestSigned:      manifestSigned,
		AttestationVerified: attestationVerified,
		SpotCheck:           spotCheck,
	}
	now := time.Now()
	if l != nil && l.Now != nil {
		now = l.Now()
	}
	if l == nil || l.Verifier == nil {
		return DeriveLabels(in)
	}
	return l.Verifier.Labels(in, now)
}

// VerifyRouteOperator performs request-time role verification including a
// domain-separated node-key possession challenge for the session handshake.
func VerifyRouteOperator(certEnv *provenance.Envelope, roots []Root, revocations []*provenance.Envelope, possessionContext, possessionSig []byte, now time.Time) (*VerifiedCertificate, error) {
	v, err := VerifyCertificateWithRevocations(certEnv, roots, revocations, now)
	if err != nil {
		return nil, err
	}
	if err := VerifyPossession(v.NodeKey, possessionContext, possessionSig); err != nil {
		return nil, err
	}
	return v, nil
}
