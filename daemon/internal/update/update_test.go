package update

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"runtime"
)

func testSigners(t *testing.T, n int) ([]*provenance.Signer, []provenance.SignerKeys) {
	t.Helper()
	signers := make([]*provenance.Signer, n)
	keys := make([]provenance.SignerKeys, n)
	for i := range signers {
		s, err := provenance.GenerateSigner(nil)
		if err != nil {
			t.Fatal(err)
		}
		signers[i] = s
		keys[i] = s.Keys()
	}
	return signers, keys
}

func validRelease(seq uint64, now time.Time) *Release {
	return &Release{
		V: SchemaVersion, Sequence: seq, Version: "0.2.0", Channel: "stable",
		CreatedAt: now.Add(-time.Minute),
		Artifacts: []Artifact{{
			Target: "Quiltmesh-0.2.0.bin", Size: 4096,
			SHA256: strings.Repeat("ab", 32), URLs: []string{"https://downloads.example/releases/0.2.0.bin"},
		}},
		SBOMHash: "sha256:" + strings.Repeat("cd", 32),
	}
}

func TestReleaseThresholdVerificationAndTamper(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	signers, keys := testSigners(t, 3)
	pinned := keys
	rel := validRelease(1, now)
	env, err := SignRelease(signers[:2], rel)
	if err != nil {
		t.Fatal(err)
	}
	vr, err := VerifyRelease(env, pinned, now)
	if err != nil || vr.Release.Sequence != 1 || len(vr.SignedBy) != 2 || !strings.HasPrefix(vr.PayloadDigest, "sha256:") {
		t.Fatalf("verify release = %+v err=%v", vr, err)
	}
	// One signer is below threshold.
	one, err := SignRelease(signers[:1], rel)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRelease(one, pinned, now); !errors.Is(err, ErrThreshold) {
		t.Fatalf("one-signer error = %v", err)
	}
	// Emergency skips delay only with all pinned keys.
	emergency := *rel
	emergency.Emergency = true
	em2, err := SignRelease(signers[:2], &emergency)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRelease(em2, pinned, now); !errors.Is(err, ErrEmergencyThreshold) {
		t.Fatalf("emergency 2-signer error = %v", err)
	}
	em3, err := SignRelease(signers, &emergency)
	if err != nil {
		t.Fatal(err)
	}
	if vr3, err := VerifyRelease(em3, pinned, now); err != nil || len(vr3.SignedBy) != 3 {
		t.Fatalf("emergency 3-signer = %+v err=%v", vr3, err)
	}
	// Unknown signer included fails closed.
	unknown, err := SignRelease([]*provenance.Signer{signers[0], signers[1], (func() *provenance.Signer {
		s, _ := provenance.GenerateSigner(nil)
		return s
	})()}, rel)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRelease(unknown, pinned, now); !errors.Is(err, ErrUnknownSigner) {
		t.Fatalf("unknown signer error = %v", err)
	}
	// Canonical payload tampering (adding sharedMode/caps fields) fails.
	rawMap := map[string]any{
		"v": 0, "sequence": uint64(1), "version": "0.2.0", "channel": "stable",
		"created_at": rel.CreatedAt, "artifacts": []any{}, "sbom_hash": rel.SBOMHash,
		"sharedMode": true,
	}
	payload, _ := manifest.CanonicalJSON(rawMap)
	tamperedEnv := &provenance.Envelope{PayloadType: ReleasePayloadType, Payload: ""}
	part, err := signers[0].Sign(ReleasePayloadType, payload)
	if err != nil {
		t.Fatal(err)
	}
	tamperedEnv.Payload = part.Payload
	tamperedEnv.Signatures = part.Signatures
	if _, err := VerifyRelease(tamperedEnv, pinned, now); err == nil {
		t.Fatal("accepted release with unknown/tampered fields")
	}
	// Future-created release rejected.
	future := validRelease(2, now.Add(time.Hour))
	futEnv, _ := SignRelease(signers[:2], future)
	if _, err := VerifyRelease(futEnv, pinned, now); !errors.Is(err, ErrReleaseFuture) {
		t.Fatalf("future release error = %v", err)
	}
	// Validation rejects unsafe targets/URLs/sizes/hashes.
	for name, mutate := range map[string]func(*Release){
		"http url":        func(r *Release) { r.Artifacts[0].URLs = []string{"http://downloads.example/x"} },
		"path traversal":  func(r *Release) { r.Artifacts[0].Target = "../evil" },
		"empty artifacts": func(r *Release) { r.Artifacts = nil },
		"zero size":       func(r *Release) { r.Artifacts[0].Size = 0 },
		"bad hash":        func(r *Release) { r.Artifacts[0].SHA256 = "xyz" },
		"bad version":     func(r *Release) { r.Version = "bad version" },
		"zero seq":        func(r *Release) { r.Sequence = 0 },
	} {
		r := validRelease(3, now)
		mutate(r)
		if err := ValidateRelease(r); err == nil {
			t.Fatalf("accepted invalid release: %s", name)
		}
	}
}

func TestManagerDelayRollbackEmergencyAndPersistence(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	signers, pinned := testSigners(t, 3)
	path := filepath.Join(t.TempDir(), "state", "updates.json")
	mgr, err := OpenManager(ManagerConfig{Path: path, PinnedKeys: pinned, Now: clock, Delay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	rel1 := validRelease(1, now)
	env1, _ := SignRelease(signers[:2], rel1)
	dec, err := mgr.Observe(env1)
	if err != nil || dec.State != "pending" || !dec.InstallAfter.Equal(now.Add(time.Hour)) {
		t.Fatalf("observe release 1 = %+v err=%v", dec, err)
	}
	if _, err := mgr.MarkInstalled(env1); !errors.Is(err, ErrDelayNotElapsed) {
		t.Fatalf("early install error = %v", err)
	}
	now = now.Add(30 * time.Minute)
	dec, err = mgr.Observe(env1)
	if err != nil || dec.State != "pending" || !dec.InstallAfter.Equal(time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)) {
		t.Fatalf("observe mid-delay = %+v err=%v", dec, err)
	}
	now = now.Add(30 * time.Minute)
	dec, err = mgr.Observe(env1)
	if err != nil || dec.State != "eligible" {
		t.Fatalf("observe eligible = %+v err=%v", dec, err)
	}
	installed, err := mgr.MarkInstalled(env1)
	if err != nil || installed.State != "installed" || mgr.Status("stable").InstalledSequence != 1 {
		t.Fatalf("install release 1 = %+v status=%+v err=%v", installed, mgr.Status("stable"), err)
	}
	// Same installed release is idempotent; conflicts/rollbacks fail closed.
	same, err := mgr.Observe(env1)
	if err != nil || same.State != "installed" {
		t.Fatalf("observe installed = %+v err=%v", same, err)
	}
	// Sequence 2 pending, then a conflicting digest at same sequence rejected.
	rel2 := validRelease(2, now)
	env2, _ := SignRelease(signers[:2], rel2)
	dec, err = mgr.Observe(env2)
	if err != nil || dec.State != "pending" {
		t.Fatalf("observe release 2 = %+v err=%v", dec, err)
	}
	conflict := validRelease(2, now)
	conflict.Version = "0.2.1"
	conflictEnv, _ := SignRelease(signers[:2], conflict)
	if _, err := mgr.Observe(conflictEnv); !errors.Is(err, ErrRollback) {
		t.Fatalf("conflict release error = %v", err)
	}
	// Older sequence than installed/pending fails rollback.
	old := validRelease(1, now)
	old.Version = "0.1.0"
	oldEnv, _ := SignRelease(signers[:2], old)
	if _, err := mgr.Observe(oldEnv); !errors.Is(err, ErrRollback) {
		t.Fatalf("rollback error = %v", err)
	}
	// Emergency release skips the delay only when all three keys sign.
	rel3 := validRelease(3, now)
	rel3.Emergency = true
	em2, _ := SignRelease(signers[:2], rel3)
	if _, err := mgr.Observe(em2); !errors.Is(err, ErrEmergencyThreshold) {
		t.Fatalf("2-signature emergency error = %v", err)
	}
	em3, _ := SignRelease(signers, rel3)
	emDec, err := mgr.Observe(em3)
	if err != nil || emDec.State != "eligible" || !emDec.InstallAfter.Equal(now) {
		t.Fatalf("emergency observe = %+v err=%v", emDec, err)
	}
	if _, err := mgr.MarkInstalled(em3); err != nil {
		t.Fatal(err)
	}
	// Pending first-seen survives restart and clock rollback fails closed.
	now = now.Add(time.Minute)
	rel4 := validRelease(4, now)
	env4, _ := SignRelease(signers[:2], rel4)
	seenAt := now
	if dec, err = mgr.Observe(env4); err != nil || dec.State != "pending" {
		t.Fatalf("observe release 4 = %+v err=%v", dec, err)
	}
	reopened, err := OpenManager(ManagerConfig{Path: path, PinnedKeys: pinned, Now: func() time.Time { return now }, Delay: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if st := reopened.Status("stable"); st.InstalledSequence != 3 || st.PendingSequence != 4 || !st.PendingFirstSeen.Equal(seenAt) {
		t.Fatalf("reopened status = %+v", st)
	}
	now = seenAt.Add(-time.Second)
	if _, err := reopened.Observe(env4); !errors.Is(err, ErrClockRollback) {
		t.Fatalf("clock rollback error = %v", err)
	}
	// State file is 0600; insecure permissions fail closed.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("state mode = %v err=%v", info.Mode().Perm(), err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenManager(ManagerConfig{Path: path, PinnedKeys: pinned}); !errors.Is(err, ErrInvalidStateFile) {
			t.Fatalf("insecure state file error = %v", err)
		}
	}
}

func TestLoadKeysFileStrict(t *testing.T) {
	_, keys := testSigners(t, 3)
	path := filepath.Join(t.TempDir(), "update-roots.json")
	raw, err := json.Marshal(map[string]any{"schema": 0, "update_keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadKeysFile(path)
	if err != nil || len(loaded) != 3 {
		t.Fatalf("load keys = %v err=%v", loaded, err)
	}
	if loaded[0].Ed25519 > loaded[1].Ed25519 || loaded[1].Ed25519 > loaded[2].Ed25519 {
		t.Fatal("keys not sorted deterministically")
	}
	for name, bad := range map[string]string{
		"unknown":  `{"schema":0,"update_keys":[],"extra":1}`,
		"trailing": `{"schema":0,"update_keys":[]} {}`,
		"too few":  `{"schema":0,"update_keys":[]}`,
		"schema":   `{"schema":1,"update_keys":[]}`,
	} {
		badPath := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(badPath, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadKeysFile(badPath); err == nil {
			t.Fatalf("accepted %s roots file", name)
		}
	}
	dup, _ := json.Marshal(map[string]any{"schema": 0, "update_keys": []provenance.SignerKeys{keys[0], keys[1], keys[0]}})
	badPath := filepath.Join(t.TempDir(), "dup.json")
	if err := os.WriteFile(badPath, dup, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeysFile(badPath); err == nil {
		t.Fatal("accepted duplicate update key")
	}
}
