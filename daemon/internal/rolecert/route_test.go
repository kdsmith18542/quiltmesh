package rolecert

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

func writeRouteArtifact(t *testing.T, dir, name string, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRouteVerifierLabelsFailClosedOnExpiryAndRevocation(t *testing.T) {
	root, signer := testRoot(t, "project", true)
	roots := []Root{root}
	now := baseTime()
	cert := validCert(t, RoleBoost, PrivacySharedDonorReadable)
	certEnv, err := SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewRouteVerifier(roots, certEnv, nil)
	if err != nil {
		t.Fatal(err)
	}
	labels, err := v.Labels(LabelInput{ManifestSigned: true, SpotCheck: SpotCheckPassed}, now)
	if err != nil {
		t.Fatal(err)
	}
	if labels.OperatorProvenance != OperatorProjectBoost || !labels.Verification.OperatorRole ||
		labels.ContentReadability != ReadabilitySharedDonorReadable ||
		labels.Verification.Manifest != ManifestSigned || labels.Verification.SpotCheck != SpotCheckPassed {
		t.Fatalf("valid operator labels = %+v", labels)
	}

	// Expiry (including exact boundary) falls back to ordinary donor.
	expired, err := v.Labels(LabelInput{}, cert.ExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if expired.OperatorProvenance != OperatorOrdinaryDonor || expired.Verification.OperatorRole {
		t.Fatalf("expired labels = %+v", expired)
	}

	// Revocation falls back to ordinary donor even before expiry.
	revList := RevocationList{
		V: SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(24 * time.Hour),
		Revoked: []string{cert.Serial},
	}
	revEnv, err := SignRevocationList(signer, &revList)
	if err != nil {
		t.Fatal(err)
	}
	revokedVerifier, err := NewRouteVerifier(roots, certEnv, []*provenance.Envelope{revEnv})
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := revokedVerifier.Labels(LabelInput{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if revoked.OperatorProvenance != OperatorOrdinaryDonor || revoked.Verification.OperatorRole {
		t.Fatalf("revoked labels = %+v", revoked)
	}

	// An expired revocation list also fails closed to ordinary donor.
	expiredList := RevocationList{
		V: SchemaVersion, IssuedAt: now.Add(-48 * time.Hour), ExpiresAt: now.Add(-time.Hour),
		Revoked: []string{},
	}
	expiredRevEnv, err := SignRevocationList(signer, &expiredList)
	if err != nil {
		t.Fatal(err)
	}
	expiredRevVerifier, err := NewRouteVerifier(roots, certEnv, []*provenance.Envelope{expiredRevEnv})
	if err != nil {
		t.Fatal(err)
	}
	expiredRevLabels, err := expiredRevVerifier.Labels(LabelInput{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if expiredRevLabels.OperatorProvenance != OperatorOrdinaryDonor || expiredRevLabels.Verification.OperatorRole {
		t.Fatalf("expired revocation labels = %+v", expiredRevLabels)
	}

	// Unknown roots also fall back to ordinary donor, never operator trust.
	otherRoot, _ := testRoot(t, "other", true)
	untrusted, err := NewRouteVerifier([]Root{otherRoot}, certEnv, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := untrusted.Labels(LabelInput{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.OperatorProvenance != OperatorOrdinaryDonor || got.Verification.OperatorRole {
		t.Fatalf("untrusted labels = %+v", got)
	}

	// Local routes never carry operator labels even with a valid certificate.
	local, err := v.Labels(LabelInput{Local: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if local.OperatorProvenance != OperatorNone || local.ContentReadability != ReadabilityLocalPrivate || local.Verification.OperatorRole {
		t.Fatalf("local labels = %+v", local)
	}

	// Attestation claims stay operator-readable unless runtime attestation
	// passed separately.
	attCert := validCert(t, RolePremium, PrivacyAttestedPrivate)
	attEnv, err := SignCertificate(signer, &attCert)
	if err != nil {
		t.Fatal(err)
	}
	attVerifier, err := NewRouteVerifier(roots, attEnv, nil)
	if err != nil {
		t.Fatal(err)
	}
	noAtt, err := attVerifier.Labels(LabelInput{}, now)
	if err != nil || noAtt.OperatorProvenance != OperatorProjectPremium || noAtt.ContentReadability != ReadabilityOperatorReadable {
		t.Fatalf("unattested labels = %+v err=%v", noAtt, err)
	}
	att, err := attVerifier.Labels(LabelInput{AttestationVerified: true}, now)
	if err != nil || att.ContentReadability != ReadabilityAttestedPrivate {
		t.Fatalf("attested labels = %+v err=%v", att, err)
	}
}

func TestLoadRouteVerifierStrictArtifactsAndLabeler(t *testing.T) {
	root, signer := testRoot(t, "project", true)
	roots := []Root{root}
	now := baseTime()
	cert := validCert(t, RoleRelay, PrivacyRelayOnly)
	certEnv, err := SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	revList := RevocationList{
		V: SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(24 * time.Hour),
		Revoked: []string{},
	}
	revEnv, err := SignRevocationList(signer, &revList)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rootsRaw, err := json.Marshal(map[string]any{
		"schema": 0, "operator_roots": []Root{root},
	})
	if err != nil {
		t.Fatal(err)
	}
	rootsPath := filepath.Join(dir, "roots.json")
	if err := os.WriteFile(rootsPath, rootsRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	certPath := writeRouteArtifact(t, dir, "cert.json", certEnv)
	revPath := writeRouteArtifact(t, dir, "rev.json", revEnv)

	verifier, err := LoadRouteVerifier(rootsPath, certPath, []string{revPath})
	if err != nil {
		t.Fatal(err)
	}
	labeler := NewRouteLabeler(verifier, func() time.Time { return now })
	labels, err := labeler.Labels(false, true, false, SpotCheckPending)
	if err != nil {
		t.Fatal(err)
	}
	if labels.OperatorProvenance != OperatorProjectRelay || labels.ContentReadability != ReadabilityRelayOnly ||
		!labels.Verification.OperatorRole || labels.Verification.Manifest != ManifestSigned || labels.Verification.SpotCheck != SpotCheckPending {
		t.Fatalf("relay labels = %+v", labels)
	}
	local, err := labeler.Labels(true, true, false, SpotCheckPassed)
	if err != nil || local.OperatorProvenance != OperatorNone || local.ContentReadability != ReadabilityLocalPrivate {
		t.Fatalf("local labels = %+v err=%v", local, err)
	}

	// Strict envelope decoding rejects unknown fields/trailing data.
	if _, err := DecodeEnvelope([]byte(`{"payloadType":"x","payload":"y","signatures":[],"extra":1}`)); err == nil {
		t.Fatal("accepted envelope with unknown field")
	}
	if _, err := DecodeEnvelope([]byte(`{"payloadType":"x","payload":"y","signatures":[{"keyid":"k","sig":"s"}]} {}`)); err == nil {
		t.Fatal("accepted envelope trailing data")
	}
	// Config errors fail closed, while a structurally valid but bad envelope
	// only falls back to ordinary labels at request time.
	if _, err := NewRouteVerifier(nil, certEnv, nil); err == nil {
		t.Fatal("accepted empty root set")
	}
	if _, err := NewRouteVerifier(roots, &provenance.Envelope{PayloadType: CertificatePayloadType, Payload: "x"}, nil); err != nil {
		t.Fatalf("structurally valid envelope rejected: %v", err)
	}
	if _, err := NewRouteVerifier(roots, certEnv, []*provenance.Envelope{{PayloadType: "wrong"}}); err == nil {
		t.Fatal("accepted revocation envelope with wrong payload type")
	}
	badCert := filepath.Join(dir, "bad-cert.json")
	if err := os.WriteFile(badCert, []byte(`{"payloadType":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRouteVerifier(rootsPath, badCert, nil); err == nil {
		t.Fatal("loaded malformed certificate file")
	}
}

func TestRouteOperatorPossessionAndRevocation(t *testing.T) {
	root, signer := testRoot(t, "partner", false)
	roots := []Root{root}
	now := baseTime()
	nodePub, nodePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := validCert(t, RoleBoost, PrivacyOperatorReadable)
	cert.NodeKey = FormatNodeKey(nodePub)
	certEnv, err := SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	ctx := []byte("handshake-session-1:" + cert.Serial)
	sig, err := SignPossession(nodePriv, ctx)
	if err != nil {
		t.Fatal(err)
	}
	v, err := VerifyRouteOperator(certEnv, roots, nil, ctx, sig, now)
	if err != nil || v.NodeKeyID() != FormatNodeKey(nodePub) {
		t.Fatalf("verify route operator = %+v err=%v", v, err)
	}
	if _, err := VerifyRouteOperator(certEnv, roots, nil, append(ctx, 'x'), sig, now); !errors.Is(err, ErrNodeProof) {
		t.Fatalf("wrong context error = %v", err)
	}
	badSig := append([]byte(nil), sig...)
	badSig[0] ^= 0xff
	if _, err := VerifyRouteOperator(certEnv, roots, nil, ctx, badSig, now); !errors.Is(err, ErrNodeProof) {
		t.Fatalf("tampered proof error = %v", err)
	}
	rev := RevocationList{V: SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour), Revoked: []string{cert.Serial}}
	revEnv, err := SignRevocationList(signer, &rev)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRouteOperator(certEnv, roots, []*provenance.Envelope{revEnv}, ctx, sig, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked route operator error = %v", err)
	}
}

func TestRouteVerifierCertificateEnvelopeCopyAndPeerOperatorCheck(t *testing.T) {
	root, signer := testRoot(t, "project", true)
	roots := []Root{root}
	now := baseTime()
	nodePub, nodePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := validCert(t, RoleBoost, PrivacyOperatorReadable)
	cert.NodeKey = FormatNodeKey(nodePub)
	certEnv, err := SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewRouteVerifier(roots, certEnv, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := verifier.CertificateEnvelope()
	if got == nil || got.PayloadType != CertificatePayloadType || len(got.Signatures) != len(certEnv.Signatures) {
		t.Fatalf("certificate envelope = %+v", got)
	}
	// Mutating the returned copy must not mutate verifier-owned state.
	got.Payload = "tampered"
	if verifier.CertificateEnvelope().Payload == "tampered" {
		t.Fatal("CertificateEnvelope returned internal state")
	}
	ctx := []byte("route-possession-context")
	sig, err := SignPossession(nodePriv, ctx)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifier.VerifyRouteOperator(certEnv, ctx, sig, now)
	if err != nil || verified.NodeKeyID() != FormatNodeKey(nodePub) {
		t.Fatalf("peer operator verification = %+v err=%v", verified, err)
	}
	rev := RevocationList{V: SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour), Revoked: []string{cert.Serial}}
	revEnv, err := SignRevocationList(signer, &rev)
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := NewRouteVerifier(roots, nil, []*provenance.Envelope{revEnv})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revoked.VerifyRouteOperator(certEnv, ctx, sig, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked peer operator error = %v", err)
	}
	var nilVerifier *RouteVerifier
	if _, err := nilVerifier.VerifyRouteOperator(certEnv, ctx, sig, now); !errors.Is(err, ErrUntrustedRoot) {
		t.Fatalf("nil verifier error = %v", err)
	}
}
