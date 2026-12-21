package main

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
)

// testMaintainerTrust is a pinned project operator root plus a signed
// revocation snapshot. Whole-model Shared routes are maintainer-only, so
// tests that exercise the whole-model route run their donors as certified
// maintainer nodes.
type testMaintainerTrust struct {
	signer    *provenance.Signer
	dir       string
	rootsPath string
	revPath   string
}

func writeTestJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newTestMaintainerTrust(t *testing.T, dir string) *testMaintainerTrust {
	t.Helper()
	signer, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := &testMaintainerTrust{
		signer: signer, dir: dir,
		rootsPath: filepath.Join(dir, "maintainer-roots.json"),
		revPath:   filepath.Join(dir, "maintainer-revocation.json"),
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: signer.Keys()}
	writeTestJSON(t, m.rootsPath, map[string]any{"schema": 0, "operator_roots": []rolecert.Root{root}})
	now := time.Now().UTC()
	revEnv, err := rolecert.SignRevocationList(signer, &rolecert.RevocationList{
		V: rolecert.SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(24 * time.Hour),
		Revoked: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeTestJSON(t, m.revPath, revEnv)
	return m
}

// requesterArgs pins the maintainer roots on a requester daemon so it can
// verify maintainer whole-model routes.
func (m *testMaintainerTrust) requesterArgs() []string {
	return []string{"-operator-roots", m.rootsPath, "-operator-revocation", m.revPath}
}

// maintainerDonor certifies nodePub as a maintainer (boost) node, seeds
// govStateDir with the maintainer governor profile and returns the donor
// daemon's operator flags.
func (m *testMaintainerTrust) maintainerDonor(t *testing.T, nodePub ed25519.PublicKey, govStateDir, serial string) []string {
	t.Helper()
	now := time.Now().UTC()
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleBoost, NodeKey: rolecert.FormatNodeKey(nodePub),
		PrivacyClass: rolecert.PrivacyOperatorReadable, Capabilities: []string{"inference"},
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Serial: serial, RevocationRef: "https://example.invalid/revocations",
	}
	certEnv, err := rolecert.SignCertificate(m.signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(m.dir, serial+"-cert.json")
	writeTestJSON(t, certPath, certEnv)
	seedMaintainerGovernor(t, govStateDir)
	return []string{"-operator-roots", m.rootsPath, "-operator-cert", certPath, "-operator-revocation", m.revPath}
}

// seedMaintainerGovernor writes the maintainer governor profile into a
// governor state dir before the governor starts.
func seedMaintainerGovernor(t *testing.T, govStateDir string) {
	t.Helper()
	if err := os.MkdirAll(govStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := watchdog.OpenEnvelopeStore(govStateDir)
	if err != nil {
		t.Fatal(err)
	}
	env := governor.DefaultEnvelope()
	env.Operator = true
	if err := store.Save(env); err != nil {
		t.Fatal(err)
	}
}
