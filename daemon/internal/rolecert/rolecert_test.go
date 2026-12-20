package rolecert

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

func testRoot(t *testing.T, name string, project bool) (Root, *provenance.Signer) {
	t.Helper()
	s, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	return Root{Name: name, Project: project, Keys: s.Keys()}, s
}

func testNode(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func baseTime() time.Time {
	return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
}

func validCert(t *testing.T, role Role, privacy PrivacyClass) Certificate {
	t.Helper()
	pub, _ := testNode(t)
	now := baseTime()
	return Certificate{
		V:             SchemaVersion,
		Role:          role,
		NodeKey:       FormatNodeKey(pub),
		PrivacyClass:  privacy,
		Capabilities:  []string{"inference", "setup"},
		IssuedAt:      now.Add(-time.Hour),
		ExpiresAt:     now.Add(24 * time.Hour),
		Serial:        "serial-1",
		RevocationRef: "https://example.invalid/revocations/project-1",
	}
}

func TestCertificateSignVerifyRolesAndRoots(t *testing.T) {
	root, signer := testRoot(t, "project", true)
	roots := []Root{root}
	now := baseTime()
	cases := []struct {
		role    Role
		privacy PrivacyClass
	}{
		{RoleBoost, PrivacyOperatorReadable},
		{RolePremium, PrivacySharedDonorReadable},
		{RolePremium, PrivacyAttestedPrivate},
		{RoleRelay, PrivacyRelayOnly},
	}
	for _, tc := range cases {
		cert := validCert(t, tc.role, tc.privacy)
		env, err := SignCertificate(signer, &cert)
		if err != nil {
			t.Fatalf("%s/%s sign: %v", tc.role, tc.privacy, err)
		}
		v, err := VerifyCertificate(env, roots, now)
		if err != nil {
			t.Fatalf("%s/%s verify: %v", tc.role, tc.privacy, err)
		}
		if v.Certificate.Role != tc.role || v.Certificate.PrivacyClass != tc.privacy ||
			v.Root.Name != "project" || !v.Root.Project || v.NodeKeyID() != cert.NodeKey {
			t.Fatalf("verified = %+v", v)
		}
		if v.NodeKeyID() == "" || len(v.NodeKey) != ed25519.PublicKeySize {
			t.Fatalf("node key = %x", v.NodeKey)
		}
	}

	cert := validCert(t, RoleBoost, PrivacyOperatorReadable)
	env, err := SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	otherRoot, _ := testRoot(t, "other", false)
	if _, err := VerifyCertificate(env, []Root{otherRoot}, now); !errors.Is(err, ErrUntrustedRoot) {
		t.Fatalf("untrusted root error = %v", err)
	}
	if _, err := VerifyCertificate(env, nil, now); !errors.Is(err, ErrUntrustedRoot) {
		t.Fatalf("empty roots error = %v", err)
	}
}

func TestCertificateValidationRejectsBadFields(t *testing.T) {
	root, signer := testRoot(t, "project", true)
	now := baseTime()
	_ = root
	mut := func(fn func(*Certificate)) *Certificate {
		c := validCert(t, RoleBoost, PrivacyOperatorReadable)
		fn(&c)
		return &c
	}
	bad := []struct {
		name string
		cert *Certificate
	}{
		{"nil", nil},
		{"version", mut(func(c *Certificate) { c.V = 1 })},
		{"role", mut(func(c *Certificate) { c.Role = "admin" })},
		{"node prefix", mut(func(c *Certificate) { c.NodeKey = "mldsa65:AAAA" })},
		{"node length", mut(func(c *Certificate) { c.NodeKey = "ed25519:AAAA" })},
		{"privacy", mut(func(c *Certificate) { c.PrivacyClass = "local-private" })},
		{"relay privacy", mut(func(c *Certificate) { c.Role = RoleRelay; c.PrivacyClass = PrivacyOperatorReadable })},
		{"compute relay-only", mut(func(c *Certificate) { c.PrivacyClass = PrivacyRelayOnly })},
		{"cap count", mut(func(c *Certificate) {
			c.Capabilities = make([]string, maxCapabilities+1)
			for i := range c.Capabilities {
				c.Capabilities[i] = "c" + strings.Repeat("a", i)
			}
		})},
		{"cap invalid", mut(func(c *Certificate) { c.Capabilities = []string{"QM-CANARY-PROMPT WITH SPACE"} })},
		{"cap duplicate", mut(func(c *Certificate) { c.Capabilities = []string{"setup", "setup"} })},
		{"missing issued", mut(func(c *Certificate) { c.IssuedAt = time.Time{} })},
		{"missing expires", mut(func(c *Certificate) { c.ExpiresAt = time.Time{} })},
		{"order", mut(func(c *Certificate) { c.ExpiresAt = c.IssuedAt })},
		{"lifetime", mut(func(c *Certificate) { c.ExpiresAt = c.IssuedAt.Add(MaxCertificateTTL + time.Second) })},
		{"serial", mut(func(c *Certificate) { c.Serial = "bad serial" })},
		{"revocation ref", mut(func(c *Certificate) { c.RevocationRef = "https://bad host/x" })},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateCertificate(tc.cert); err == nil {
				t.Fatal("ValidateCertificate accepted invalid cert")
			}
			if _, err := SignCertificate(signer, tc.cert); err == nil {
				t.Fatal("SignCertificate accepted invalid cert")
			}
		})
	}
	// Exactly the maximum lifetime is accepted.
	ok := validCert(t, RoleBoost, PrivacyOperatorReadable)
	ok.IssuedAt = now
	ok.ExpiresAt = now.Add(MaxCertificateTTL)
	if env, err := SignCertificate(signer, &ok); err != nil {
		t.Fatalf("max lifetime rejected: %v", err)
	} else if _, err := VerifyCertificate(env, []Root{root}, now); err != nil {
		t.Fatalf("max lifetime verify: %v", err)
	}
}

func TestCertificateTimeWindows(t *testing.T) {
	root, signer := testRoot(t, "project", true)
	now := baseTime()
	cert := validCert(t, RoleBoost, PrivacyOperatorReadable)
	env, err := SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCertificate(env, []Root{root}, cert.ExpiresAt); !errors.Is(err, ErrCertificateExpired) {
		t.Fatalf("expired at boundary error = %v", err)
	}
	if _, err := VerifyCertificate(env, []Root{root}, cert.ExpiresAt.Add(time.Second)); !errors.Is(err, ErrCertificateExpired) {
		t.Fatalf("expired error = %v", err)
	}
	// Issued slightly in the future is accepted within skew, further fails.
	future := validCert(t, RoleBoost, PrivacyOperatorReadable)
	future.IssuedAt = now.Add(MaxClockSkew + time.Second)
	future.ExpiresAt = future.IssuedAt.Add(time.Hour)
	fenv, err := SignCertificate(signer, &future)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCertificate(fenv, []Root{root}, now); !errors.Is(err, ErrCertificateNotValid) {
		t.Fatalf("future certificate error = %v", err)
	}
	within := validCert(t, RoleBoost, PrivacyOperatorReadable)
	within.IssuedAt = now.Add(MaxClockSkew / 2)
	within.ExpiresAt = within.IssuedAt.Add(time.Hour)
	wenv, err := SignCertificate(signer, &within)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCertificate(wenv, []Root{root}, now); err != nil {
		t.Fatalf("within skew rejected: %v", err)
	}
}

func TestCertificateRejectsNonCanonicalTamperingAndContentFields(t *testing.T) {
	root, signer := testRoot(t, "project", true)
	now := baseTime()
	cert := validCert(t, RoleBoost, PrivacyOperatorReadable)
	env, err := SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	// Tampering the payload without resigning fails hybrid signature checks.
	tampered := *env
	rawPayload, _ := json.Marshal(cert)
	tampered.Payload = strings.Replace(string(env.Payload), "serial-1", "serial-2", 1)
	if tampered.Payload == env.Payload {
		// Base64 payload changes; alter a signature byte instead as fallback.
		tampered = *env
		tampered.Signatures = append([]provenance.Signature(nil), env.Signatures...)
		tampered.Signatures[0].Sig = "AAAA"
	}
	if _, err := VerifyCertificate(&tampered, []Root{root}, now); err == nil {
		t.Fatal("tampered certificate verified")
	}

	// A validly signed payload with an extra content-like field is rejected by
	// canonical comparison and the error never echoes the canary.
	canary := "QM-ROLECERT-CANARY-PROMPT-7c2f"
	var generic map[string]any
	if err := json.Unmarshal(rawPayload, &generic); err != nil {
		t.Fatal(err)
	}
	generic["prompt"] = canary
	extraRaw, err := json.Marshal(generic)
	if err != nil {
		t.Fatal(err)
	}
	extraEnv, err := signer.Sign(CertificatePayloadType, extraRaw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCertificate(extraEnv, []Root{root}, now); !errors.Is(err, provenance.ErrCanonicalMismatch) {
		t.Fatalf("extra field error = %v", err)
	} else if strings.Contains(err.Error(), canary) {
		t.Fatalf("error leaked content canary: %v", err)
	}
	// Signed non-canonical (whitespace) payload also fails canonical check.
	pretty, _ := json.MarshalIndent(cert, "", " ")
	prettyEnv, err := signer.Sign(CertificatePayloadType, append([]byte(" "), pretty...))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCertificate(prettyEnv, []Root{root}, now); !errors.Is(err, provenance.ErrCanonicalMismatch) {
		t.Fatalf("non-canonical error = %v", err)
	}
}

func TestRevocationListsFailClosed(t *testing.T) {
	root, signer := testRoot(t, "project", true)
	roots := []Root{root}
	now := baseTime()
	cert := validCert(t, RoleBoost, PrivacyOperatorReadable)
	certEnv, err := SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	list := RevocationList{
		V:         SchemaVersion,
		IssuedAt:  now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
		Revoked:   []string{"serial-1", "serial-2"},
	}
	listEnv, err := SignRevocationList(signer, &list)
	if err != nil {
		t.Fatal(err)
	}
	v, err := VerifyRevocationList(listEnv, roots, now)
	if err != nil {
		t.Fatalf("verify revocation list: %v", err)
	}
	if v.List.Revoked[0] != "serial-1" || v.Root.Name != "project" {
		t.Fatalf("verified list = %+v", v)
	}
	if _, err := VerifyCertificateWithRevocations(certEnv, roots, []*provenance.Envelope{listEnv}, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked certificate error = %v", err)
	}
	other := cert
	other.Serial = "serial-3"
	otherEnv, err := SignCertificate(signer, &other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCertificateWithRevocations(otherEnv, roots, []*provenance.Envelope{listEnv}, now); err != nil {
		t.Fatalf("unrevoked certificate rejected: %v", err)
	}
	// Missing/empty revocation set leaves the certificate valid.
	if _, err := VerifyCertificateWithRevocations(otherEnv, roots, nil, now); err != nil {
		t.Fatalf("no revocation lists rejected: %v", err)
	}

	expired := list
	expired.ExpiresAt = now
	expiredEnv, err := SignRevocationList(signer, &expired)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRevocationList(expiredEnv, roots, now); !errors.Is(err, ErrRevocationExpired) {
		t.Fatalf("expired revocation list error = %v", err)
	}
	future := list
	future.IssuedAt = now.Add(MaxClockSkew + time.Second)
	future.ExpiresAt = future.IssuedAt.Add(time.Hour)
	futureEnv, err := SignRevocationList(signer, &future)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRevocationList(futureEnv, roots, now); !errors.Is(err, ErrRevocationNotValid) {
		t.Fatalf("future revocation list error = %v", err)
	}
	otherRoot, otherSigner := testRoot(t, "other", false)
	_ = otherRoot
	untrustedEnv, err := SignRevocationList(otherSigner, &list)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRevocationList(untrustedEnv, roots, now); !errors.Is(err, ErrUntrustedRoot) {
		t.Fatalf("untrusted revocation list error = %v", err)
	}
	// One invalid list in a set fails the whole set closed.
	if _, err := VerifyRevocations([]*provenance.Envelope{listEnv, untrustedEnv}, roots, now); !errors.Is(err, ErrUntrustedRoot) {
		t.Fatalf("mixed revocation set error = %v", err)
	}

	for name, mut := range map[string]func(*RevocationList){
		"version":   func(l *RevocationList) { l.V = 1 },
		"missing":   func(l *RevocationList) { l.IssuedAt = time.Time{} },
		"order":     func(l *RevocationList) { l.ExpiresAt = l.IssuedAt },
		"lifetime":  func(l *RevocationList) { l.ExpiresAt = l.IssuedAt.Add(MaxRevocationListTTL + time.Second) },
		"serial":    func(l *RevocationList) { l.Revoked = []string{"bad serial"} },
		"duplicate": func(l *RevocationList) { l.Revoked = []string{"a", "a"} },
		"too many": func(l *RevocationList) {
			l.Revoked = make([]string, maxRevoked+1)
			for i := range l.Revoked {
				l.Revoked[i] = "s" + strings.Repeat("a", i+1)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := list
			mut(&bad)
			if err := ValidateRevocationList(&bad); err == nil {
				t.Fatal("accepted invalid revocation list")
			}
		})
	}
	// Extra field in a validly signed revocation payload fails canonically.
	var generic map[string]any
	raw, _ := json.Marshal(list)
	_ = json.Unmarshal(raw, &generic)
	generic["answer"] = "QM-CANARY"
	extraRaw, _ := json.Marshal(generic)
	extraEnv, _ := signer.Sign(RevocationListPayloadType, extraRaw)
	if _, err := VerifyRevocationList(extraEnv, roots, now); !errors.Is(err, provenance.ErrCanonicalMismatch) {
		t.Fatalf("extra revocation field error = %v", err)
	}
}

func TestRootsParsingAndValidation(t *testing.T) {
	rootA, _ := testRoot(t, "project", true)
	rootB, _ := testRoot(t, "partner-relay", false)
	valid := map[string]any{
		"schema":         0,
		"operator_roots": []Root{rootA, rootB},
	}
	raw, _ := json.Marshal(valid)
	roots, err := ParseRoots(raw)
	if err != nil || len(roots) != 2 || roots[0].Name != "project" || !roots[0].Project || roots[1].Project {
		t.Fatalf("roots = %+v err=%v", roots, err)
	}
	path := filepath.Join(t.TempDir(), "operator-roots.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if loaded, err := LoadRootsFile(path); err != nil || len(loaded) != 2 {
		t.Fatalf("LoadRootsFile = %+v err=%v", loaded, err)
	}
	if _, err := LoadRootsFile(""); err == nil {
		t.Fatal("empty path accepted")
	}

	cases := map[string]any{
		"unknown field": map[string]any{"schema": 0, "operator_roots": []Root{rootA}, "extra": 1},
		"no roots":      map[string]any{"schema": 0, "operator_roots": []Root{}},
		"bad schema":    map[string]any{"schema": 1, "operator_roots": []Root{rootA}},
		"dup name":      map[string]any{"schema": 0, "operator_roots": []Root{rootA, {Name: rootA.Name, Project: false, Keys: rootB.Keys}}},
		"dup keys":      map[string]any{"schema": 0, "operator_roots": []Root{rootA, {Name: "other", Keys: rootA.Keys}}},
		"bad root name": map[string]any{"schema": 0, "operator_roots": []Root{{Name: "bad\nname", Keys: rootA.Keys}}},
		"bad keys":      map[string]any{"schema": 0, "operator_roots": []Root{{Name: "project", Keys: provenance.SignerKeys{Ed25519: "ed25519:AAAA", MLDSA65: "mldsa65:AAAA"}}}},
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(value)
			if _, err := ParseRoots(raw); err == nil {
				t.Fatal("accepted invalid operator roots")
			}
		})
	}
}

func TestNodePossessionProof(t *testing.T) {
	pub, priv := testNode(t)
	otherPub, _ := testNode(t)
	ctx := []byte("cert-serial-1:nonce-123")
	sig, err := SignPossession(priv, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyPossession(pub, ctx, sig); err != nil {
		t.Fatalf("valid proof rejected: %v", err)
	}
	if err := VerifyPossession(otherPub, ctx, sig); !errors.Is(err, ErrNodeProof) {
		t.Fatalf("wrong key error = %v", err)
	}
	if err := VerifyPossession(pub, []byte("other-context"), sig); !errors.Is(err, ErrNodeProof) {
		t.Fatalf("wrong context error = %v", err)
	}
	badSig := append([]byte(nil), sig...)
	badSig[0] ^= 0xff
	if err := VerifyPossession(pub, ctx, badSig); !errors.Is(err, ErrNodeProof) {
		t.Fatalf("tampered proof error = %v", err)
	}
	if _, err := SignPossession([]byte{1, 2}, ctx); err == nil {
		t.Fatal("accepted short private key")
	}
	if _, err := SignPossession(priv, make([]byte, 4097)); err == nil {
		t.Fatal("accepted oversized context")
	}
}
