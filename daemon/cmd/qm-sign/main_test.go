package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

func TestSignWorkflow(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "operator.key.json")
	rootsPath := filepath.Join(dir, "roots.json")
	var pubOut bytes.Buffer
	if err := run([]string{"keygen", "-out", keyPath, "-trust-root", rootsPath}, &pubOut, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(pubOut.String()) == "" {
		t.Fatal("keygen printed no public keys")
	}
	roots, err := catalog.LoadTrustRoots(rootsPath)
	if err != nil || len(roots) != 1 {
		t.Fatalf("roots = %v err=%v", roots, err)
	}
	if st, err := os.Stat(keyPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode = %v err=%v", st, err)
	}
	// Refuse to overwrite an existing private key.
	if err := run([]string{"keygen", "-out", keyPath}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("keygen overwrote existing key")
	}

	keyRaw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := provenance.DecodeSigner(keyRaw)
	if err != nil {
		t.Fatal(err)
	}

	entries, err := catalog.Load()
	if err != nil || len(entries) == 0 {
		t.Fatalf("catalog: %v", err)
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	writeJSONTest(t, manifestPath, entries[0].Manifest)
	manifestEnv := filepath.Join(dir, "signed", "manifest.dsse.json")
	if err := run([]string{"manifest", "-key", keyPath, "-in", manifestPath, "-out", manifestEnv}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var env provenance.Envelope
	readJSONTest(t, manifestEnv, &env)
	if _, tiler, err := provenance.VerifyManifest(&env, []provenance.TrustedTiler{{Name: "op", Keys: signer.Keys()}}); err != nil || tiler.Name != "op" {
		t.Fatalf("signed manifest verify: tiler=%v err=%v", tiler, err)
	}

	listPath := filepath.Join(dir, "tiler-list.json")
	writeJSONTest(t, listPath, provenance.TilerList{
		Schema:  0,
		Tilers:  []provenance.TrustedTiler{{Name: "op", Keys: signer.Keys()}},
		Expires: time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second),
	})
	listEnvPath := filepath.Join(dir, "signed", "tiler-list.json")
	if err := run([]string{"tiler-list", "-key", keyPath, "-in", listPath, "-out", listEnvPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	readJSONTest(t, listEnvPath, &env)
	if _, err := provenance.VerifyTilerList(&env, roots, time.Now()); err != nil {
		t.Fatalf("signed tiler list verify: %v", err)
	}

	tombPath := filepath.Join(dir, "tombstone.json")
	writeJSONTest(t, tombPath, provenance.Tombstone{
		Manifest: "man:" + strings.Repeat("ab", 32),
		Reason:   "takedown",
		By:       "op",
		Time:     time.Now().UTC().Truncate(time.Second),
	})
	tombEnvPath := filepath.Join(dir, "signed", "tombstones", "t.json")
	if err := run([]string{"tombstone", "-key", keyPath, "-in", tombPath, "-out", tombEnvPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	readJSONTest(t, tombEnvPath, &env)
	if _, _, err := provenance.VerifyTombstone(&env); err != nil {
		t.Fatalf("signed tombstone verify: %v", err)
	}

	// A world-readable key file is rejected by signing commands.
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"manifest", "-key", keyPath, "-in", manifestPath, "-out", filepath.Join(dir, "x.json")}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("signed with world-readable key file")
	}
}

func writeJSONTest(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readJSONTest(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}
