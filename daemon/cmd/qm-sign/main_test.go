package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/attest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relayconfig"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/update"
	"runtime"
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
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(keyPath); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("key mode = %v err=%v", st, err)
		}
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
	if runtime.GOOS != "windows" {
		if err := os.Chmod(keyPath, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := run([]string{"manifest", "-key", keyPath, "-in", manifestPath, "-out", filepath.Join(dir, "x.json")}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatal("signed with world-readable key file")
		}
	}
}

func TestRoleCertAndRevocationWorkflow(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "operator-root.key.json")
	rootsPath := filepath.Join(dir, "operator-roots.json")
	if err := run([]string{"keygen", "-out", keyPath, "-operator-roots", rootsPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	roots, err := rolecert.LoadRootsFile(rootsPath)
	if err != nil || len(roots) != 1 || !roots[0].Project || roots[0].Name != "project" {
		t.Fatalf("operator roots = %+v err=%v", roots, err)
	}
	nodePub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	cert := rolecert.Certificate{
		V:             rolecert.SchemaVersion,
		Role:          rolecert.RoleBoost,
		NodeKey:       rolecert.FormatNodeKey(nodePub),
		PrivacyClass:  rolecert.PrivacyOperatorReadable,
		Capabilities:  []string{"inference", "setup"},
		IssuedAt:      now.Add(-time.Hour),
		ExpiresAt:     now.Add(time.Hour),
		Serial:        "project-boost-1",
		RevocationRef: "https://example.invalid/revocations/project-1",
	}
	certPath := filepath.Join(dir, "role-cert.json")
	writeJSONTest(t, certPath, cert)
	certEnvPath := filepath.Join(dir, "signed", "role-cert.dsse.json")
	if err := run([]string{"role-cert", "-key", keyPath, "-in", certPath, "-out", certEnvPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var env provenance.Envelope
	readJSONTest(t, certEnvPath, &env)
	v, err := rolecert.VerifyCertificate(&env, roots, now)
	if err != nil || v.Certificate.Role != rolecert.RoleBoost || v.Root.Name != "project" {
		t.Fatalf("verify role cert = %+v err=%v", v, err)
	}
	var out bytes.Buffer
	if err := run([]string{"verify-role-cert", "-in", certEnvPath, "-roots", rootsPath}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-role-cert CLI: %v", err)
	}
	if !strings.Contains(out.String(), `"role": "boost"`) || !strings.Contains(out.String(), `"serial": "project-boost-1"`) || !strings.Contains(out.String(), cert.NodeKey) {
		t.Fatalf("verify-role-cert output = %s", out.String())
	}

	list := rolecert.RevocationList{
		V:         rolecert.SchemaVersion,
		IssuedAt:  now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
		Revoked:   []string{"project-boost-1"},
	}
	listPath := filepath.Join(dir, "revocation.json")
	writeJSONTest(t, listPath, list)
	revEnvPath := filepath.Join(dir, "signed", "revocation.dsse.json")
	if err := run([]string{"role-revoke", "-key", keyPath, "-in", listPath, "-out", revEnvPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var revEnv provenance.Envelope
	readJSONTest(t, revEnvPath, &revEnv)
	if _, err := rolecert.VerifyCertificateWithRevocations(&env, roots, []*provenance.Envelope{&revEnv}, now); !errors.Is(err, rolecert.ErrRevoked) {
		t.Fatalf("revoked cert error = %v", err)
	}
	if err := run([]string{"verify-role-cert", "-in", certEnvPath, "-roots", rootsPath, "-revocation", revEnvPath}, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, rolecert.ErrRevoked) {
		t.Fatalf("verify-role-cert revoked error = %v", err)
	}

	// Unknown fields are rejected by the strict CLI decoder.
	badPath := filepath.Join(dir, "bad-role-cert.json")
	writeJSONTest(t, badPath, map[string]any{
		"v": 0, "role": "boost", "node_key": cert.NodeKey, "privacy_class": "operator-readable",
		"issued_at": now, "expires_at": now.Add(time.Hour), "serial": "s", "revocation_ref": "r", "prompt": "x",
	})
	if err := run([]string{"role-cert", "-key", keyPath, "-in", badPath, "-out", filepath.Join(dir, "bad.json")}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("role-cert accepted unknown content field")
	}
}

func TestVerifyInclusionAndKeygenTransparencyRoots(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "log.key.json")
	rootsPath := filepath.Join(dir, "log-roots.json")
	if err := run([]string{"keygen", "-out", keyPath, "-transparency-roots", rootsPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	roots, err := transparency.LoadRootsFile(rootsPath)
	if err != nil || len(roots) != 1 || roots[0].LogID != "project-log" {
		t.Fatalf("log roots = %+v err=%v", roots, err)
	}
	keyRaw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := provenance.DecodeSigner(keyRaw)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	digest := "man:" + strings.Repeat("ab", 32)
	leaf, err := transparency.ManifestLeafHash(digest)
	if err != nil {
		t.Fatal(err)
	}
	otherLeaf := transparency.LeafHash([]byte("other"))
	rootHash := transparency.NodeHash(leaf, otherLeaf)
	root := roots[0]
	cp := transparency.Checkpoint{
		V: transparency.SchemaVersion, LogID: root.LogID, Origin: root.Origin,
		TreeSize: 2, RootHash: hex.EncodeToString(rootHash[:]),
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	cpEnv, err := transparency.SignCheckpoint(signer, &cp)
	if err != nil {
		t.Fatal(err)
	}
	proof := transparency.ManifestInclusionProof{
		Schema: transparency.SchemaVersion, LogID: root.LogID, Manifest: digest,
		LeafIndex: 0, TreeSize: 2,
		Hashes:     []string{hex.EncodeToString(otherLeaf[:])},
		Checkpoint: cpEnv,
	}
	proofPath := filepath.Join(dir, "proof.json")
	writeJSONTest(t, proofPath, proof)
	var out bytes.Buffer
	if err := run([]string{"verify-inclusion", "-proof", proofPath, "-log-roots", rootsPath, "-manifest", digest}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-inclusion CLI: %v", err)
	}
	if !strings.Contains(out.String(), `"ok": true`) || !strings.Contains(out.String(), digest) {
		t.Fatalf("verify-inclusion output = %s", out.String())
	}
	// Wrong expected manifest / unknown root / tampered proof fail closed.
	if err := run([]string{"verify-inclusion", "-proof", proofPath, "-log-roots", rootsPath, "-manifest", "man:" + strings.Repeat("cd", 32)}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("verify-inclusion accepted wrong expected manifest")
	}
	otherRoots := filepath.Join(dir, "other-roots.json")
	otherSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONTest(t, otherRoots, map[string]any{
		"schema": 0,
		"logs": []transparency.LogRoot{{
			Name: root.Name, LogID: root.LogID, Origin: root.Origin, Keys: otherSigner.Keys(),
		}},
	})
	if err := run([]string{"verify-inclusion", "-proof", proofPath, "-log-roots", otherRoots}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("verify-inclusion accepted untrusted log key")
	}
	raw, err := os.ReadFile(proofPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(raw), hex.EncodeToString(otherLeaf[:]), strings.Repeat("00", 32), 1)
	if err := os.WriteFile(proofPath, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify-inclusion", "-proof", proofPath, "-log-roots", rootsPath}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("verify-inclusion accepted tampered proof")
	}

	// Local log append/proof CLI produces a verifiable bundle.
	logDir := filepath.Join(dir, "log")
	var appendOut bytes.Buffer
	if err := run([]string{"log-append", "-dir", logDir, "-manifest", digest}, &appendOut, &bytes.Buffer{}); err != nil {
		t.Fatalf("log-append: %v", err)
	}
	if !strings.Contains(appendOut.String(), `"leaf_index": 0`) {
		t.Fatalf("log-append output = %s", appendOut.String())
	}
	logProofPath := filepath.Join(dir, "log-proof.json")
	if err := run([]string{"log-proof", "-dir", logDir, "-manifest", digest, "-key", keyPath, "-out", logProofPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("log-proof: %v", err)
	}
	if err := run([]string{"verify-inclusion", "-proof", logProofPath, "-log-roots", rootsPath, "-manifest", digest}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify log-proof CLI: %v", err)
	}
}

func TestVerifyIndexPolicyCLI(t *testing.T) {
	dir := t.TempDir()
	projectKey := filepath.Join(dir, "project.key.json")
	partnerKey := filepath.Join(dir, "partner.key.json")
	if err := run([]string{"keygen", "-out", projectKey}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"keygen", "-out", partnerKey}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	loadKeys := func(path string) provenance.SignerKeys {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := provenance.DecodeSigner(raw)
		if err != nil {
			t.Fatal(err)
		}
		return s.Keys()
	}
	policyPath := filepath.Join(dir, "index-policy.json")
	writeJSONTest(t, policyPath, map[string]any{
		"schema": 0,
		"indexes": []map[string]any{
			{"id": "project", "name": "Quiltmesh", "project": true, "trusted": true, "shared_enabled": true,
				"keys": []provenance.SignerKeys{loadKeys(projectKey)}},
			{"id": "partner", "name": "Partner Index", "trusted": true, "acknowledged": true,
				"keys": []provenance.SignerKeys{loadKeys(partnerKey)}},
		},
	})
	var out bytes.Buffer
	if err := run([]string{"verify-index-policy", "-in", policyPath, "-index", "partner"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-index-policy: %v", err)
	}
	if !strings.Contains(out.String(), `"warning": "Third-party index Partner Index — not reviewed by Quiltmesh"`) {
		t.Fatalf("policy output = %s", out.String())
	}
	if err := run([]string{"verify-index-policy", "-in", policyPath, "-index", "missing"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted unknown policy index")
	}
	// Unacknowledged third-party index rejected.
	badPolicy := filepath.Join(dir, "bad-policy.json")
	writeJSONTest(t, badPolicy, map[string]any{
		"schema": 0,
		"indexes": []map[string]any{
			{"id": "project", "name": "Quiltmesh", "project": true, "trusted": true,
				"keys": []provenance.SignerKeys{loadKeys(projectKey)}},
			{"id": "partner", "name": "Partner Index", "trusted": true,
				"keys": []provenance.SignerKeys{loadKeys(partnerKey)}},
		},
	})
	if err := run([]string{"verify-index-policy", "-in", badPolicy}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted unacknowledged third-party policy")
	}
}

func TestCatalogPublishCLI(t *testing.T) {
	dir := t.TempDir()
	runGen := func(args ...string) {
		t.Helper()
		if err := run(args, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatalf("run %v: %v", args, err)
		}
	}
	indexKey := filepath.Join(dir, "index.key.json")
	rootsPath := filepath.Join(dir, "trust-roots.json")
	runGen("keygen", "-out", indexKey, "-trust-root", rootsPath)
	tilerKey := filepath.Join(dir, "tiler.key.json")
	runGen("keygen", "-out", tilerKey)
	logKey := filepath.Join(dir, "log.key.json")
	logRootsPath := filepath.Join(dir, "log-roots.json")
	runGen("keygen", "-out", logKey, "-transparency-roots", logRootsPath)
	tilerRaw, err := os.ReadFile(tilerKey)
	if err != nil {
		t.Fatal(err)
	}
	tilerSigner, err := provenance.DecodeSigner(tilerRaw)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	m := entries[0].Manifest
	now := time.Now().UTC().Truncate(time.Second)
	staged := filepath.Join(dir, "staged")
	manifestRaw := filepath.Join(dir, "manifest.json")
	writeJSONTest(t, manifestRaw, m)
	runGen("manifest", "-key", tilerKey, "-in", manifestRaw, "-out", filepath.Join(staged, "manifests", "model.json"))
	listRaw := filepath.Join(dir, "tiler-list.json")
	writeJSONTest(t, listRaw, provenance.TilerList{
		Schema: 0, Tilers: []provenance.TrustedTiler{{Name: "tiler-one", Keys: tilerSigner.Keys()}},
		Expires: now.Add(24 * time.Hour),
	})
	runGen("tiler-list", "-key", indexKey, "-in", listRaw, "-out", filepath.Join(staged, "tiler-list.json"))
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(dir, "log")
	runGen("log-append", "-dir", logDir, "-manifest", digest, "-at", now.Format(time.RFC3339))
	runGen("log-proof", "-dir", logDir, "-manifest", digest, "-key", logKey,
		"-out", filepath.Join(staged, "manifests", "model.json.proof.json"))
	dest := filepath.Join(dir, "published")
	var out bytes.Buffer
	if err := run([]string{"catalog-publish", "-src", staged, "-dest", dest,
		"-trust-roots", rootsPath, "-log-roots", logRootsPath, "-at", now.Add(time.Minute).Format(time.RFC3339)}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("catalog-publish: %v", err)
	}
	if !strings.Contains(out.String(), `"entries": 1`) {
		t.Fatalf("catalog-publish output = %s", out.String())
	}
	indexRoots, err := catalog.LoadTrustRoots(rootsPath)
	if err != nil {
		t.Fatal(err)
	}
	logRoots, err := transparency.LoadRootsFile(logRootsPath)
	if err != nil {
		t.Fatal(err)
	}
	if entries, _, _, err := catalog.LoadSignedDirWithProofs(dest, indexRoots, logRoots, now.Add(time.Minute)); err != nil || len(entries) != 1 {
		t.Fatalf("published catalogue verify = %d err=%v", len(entries), err)
	}
	// Missing proof fails without replacing existing dest.
	if err := os.Remove(filepath.Join(staged, "manifests", "model.json.proof.json")); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"catalog-publish", "-src", staged, "-dest", dest,
		"-trust-roots", rootsPath, "-log-roots", logRootsPath, "-at", now.Add(time.Minute).Format(time.RFC3339)}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("catalog-publish accepted missing proof")
	}
	if entries, _, _, err := catalog.LoadSignedDirWithProofs(dest, indexRoots, logRoots, now.Add(time.Minute)); err != nil || len(entries) != 1 {
		t.Fatalf("existing dest damaged after failed publish: %d err=%v", len(entries), err)
	}
}

func TestReleaseAndDenylistCLI(t *testing.T) {
	dir := t.TempDir()
	var keyPaths []string
	var keys []provenance.SignerKeys
	for i := 0; i < 3; i++ {
		path := filepath.Join(dir, "update-key-"+string(rune('a'+i))+".json")
		if err := run([]string{"keygen", "-out", path}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := provenance.DecodeSigner(raw)
		if err != nil {
			t.Fatal(err)
		}
		keyPaths = append(keyPaths, path)
		keys = append(keys, s.Keys())
	}
	rootsPath := filepath.Join(dir, "update-roots.json")
	writeJSONTest(t, rootsPath, map[string]any{"schema": 0, "update_keys": keys})
	now := time.Now().UTC().Truncate(time.Second)
	rel := update.Release{
		V: update.SchemaVersion, Sequence: 7, Version: "0.3.0", Channel: "stable",
		CreatedAt: now.Add(-time.Minute),
		Artifacts: []update.Artifact{{
			Target: "Quiltmesh-0.3.0.bin", Size: 1024,
			SHA256: strings.Repeat("ab", 32), URLs: []string{"https://downloads.example/releases/0.3.0.bin"},
		}},
		SBOMHash: "sha256:" + strings.Repeat("cd", 32),
	}
	relPath := filepath.Join(dir, "release.json")
	writeJSONTest(t, relPath, rel)
	envPath := filepath.Join(dir, "release.dsse.json")
	if err := run([]string{"release", "-key", keyPaths[0], "-key", keyPaths[1], "-in", relPath, "-out", envPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"verify-update", "-in", envPath, "-keys", rootsPath, "-at", now.Format(time.RFC3339)}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-update CLI: %v", err)
	}
	if !strings.Contains(out.String(), `"sequence": 7`) || !strings.Contains(out.String(), `"signed_by_count": 2`) {
		t.Fatalf("verify-update output = %s", out.String())
	}
	// update-roots/observe/status/install lifecycle.
	updateRootsPath := filepath.Join(dir, "generated-update-roots.json")
	if err := run([]string{"update-roots", "-key", keyPaths[0], "-key", keyPaths[1], "-key", keyPaths[2], "-out", updateRootsPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("update-roots: %v", err)
	}
	if keys, err := update.LoadKeysFile(updateRootsPath); err != nil || len(keys) != 3 {
		t.Fatalf("generated update roots = %v err=%v", keys, err)
	}
	statePath := filepath.Join(dir, "update-state.json")
	out.Reset()
	if err := run([]string{"update-observe", "-state", statePath, "-keys", rootsPath, "-in", envPath}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("update-observe: %v", err)
	}
	if !strings.Contains(out.String(), `"state": "pending"`) {
		t.Fatalf("update-observe output = %s", out.String())
	}
	if err := run([]string{"update-install", "-state", statePath, "-keys", rootsPath, "-in", envPath}, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, update.ErrDelayNotElapsed) {
		t.Fatalf("update-install before delay = %v", err)
	}
	out.Reset()
	if err := run([]string{"update-status", "-state", statePath, "-keys", rootsPath}, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), `"pending_sequence": 7`) {
		t.Fatalf("update-status = %s err=%v", out.String(), err)
	}
	// Emergency release signed by all three keys skips the delay.
	rel.Emergency = true
	rel.Sequence = 8
	writeJSONTest(t, relPath, rel)
	emEnvPath := filepath.Join(dir, "emergency.dsse.json")
	if err := run([]string{"release", "-key", keyPaths[0], "-key", keyPaths[1], "-key", keyPaths[2], "-in", relPath, "-out", emEnvPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"update-observe", "-state", statePath, "-keys", rootsPath, "-in", emEnvPath}, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), `"state": "eligible"`) {
		t.Fatalf("emergency observe = %s err=%v", out.String(), err)
	}
	out.Reset()
	if err := run([]string{"update-install", "-state", statePath, "-keys", rootsPath, "-in", emEnvPath}, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), `"state": "installed"`) {
		t.Fatalf("emergency install = %s err=%v", out.String(), err)
	}
	// Emergency release signed by only two keys fails verification.
	rel.Sequence = 9
	writeJSONTest(t, relPath, rel)
	if err := run([]string{"release", "-key", keyPaths[0], "-key", keyPaths[1], "-in", relPath, "-out", envPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify-update", "-in", envPath, "-keys", rootsPath, "-at", now.Format(time.RFC3339)}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("verify-update accepted emergency release with two keys")
	}

	// Denylist signing/verification CLI.
	keyRaw, err := os.ReadFile(keyPaths[0])
	if err != nil {
		t.Fatal(err)
	}
	signer, err := provenance.DecodeSigner(keyRaw)
	if err != nil {
		t.Fatal(err)
	}
	auditorID := identity.NodeID(signer.Ed25519.Public().(ed25519.PublicKey))
	recPath := filepath.Join(dir, "deny.json")
	writeJSONTest(t, recPath, map[string]any{
		"v": 0, "donor": auditorID, "lease": "lease-0123456789", "reason": "canary_disclosure",
		"evidence_hash": "sha256:" + strings.Repeat("ef", 32), "time_ms": now.UnixMilli(),
	})
	signedPath := filepath.Join(dir, "deny.cbor")
	if err := run([]string{"denylist", "-key", keyPaths[0], "-in", recPath, "-out", signedPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"verify-denylist", "-in", signedPath, "-auditor", auditorID}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-denylist CLI: %v", err)
	}
	if !strings.Contains(out.String(), `"lease": "lease-0123456789"`) || !strings.Contains(out.String(), `"reason": "canary_disclosure"`) {
		t.Fatalf("verify-denylist output = %s", out.String())
	}
	otherPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify-denylist", "-in", signedPath, "-auditor", identity.NodeID(otherPub)}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("verify-denylist accepted untrusted auditor")
	}
	// Deterministic publication bundle build/verify CLI.
	recPath2 := filepath.Join(dir, "deny2.json")
	writeJSONTest(t, recPath2, map[string]any{
		"v": 0, "donor": auditorID, "lease": "lease-9876543210", "reason": "garbage_output",
		"evidence_hash": "sha256:" + strings.Repeat("ab", 32), "time_ms": now.UnixMilli(),
	})
	signedPath2 := filepath.Join(dir, "deny2.cbor")
	if err := run([]string{"denylist", "-key", keyPaths[0], "-in", recPath2, "-out", signedPath2}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(dir, "deny-bundle.cbor")
	if err := run([]string{"denylist-bundle", "-in", signedPath, "-in", signedPath2, "-auditor", auditorID, "-out", bundlePath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("denylist-bundle CLI: %v", err)
	}
	out.Reset()
	if err := run([]string{"verify-denylist-bundle", "-in", bundlePath, "-auditor", auditorID}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-denylist-bundle CLI: %v", err)
	}
	if !strings.Contains(out.String(), `"count": 2`) || !strings.Contains(out.String(), "lease-0123456789") ||
		!strings.Contains(out.String(), "lease-9876543210") {
		t.Fatalf("verify-denylist-bundle output = %s", out.String())
	}
	if err := run([]string{"verify-denylist-bundle", "-in", bundlePath, "-auditor", identity.NodeID(otherPub)}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("verify-denylist-bundle accepted untrusted auditor")
	}
	tamperedBundle, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	tamperedBundle[len(tamperedBundle)-1] ^= 0xff
	tamperedPath := filepath.Join(dir, "deny-bundle-bad.cbor")
	if err := os.WriteFile(tamperedPath, tamperedBundle, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify-denylist-bundle", "-in", tamperedPath, "-auditor", auditorID}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("verify-denylist-bundle accepted tampered bundle")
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

func TestVerifyRelayConfigCLI(t *testing.T) {
	dir := t.TempDir()
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	rootsPath := filepath.Join(dir, "operator-roots.json")
	writeJSONTest(t, rootsPath, map[string]any{
		"schema": rolecert.SchemaVersion,
		"operator_roots": []map[string]any{
			{"name": "project", "project": true, "keys": rootSigner.Keys()},
		},
	})
	now := time.Now().UTC().Truncate(time.Second)
	cert := func(serial string) *provenance.Envelope {
		pub, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		c := rolecert.Certificate{
			V: rolecert.SchemaVersion, Role: rolecert.RoleRelay,
			NodeKey: rolecert.FormatNodeKey(pub), PrivacyClass: rolecert.PrivacyRelayOnly,
			Capabilities: []string{"setup", "inference"}, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
			Serial: serial, RevocationRef: "https://example.invalid/revocations/" + serial,
		}
		env, err := rolecert.SignCertificate(rootSigner, &c)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	cfg := relayconfig.Config{Schema: relayconfig.SchemaVersion, Relays: []relayconfig.RelayEntry{
		{ID: "relay-a", Name: "Relay A", Operator: "op-alpha", URL: "https://relay-a.example:443",
			RoleCert: cert("relay-a-1"), RetentionDays: 7, PrivacyNoteURL: "https://relay-a.example/privacy", Contact: "ops@relay-a.example"},
		{ID: "relay-b", Name: "Relay B", Operator: "op-beta", URL: "wss://relay-b.example/relay",
			RoleCert: cert("relay-b-1"), RetentionDays: 3, PrivacyNoteURL: "https://relay-b.example/privacy", Contact: "ops@relay-b.example"},
	}}
	cfgPath := filepath.Join(dir, "relay-config.json")
	writeJSONTest(t, cfgPath, cfg)
	var out bytes.Buffer
	at := now.Add(time.Minute).Format(time.RFC3339)
	if err := run([]string{"verify-relay-config", "-config", cfgPath, "-roots", rootsPath, "-at", at,
		"-compute-operator", "compute-gamma"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-relay-config: %v", err)
	}
	for _, want := range []string{`"relay_count": 2`, `"split_trust": true`, `"node_key":`, `"role": "relay"`, `"privacy_class": "relay-only"`} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("verify-relay-config output missing %q: %s", want, out.String())
		}
	}
	if err := run([]string{"verify-relay-config", "-config", cfgPath, "-roots", rootsPath, "-at", at,
		"-compute-operator", "op-alpha"}, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, relayconfig.ErrSplitTrust) {
		t.Fatalf("colluding compute operator error = %v", err)
	}
	if err := run([]string{"verify-relay-config", "-config", cfgPath, "-roots", rootsPath, "-at", at,
		"-split-trust=false", "-compute-operator", "op-alpha"}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("split-trust=false failed: %v", err)
	}
	if err := run([]string{"verify-relay-config", "-config", cfgPath, "-roots", rootsPath,
		"-at", now.Add(2 * time.Hour).Format(time.RFC3339)}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted expired relay certificates")
	}
	badPath := filepath.Join(dir, "bad-relay-config.json")
	writeJSONTest(t, badPath, map[string]any{"schema": 0, "relays": []any{}, "prompt": "QM-RELAY-CFG-CANARY"})
	if err := run([]string{"verify-relay-config", "-config", badPath, "-roots", rootsPath}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted unknown relay config field")
	}
	for _, args := range [][]string{{}, {"verify-relay-config", "-config", cfgPath}} {
		if err := run(args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted invalid args %v", args)
		}
	}
}

func TestImageRecordAndPolicyCLI(t *testing.T) {
	dir := t.TempDir()
	var signers []*provenance.Signer
	var keyPaths []string
	var pinned []provenance.SignerKeys
	for i := 0; i < 3; i++ {
		s, err := provenance.GenerateSigner(nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := provenance.EncodeSigner(s)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "update-"+string(rune('a'+i))+".key.json")
		if err := writeNew(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		signers = append(signers, s)
		keyPaths = append(keyPaths, path)
		pinned = append(pinned, s.Keys())
	}
	logSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	logRoots := []transparency.LogRoot{{
		Name: "project-log", LogID: "project-log", Origin: "project/quiltmesh/transparency/v0", Keys: logSigner.Keys(),
	}}
	now := time.Now().UTC().Truncate(time.Second)
	digest := "sha256:" + strings.Repeat("ab", 32)
	rec := attest.ImageRecord{
		V: attest.SchemaVersion, ImageDigest: digest, Platform: "sev-snp", RollbackEpoch: 3,
		PublishedAt: now.Add(-time.Hour), ExpiresAt: now.Add(24 * time.Hour),
		BuildEvidenceURL: "https://builds.example/quiltmesh-private/2026-12-19",
	}
	recPath := filepath.Join(dir, "image-record.json")
	writeJSONTest(t, recPath, rec)
	envPath := filepath.Join(dir, "image-record.dsse.json")
	if err := run([]string{"image-record", "-key", keyPaths[0], "-key", keyPaths[1], "-in", recPath, "-out", envPath},
		&bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("image-record: %v", err)
	}
	var env provenance.Envelope
	readJSONTest(t, envPath, &env)
	if _, err := attest.VerifyImageRecord(&env, pinned, now); err != nil {
		t.Fatalf("verify signed image record: %v", err)
	}
	leaf := transparency.LeafHash([]byte(digest))
	cp := transparency.Checkpoint{
		V: transparency.SchemaVersion, LogID: "project-log", Origin: "project/quiltmesh/transparency/v0",
		TreeSize: 1, RootHash: hex.EncodeToString(leaf[:]),
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	cpEnv, err := transparency.SignCheckpoint(logSigner, &cp)
	if err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(dir, "image-policy.json")
	writeJSONTest(t, policyPath, map[string]any{
		"schema": attest.SchemaVersion, "update_keys": pinned, "log_roots": logRoots,
		"bundles": []attest.ImageBundle{{
			Record: &env,
			Proof: &attest.ImageProof{
				Schema: attest.SchemaVersion, LogID: "project-log", ImageDigest: digest,
				LeafIndex: 0, TreeSize: 1, Checkpoint: cpEnv,
			},
		}},
	})
	at := now.Add(time.Minute).Format(time.RFC3339)
	var out bytes.Buffer
	if err := run([]string{"verify-image-policy", "-in", policyPath, "-image", digest, "-platform", "sev-snp", "-at", at},
		&out, &bytes.Buffer{}); err != nil {
		t.Fatalf("verify-image-policy: %v", err)
	}
	for _, want := range []string{`"ok": true`, `"rollback_epoch": 3`, `"signed_by_count": 2`} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("verify-image-policy output missing %q: %s", want, out.String())
		}
	}
	if err := run([]string{"verify-image-policy", "-in", policyPath, "-image", "sha256:" + strings.Repeat("cd", 32),
		"-platform", "sev-snp", "-at", at}, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, attest.ErrImageNotTrusted) {
		t.Fatalf("unknown image error = %v", err)
	}
	if err := run([]string{"verify-image-policy", "-in", policyPath, "-image", digest, "-platform", "sev-snp",
		"-at", now.Add(48 * time.Hour).Format(time.RFC3339)}, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, attest.ErrImageExpired) {
		t.Fatalf("expired image error = %v", err)
	}
	if err := run([]string{"image-record", "-key", keyPaths[0], "-in", recPath, "-out", filepath.Join(dir, "bad.json")},
		&bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("image-record accepted a single signature")
	}
}
