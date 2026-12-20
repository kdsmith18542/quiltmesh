package transparency

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

func testSigner(t *testing.T) *provenance.Signer {
	t.Helper()
	s, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func testRoot(signer *provenance.Signer) LogRoot {
	return LogRoot{
		Name: "project-log", LogID: "project-log",
		Origin: "project/quiltmesh/transparency/v0",
		Keys:   signer.Keys(),
	}
}

func treeRoot(leaves [][32]byte) [32]byte {
	if len(leaves) == 1 {
		return leaves[0]
	}
	k := 1
	for k*2 < len(leaves) {
		k *= 2
	}
	return NodeHash(treeRoot(leaves[:k]), treeRoot(leaves[k:]))
}

func treeProof(leaves [][32]byte, index int) [][32]byte {
	if len(leaves) == 1 {
		return nil
	}
	k := 1
	for k*2 < len(leaves) {
		k *= 2
	}
	if index < k {
		proof := treeProof(leaves[:k], index)
		return append(proof, treeRoot(leaves[k:]))
	}
	proof := treeProof(leaves[k:], index-k)
	return append(proof, treeRoot(leaves[:k]))
}

func TestInclusionProofsForTreeSizes(t *testing.T) {
	for n := 1; n <= 17; n++ {
		leaves := make([][32]byte, n)
		for i := range leaves {
			leaves[i] = LeafHash([]byte{byte(i), byte(n)})
		}
		root := treeRoot(leaves)
		for i := 0; i < n; i++ {
			proof := treeProof(leaves, i)
			if err := VerifyInclusion(leaves[i], root, uint64(i), uint64(n), proof); err != nil {
				t.Fatalf("size=%d index=%d proof rejected: %v", n, i, err)
			}
			// Truncated / extended / tampered proofs fail closed.
			if len(proof) > 0 {
				if err := VerifyInclusion(leaves[i], root, uint64(i), uint64(n), proof[:len(proof)-1]); err == nil {
					t.Fatalf("size=%d index=%d accepted short proof", n, i)
				}
			}
			if len(proof) < maxProofHashes {
				extra := append(append([][32]byte(nil), proof...), [32]byte{1})
				if err := VerifyInclusion(leaves[i], root, uint64(i), uint64(n), extra); err == nil {
					t.Fatalf("size=%d index=%d accepted extra proof hash", n, i)
				}
			}
			bad := proof
			if n > 1 {
				bad = append([][32]byte(nil), proof...)
				bad[0][0] ^= 0xff
				if err := VerifyInclusion(leaves[i], root, uint64(i), uint64(n), bad); err == nil {
					t.Fatalf("size=%d index=%d accepted tampered proof", n, i)
				}
			}
			wrongLeaf := leaves[i]
			wrongLeaf[0] ^= 0xff
			if err := VerifyInclusion(wrongLeaf, root, uint64(i), uint64(n), proof); err == nil {
				t.Fatalf("size=%d index=%d accepted wrong leaf", n, i)
			}
		}
	}
	if err := VerifyInclusion(LeafHash([]byte("x")), [32]byte{}, 1, 1, nil); err == nil {
		t.Fatal("accepted out-of-range leaf index")
	}
	if err := VerifyInclusion(LeafHash([]byte("x")), [32]byte{}, 0, 0, nil); err == nil {
		t.Fatal("accepted empty tree")
	}
	// Leaf/node domain separation: leaf hash must not equal raw sha256.
	data := []byte("domain")
	raw := sha256.Sum256(data)
	if LeafHash(data) == raw {
		t.Fatal("leaf hash matches raw SHA-256 (missing 0x00 domain prefix)")
	}
	if _, err := ManifestLeafHash("tile:abc"); err == nil {
		t.Fatal("accepted non-manifest digest")
	}
}

func TestRootsParsingAndCheckpointVerification(t *testing.T) {
	signer := testSigner(t)
	root := testRoot(signer)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	rootsRaw, err := json.Marshal(map[string]any{"schema": 0, "logs": []LogRoot{root}})
	if err != nil {
		t.Fatal(err)
	}
	roots, err := ParseRoots(rootsRaw)
	if err != nil || len(roots) != 1 || roots[0] != root {
		t.Fatalf("parse roots = %+v err=%v", roots, err)
	}
	path := filepath.Join(t.TempDir(), "logs.json")
	if err := os.WriteFile(path, rootsRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	if loaded, err := LoadRootsFile(path); err != nil || len(loaded) != 1 {
		t.Fatalf("load roots = %+v err=%v", loaded, err)
	}
	for name, bad := range map[string]string{
		"unknown field": `{"schema":0,"logs":[],"extra":1}`,
		"trailing":      `{"schema":0,"logs":[]} {}`,
		"empty":         `{"schema":0,"logs":[]}`,
		"bad schema":    `{"schema":1,"logs":[]}`,
	} {
		if _, err := ParseRoots([]byte(bad)); err == nil {
			t.Fatalf("parse roots accepted %s", name)
		}
	}
	if _, err := ParseRoots([]byte(`{"schema":0,"logs":[{"name":"a","log_id":"a","origin":"a","keys":{"ed25519":"ed25519:AAAA","mldsa65":"mldsa65:AAAA"}}]}`)); err == nil {
		t.Fatal("accepted malformed log keys")
	}

	leaf := LeafHash([]byte("first"))
	rootHash := treeRoot([][32]byte{leaf})
	cp := Checkpoint{
		V: SchemaVersion, LogID: root.LogID, Origin: root.Origin, TreeSize: 1,
		RootHash: hex.EncodeToString(rootHash[:]), IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(24 * time.Hour),
	}
	env, err := SignCheckpoint(signer, &cp)
	if err != nil {
		t.Fatal(err)
	}
	v, err := VerifyCheckpoint(env, []LogRoot{root}, now)
	if err != nil || v.Root.Name != root.Name || v.RootHash != rootHash || v.Checkpoint.TreeSize != 1 {
		t.Fatalf("verify checkpoint = %+v err=%v", v, err)
	}
	if _, err := VerifyCheckpoint(env, nil, now); !errors.Is(err, ErrUntrustedLog) {
		t.Fatalf("no roots error = %v", err)
	}
	other := testSigner(t)
	if _, err := VerifyCheckpoint(env, []LogRoot{testRoot(other)}, now); !errors.Is(err, ErrUntrustedLog) {
		t.Fatalf("wrong root error = %v", err)
	}
	badOriginRoot := root
	badOriginRoot.Origin = "other/origin"
	if _, err := VerifyCheckpoint(env, []LogRoot{badOriginRoot}, now); !errors.Is(err, ErrUntrustedLog) {
		t.Fatalf("wrong origin error = %v", err)
	}
	if _, err := VerifyCheckpoint(env, []LogRoot{root}, cp.ExpiresAt); !errors.Is(err, ErrCheckpointExpired) {
		t.Fatalf("expired checkpoint error = %v", err)
	}
	if _, err := VerifyCheckpoint(env, []LogRoot{root}, cp.IssuedAt.Add(-MaxClockSkew-time.Second)); !errors.Is(err, ErrCheckpointNotYetValid) {
		t.Fatalf("future checkpoint error = %v", err)
	}
	// Tampered payload/signature fail closed.
	bad := *env
	bad.Payload = "AAAA"
	if _, err := VerifyCheckpoint(&bad, []LogRoot{root}, now); err == nil {
		t.Fatal("accepted tampered checkpoint payload")
	}
	if _, err := SignCheckpoint(signer, &Checkpoint{V: SchemaVersion, LogID: "l", Origin: "o", TreeSize: 1, RootHash: strings.Repeat("A", 64), IssuedAt: now, ExpiresAt: now.Add(time.Hour)}); err == nil {
		t.Fatal("signed checkpoint with uppercase/invalid hash")
	}
	if _, err := SignCheckpoint(signer, &Checkpoint{V: SchemaVersion, LogID: "l", Origin: "o", TreeSize: 1, RootHash: cp.RootHash, IssuedAt: now, ExpiresAt: now.Add(MaxCheckpointTTL + time.Second)}); err == nil {
		t.Fatal("signed checkpoint exceeding max TTL")
	}
}

func TestManifestInclusionProofBundleAndFile(t *testing.T) {
	signer := testSigner(t)
	root := testRoot(signer)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	digest := "man:" + strings.Repeat("ab", 32)
	other1 := "man:" + strings.Repeat("cd", 32)
	other2 := "man:" + strings.Repeat("ef", 32)
	leafA, _ := ManifestLeafHash(other1)
	leafB, _ := ManifestLeafHash(other2)
	leafM, _ := ManifestLeafHash(digest)
	leaves := [][32]byte{leafA, leafM, leafB}
	rootHash := treeRoot(leaves)
	proof := treeProof(leaves, 1)
	cp := Checkpoint{
		V: SchemaVersion, LogID: root.LogID, Origin: root.Origin, TreeSize: 3,
		RootHash: hex.EncodeToString(rootHash[:]), IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	cpEnv, err := SignCheckpoint(signer, &cp)
	if err != nil {
		t.Fatal(err)
	}
	hashes := make([]string, len(proof))
	for i, h := range proof {
		hashes[i] = hex.EncodeToString(h[:])
	}
	bundle := &ManifestInclusionProof{
		Schema: SchemaVersion, LogID: root.LogID, Manifest: digest,
		LeafIndex: 1, TreeSize: 3, Hashes: hashes, Checkpoint: cpEnv,
	}
	if err := VerifyManifestProof(bundle, digest, []LogRoot{root}, now); err != nil {
		t.Fatalf("valid proof bundle rejected: %v", err)
	}
	if err := VerifyManifestProof(bundle, "man:"+strings.Repeat("99", 32), []LogRoot{root}, now); !errors.Is(err, ErrInclusionProof) {
		t.Fatalf("wrong expected manifest error = %v", err)
	}
	if err := VerifyManifestProof(bundle, digest, []LogRoot{root}, cp.ExpiresAt); !errors.Is(err, ErrCheckpointExpired) {
		t.Fatalf("expired proof checkpoint error = %v", err)
	}
	// Tampered sibling hash fails inclusion verification.
	tamperedHash := *bundle
	tamperedHash.Hashes = append([]string(nil), hashes...)
	if len(tamperedHash.Hashes) > 0 {
		tamperedHash.Hashes[0] = strings.Repeat("00", 32)
		if err := VerifyManifestProof(&tamperedHash, digest, []LogRoot{root}, now); !errors.Is(err, ErrInclusionProof) {
			t.Fatalf("tampered hash error = %v", err)
		}
	}
	// Bundle/checkpoint consistency checks.
	mismatch := *bundle
	mismatch.TreeSize = 2
	if err := VerifyManifestProof(&mismatch, digest, []LogRoot{root}, now); err == nil {
		t.Fatal("accepted proof tree_size mismatch with checkpoint")
	}
	mismatch = *bundle
	mismatch.LogID = "other-log"
	if err := VerifyManifestProof(&mismatch, digest, []LogRoot{root}, now); err == nil {
		t.Fatal("accepted proof log_id mismatch with checkpoint")
	}
	wrongLeafIndex := *bundle
	wrongLeafIndex.LeafIndex = 0
	if err := VerifyManifestProof(&wrongLeafIndex, digest, []LogRoot{root}, now); !errors.Is(err, ErrInclusionProof) {
		t.Fatalf("wrong leaf index error = %v", err)
	}

	raw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeProof(raw)
	if err != nil || decoded.Manifest != digest {
		t.Fatalf("decode proof = %+v err=%v", decoded, err)
	}
	for name, bad := range map[string]string{
		"unknown field": `{"schema":0,"log_id":"l","manifest":"` + digest + `","leaf_index":0,"tree_size":1,"checkpoint":{},"extra":1}`,
		"trailing":      `{"schema":0,"log_id":"l","manifest":"` + digest + `","leaf_index":0,"tree_size":1,"checkpoint":{}} {}`,
		"bad manifest":  `{"schema":0,"log_id":"l","manifest":"bad","leaf_index":0,"tree_size":1,"checkpoint":{}}`,
		"bad index":     `{"schema":0,"log_id":"l","manifest":"` + digest + `","leaf_index":1,"tree_size":1,"checkpoint":{}}`,
		"missing cp":    `{"schema":0,"log_id":"l","manifest":"` + digest + `","leaf_index":0,"tree_size":1}`,
	} {
		if _, err := DecodeProof([]byte(bad)); err == nil {
			t.Fatalf("decode proof accepted %s", name)
		}
	}
	proofPath := filepath.Join(t.TempDir(), "model.proof.json")
	if err := os.WriteFile(proofPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyManifestProofFile(proofPath, digest, []LogRoot{root}, now); err != nil {
		t.Fatalf("verify proof file: %v", err)
	}
	if err := VerifyManifestProofFile(proofPath, digest, []LogRoot{root}, cp.ExpiresAt); !errors.Is(err, ErrCheckpointExpired) {
		t.Fatalf("expired proof file error = %v", err)
	}
	if err := VerifyManifestProofFile(filepath.Join(t.TempDir(), "missing.json"), digest, []LogRoot{root}, now); err == nil {
		t.Fatal("verified missing proof file")
	}
}
