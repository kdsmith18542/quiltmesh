package catalog

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
)

func writeManifestProof(t *testing.T, dir, manifestFile string, digest string, logSigner *provenance.Signer, now time.Time) transparency.LogRoot {
	t.Helper()
	root := transparency.LogRoot{
		Name: "project-log", LogID: "project-log",
		Origin: "project/quiltmesh/transparency/v0", Keys: logSigner.Keys(),
	}
	leaf, err := transparency.ManifestLeafHash(digest)
	if err != nil {
		t.Fatal(err)
	}
	otherLeaf := transparency.LeafHash([]byte("other-entry"))
	rootHash := transparency.NodeHash(leaf, otherLeaf)
	cp := transparency.Checkpoint{
		V: transparency.SchemaVersion, LogID: root.LogID, Origin: root.Origin,
		TreeSize: 2, RootHash: hex.EncodeToString(rootHash[:]),
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	cpEnv, err := transparency.SignCheckpoint(logSigner, &cp)
	if err != nil {
		t.Fatal(err)
	}
	bundle := transparency.ManifestInclusionProof{
		Schema: transparency.SchemaVersion, LogID: root.LogID, Manifest: digest,
		LeafIndex: 0, TreeSize: 2, Hashes: []string{hex.EncodeToString(otherLeaf[:])}, Checkpoint: cpEnv,
	}
	raw, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	proofPath := filepath.Join(dir, "manifests", manifestFile+".proof.json")
	if err := os.WriteFile(proofPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestLoadSignedDirWithProofsVerifiesRequiredInclusion(t *testing.T) {
	dir, index, _, m, now := signedFixture(t)
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	logSigner := genSigner(t)
	root := writeManifestProof(t, dir, "model.json", digest, logSigner, now)
	roots := []provenance.SignerKeys{index.Keys()}
	entries, hosts, tombstoned, err := LoadSignedDirWithProofs(dir, roots, []transparency.LogRoot{root}, now)
	if err != nil || len(entries) != 1 || len(hosts) != 2 || len(tombstoned) != 0 {
		t.Fatalf("load with proofs = entries=%v hosts=%v tombstoned=%v err=%v", entries, hosts, tombstoned, err)
	}
	// Fail closed: no pinned roots, untrusted log signer, missing proof, wrong
	// manifest digest, and tampered proof all reject the whole catalog.
	if _, _, _, err := LoadSignedDirWithProofs(dir, roots, nil, now); err == nil {
		t.Fatal("loaded signed catalog proofs with no pinned log roots")
	}
	otherRoot := root
	otherRoot.Keys = genSigner(t).Keys()
	if _, _, _, err := LoadSignedDirWithProofs(dir, roots, []transparency.LogRoot{otherRoot}, now); err == nil {
		t.Fatal("loaded signed catalog with untrusted log root")
	}
	proofPath := filepath.Join(dir, "manifests", "model.json.proof.json")
	raw, err := os.ReadFile(proofPath)
	if err != nil {
		t.Fatal(err)
	}
	otherHash := transparency.LeafHash([]byte("other-entry"))
	if err := os.WriteFile(proofPath, []byte(strings.Replace(string(raw), hex.EncodeToString(otherHash[:]), strings.Repeat("00", 32), 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := LoadSignedDirWithProofs(dir, roots, []transparency.LogRoot{root}, now); err == nil {
		t.Fatal("loaded signed catalog with tampered inclusion proof")
	}
	if err := os.Remove(proofPath); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := LoadSignedDirWithProofs(dir, roots, []transparency.LogRoot{root}, now); err == nil {
		t.Fatal("loaded signed catalog with missing proof")
	}
	// Expired checkpoint also fails closed.
	writeManifestProof(t, dir, "model.json", digest, logSigner, now.Add(-48*time.Hour))
	expiredRoot := transparency.LogRoot{
		Name: "project-log", LogID: "project-log",
		Origin: "project/quiltmesh/transparency/v0", Keys: logSigner.Keys(),
	}
	if _, _, _, err := LoadSignedDirWithProofs(dir, roots, []transparency.LogRoot{expiredRoot}, now); err == nil {
		t.Fatal("loaded signed catalog with expired proof checkpoint")
	}
}
