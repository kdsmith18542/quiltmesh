package relayconfig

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
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
)

func testRoot(t *testing.T) (rolecert.Root, *provenance.Signer) {
	t.Helper()
	s, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	return rolecert.Root{Name: "project", Project: true, Keys: s.Keys()}, s
}

func relayCert(t *testing.T, rootSigner *provenance.Signer, role rolecert.Role, privacy rolecert.PrivacyClass, serial string, now time.Time) (*provenance.Envelope, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: role, NodeKey: rolecert.FormatNodeKey(pub),
		PrivacyClass: privacy, Capabilities: []string{"setup", "inference"},
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Serial: serial, RevocationRef: "https://example.invalid/revocations/" + serial,
	}
	env, err := rolecert.SignCertificate(rootSigner, &cert)
	if err != nil {
		t.Fatal(err)
	}
	return env, rolecert.FormatNodeKey(pub)
}

func validConfig(t *testing.T, now time.Time) (*Config, rolecert.Root, *provenance.Signer) {
	t.Helper()
	root, signer := testRoot(t)
	c1, _ := relayCert(t, signer, rolecert.RoleRelay, rolecert.PrivacyRelayOnly, "relay-a-1", now)
	c2, _ := relayCert(t, signer, rolecert.RoleRelay, rolecert.PrivacyRelayOnly, "relay-b-1", now)
	cfg := &Config{Schema: SchemaVersion, Relays: []RelayEntry{
		{ID: "relay-a", Name: "Relay A", Operator: "op-alpha", URL: "https://relay-a.example:443",
			RoleCert: c1, RetentionDays: 7, PrivacyNoteURL: "https://relay-a.example/privacy", Contact: "ops@relay-a.example"},
		{ID: "relay-b", Name: "Relay B", Operator: "op-beta", URL: "wss://relay-b.example/relay",
			RoleCert: c2, RetentionDays: 3, PrivacyNoteURL: "https://relay-b.example/privacy", Contact: "ops@relay-b.example"},
	}}
	return cfg, root, signer
}

func TestRelayConfigValidationRevocationsAndSplitTrust(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	cfg, root, signer := validConfig(t, now)
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	relays, err := ValidateConfig(parsed, []rolecert.Root{root}, now)
	if err != nil || len(relays) != 2 {
		t.Fatalf("validate config = %+v err=%v", relays, err)
	}
	if relays[0].NodeKeyID == "" || relays[0].Certificate.Certificate.Role != rolecert.RoleRelay {
		t.Fatalf("verified relay metadata = %+v", relays[0])
	}
	if err := ValidateUnlinkableSplitTrust(relays, []string{"compute-gamma"}); err != nil {
		t.Fatalf("independent split trust rejected: %v", err)
	}
	if err := ValidateUnlinkableSplitTrust(relays, []string{"op-alpha"}); !errors.Is(err, ErrSplitTrust) {
		t.Fatalf("colluding compute operator error = %v", err)
	}
	if err := ValidateUnlinkableSplitTrust(relays[:1], nil); !errors.Is(err, ErrSplitTrust) {
		t.Fatalf("single relay split trust error = %v", err)
	}
	sameOp := append([]VerifiedRelay(nil), relays...)
	sameOp[1].Entry.Operator = sameOp[0].Entry.Operator
	if err := ValidateUnlinkableSplitTrust(sameOp, nil); !errors.Is(err, ErrSplitTrust) {
		t.Fatalf("same relay operator error = %v", err)
	}

	// Wrong role/privacy, expired certificate, unknown root and revoked cert fail.
	badRole, _ := relayCert(t, signer, rolecert.RoleBoost, rolecert.PrivacySharedDonorReadable, "bad-role", now)
	cfgBad := *cfg
	cfgBad.Relays = append([]RelayEntry(nil), cfg.Relays...)
	cfgBad.Relays[0].RoleCert = badRole
	if _, err := ValidateConfig(&cfgBad, []rolecert.Root{root}, now); !errors.Is(err, ErrRoleCert) {
		t.Fatalf("wrong role error = %v", err)
	}
	if _, err := ValidateConfig(cfg, []rolecert.Root{root}, now.Add(2*time.Hour)); !errors.Is(err, ErrRoleCert) {
		t.Fatalf("expired cert error = %v", err)
	}
	otherRoot, _ := testRoot(t)
	if _, err := ValidateConfig(cfg, []rolecert.Root{otherRoot}, now); !errors.Is(err, ErrRoleCert) {
		t.Fatalf("unknown root error = %v", err)
	}
	revList := rolecert.RevocationList{V: rolecert.SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour), Revoked: []string{"relay-a-1"}}
	revEnv, err := rolecert.SignRevocationList(signer, &revList)
	if err != nil {
		t.Fatal(err)
	}
	revoked := *cfg
	revoked.Relays = append([]RelayEntry(nil), cfg.Relays...)
	revoked.Relays[0].Revocations = []*provenance.Envelope{revEnv}
	if _, err := ValidateConfig(&revoked, []rolecert.Root{root}, now); !errors.Is(err, ErrRoleCert) {
		t.Fatalf("revoked relay cert error = %v", err)
	}

	// Duplicate node key/id/url and unsafe fields reject.
	dup := *cfg
	dup.Relays = append([]RelayEntry(nil), cfg.Relays...)
	dup.Relays[1].RoleCert = dup.Relays[0].RoleCert
	if _, err := ValidateConfig(&dup, []rolecert.Root{root}, now); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate node key error = %v", err)
	}
	for name, mutate := range map[string]func(*RelayEntry){
		"http url":      func(e *RelayEntry) { e.URL = "http://relay.example" },
		"userinfo":      func(e *RelayEntry) { e.URL = "https://user@relay.example" },
		"bad retention": func(e *RelayEntry) { e.RetentionDays = 8 },
		"bad privacy":   func(e *RelayEntry) { e.PrivacyNoteURL = "http://relay.example/privacy" },
		"bad contact":   func(e *RelayEntry) { e.Contact = "bad contact with spaces" },
		"missing cert":  func(e *RelayEntry) { e.RoleCert = nil },
	} {
		bad := *cfg
		bad.Relays = append([]RelayEntry(nil), cfg.Relays...)
		mutate(&bad.Relays[0])
		if _, err := ValidateConfig(&bad, []rolecert.Root{root}, now); !errors.Is(err, ErrInvalidRelay) {
			t.Fatalf("%s error = %v", name, err)
		}
	}
	// Strict parse rejects unknown/canary/trailing JSON.
	var generic map[string]any
	_ = json.Unmarshal(raw, &generic)
	generic["prompt"] = "QM-RELAYCONFIG-CANARY"
	badRaw, _ := json.Marshal(generic)
	if _, err := ParseConfig(badRaw); err == nil {
		t.Fatal("accepted unknown config field")
	} else if strings.Contains(err.Error(), "QM-RELAYCONFIG") {
		t.Fatalf("parse error echoed canary: %v", err)
	}
	if _, err := ParseConfig(append(raw, []byte("{}")...)); err == nil {
		t.Fatal("accepted trailing config JSON")
	}
	if _, err := ParseConfig(nil); err == nil {
		t.Fatal("accepted empty config")
	}
}

func TestRelayVerifierRuntimeURLMatchingRevocationAndLoad(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	cfg, root, signer := validConfig(t, now)
	verifier, err := NewVerifier(cfg, []rolecert.Root{root})
	if err != nil {
		t.Fatalf("new relay verifier: %v", err)
	}
	if relays, err := verifier.Verify(now); err != nil || len(relays) != 2 {
		t.Fatalf("verify relays = %+v err=%v", relays, err)
	}
	for _, url := range []string{
		"https://relay-a.example:443",
		"https://RELAY-A.EXAMPLE/",
		"wss://relay-b.example/relay",
		"https://relay-b.example/relay/",
	} {
		if !verifier.AllowsURL(url, now) {
			t.Fatalf("verifier rejected configured relay URL %q", url)
		}
	}
	for _, url := range []string{
		"http://relay-a.example",
		"https://relay-a.example:8443",
		"https://relay-c.example",
		"https://relay-b.example/other",
		"https://user@relay-a.example",
		"https://relay-a.example/?q=1",
	} {
		if verifier.AllowsURL(url, now) {
			t.Fatalf("verifier accepted unconfigured relay URL %q", url)
		}
	}
	// Expired relay certificates fail closed at request time.
	if verifier.AllowsURL("https://relay-a.example", now.Add(2*time.Hour)) {
		t.Fatal("verifier accepted expired relay certificate")
	}
	// Revocation lists are re-checked and only affect the revoked relay.
	revList := rolecert.RevocationList{
		V: rolecert.SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Revoked: []string{"relay-a-1"},
	}
	revEnv, err := rolecert.SignRevocationList(signer, &revList)
	if err != nil {
		t.Fatal(err)
	}
	revokedCfg := *cfg
	revokedCfg.Relays = append([]RelayEntry(nil), cfg.Relays...)
	revokedCfg.Relays[0].Revocations = []*provenance.Envelope{revEnv}
	revokedVerifier, err := NewVerifier(&revokedCfg, []rolecert.Root{root})
	if err != nil {
		t.Fatal(err)
	}
	if revokedVerifier.AllowsURL("https://relay-a.example", now) {
		t.Fatal("verifier accepted revoked relay certificate")
	}
	if !revokedVerifier.AllowsURL("wss://relay-b.example/relay", now) {
		t.Fatal("revoked relay affected unrelated relay")
	}
	// Strict Verifier loading accepts a config/roots pair on disk.
	dir := t.TempDir()
	cfgRaw, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(dir, "relays.json")
	if err := os.WriteFile(cfgPath, cfgRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	rootsRaw, _ := json.Marshal(map[string]any{"schema": 0, "operator_roots": []rolecert.Root{root}})
	rootsPath := filepath.Join(dir, "roots.json")
	if err := os.WriteFile(rootsPath, rootsRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadVerifier(cfgPath, rootsPath)
	if err != nil || !loaded.AllowsURL("https://relay-a.example", now) {
		t.Fatalf("LoadVerifier = %v err=%v", loaded, err)
	}
	if _, err := NewVerifier(cfg, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil roots error = %v", err)
	}
	dupURL := *cfg
	dupURL.Relays = append([]RelayEntry(nil), cfg.Relays...)
	dupURL.Relays[1].URL = "https://relay-a.example"
	if _, err := NewVerifier(&dupURL, []rolecert.Root{root}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate canonical URL error = %v", err)
	}
}
