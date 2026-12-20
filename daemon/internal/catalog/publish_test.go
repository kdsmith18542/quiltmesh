package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
)

func TestPublishSignedDirVerifiesAndAtomicallyReplaces(t *testing.T) {
	src, index, _, m, now := signedFixture(t)
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	logSigner := genSigner(t)
	root := writeManifestProof(t, src, "model.json", digest, logSigner, now)
	roots := []provenance.SignerKeys{index.Keys()}
	logRoots := []transparency.LogRoot{root}
	dest := filepath.Join(t.TempDir(), "published")
	res, err := PublishSignedDir(dest, src, roots, logRoots, now)
	if err != nil || res.Entries != 1 || res.Tombstones != 0 || len(res.Hosts) != 2 {
		t.Fatalf("publish = %+v err=%v", res, err)
	}
	// Published tree verifies with the same strict proof-required loader.
	entries, _, _, err := LoadSignedDirWithProofs(dest, roots, logRoots, now)
	if err != nil || len(entries) != 1 || entries[0].ID == "" {
		t.Fatalf("published tree load = %+v err=%v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "manifests", "model.json.proof.json")); err != nil {
		t.Fatalf("proof not copied: %v", err)
	}
	// Missing proof / missing roots fail before replacing the existing dest.
	badSrc, index2, _, m2, now2 := signedFixture(t)
	digest2, _ := manifest.Digest(&m2)
	_ = digest2
	badRoots := []provenance.SignerKeys{index2.Keys()}
	if _, err := PublishSignedDir(dest, badSrc, badRoots, logRoots, now2); err == nil {
		t.Fatal("published catalogue without proof bundle")
	}
	if _, err := PublishSignedDir(dest, src, roots, nil, now); !errors.Is(err, ErrPublishInvalid) {
		t.Fatalf("publish without log roots error = %v", err)
	}
	if _, err := PublishSignedDir(src, src, roots, logRoots, now); !errors.Is(err, ErrPublishInvalid) {
		t.Fatalf("publish src==dest error = %v", err)
	}
	// Existing dest still intact after failed publication.
	if entries, _, _, err := LoadSignedDirWithProofs(dest, roots, logRoots, now); err != nil || len(entries) != 1 {
		t.Fatalf("existing published tree damaged: %+v err=%v", entries, err)
	}
	// Replacing with an already-published valid catalogue works atomically.
	writeManifestProof(t, src, "model.json", digest, logSigner, now)
	res2, err := PublishSignedDir(dest, src, roots, logRoots, now)
	if err != nil || res2.Entries != 1 {
		t.Fatalf("replace publish = %+v err=%v", res2, err)
	}
	// Symlinked manifest entry is rejected.
	linkSrc, index3, _, m3, now3 := signedFixture(t)
	digest3, _ := manifest.Digest(&m3)
	root3 := writeManifestProof(t, linkSrc, "model.json", digest3, logSigner, now3)
	if err := os.Symlink(filepath.Join(linkSrc, "manifests", "model.json"), filepath.Join(linkSrc, "manifests", "link.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := PublishSignedDir(filepath.Join(t.TempDir(), "dest3"), linkSrc, []provenance.SignerKeys{index3.Keys()}, []transparency.LogRoot{root3}, now3); err == nil {
		t.Fatal("published symlinked manifest")
	}
}
