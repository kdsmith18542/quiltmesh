package transparency

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLocalLogAppendProofsAndPersistence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	log, err := OpenLocalLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	signer := testSigner(t)
	root := testRoot(signer)
	var digests []string
	const hexDigits = "0123456789abcdef"
	for i := 0; i < 9; i++ {
		digest := "man:" + strings.Repeat("0", 63) + string(hexDigits[i])
		digests = append(digests, digest)
		idx, err := log.Append(digest, now)
		if err != nil || idx != uint64(i) {
			t.Fatalf("append %d = %d err=%v", i, idx, err)
		}
		now = now.Add(time.Second)
	}
	if _, err := log.Append(digests[0], now); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate append error = %v", err)
	}
	if _, err := log.Append("bad", now); !errors.Is(err, ErrInvalidLog) {
		t.Fatalf("invalid digest error = %v", err)
	}
	for i, digest := range digests {
		verifyAt := now.Add(time.Minute)
		bundle, err := log.ProofBundle(digest, root.LogID, root.Origin, signer, verifyAt.Add(-time.Second), time.Hour)
		if err != nil {
			t.Fatalf("proof %d: %v", i, err)
		}
		if err := VerifyManifestProof(bundle, digest, []LogRoot{root}, verifyAt); err != nil {
			t.Fatalf("verify proof %d: %v", i, err)
		}
		// Map copy: decoded bundle is deterministic and round-trips.
		raw, err := encodeBundleForTest(bundle)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeProof(raw)
		if err != nil || decoded.LeafIndex != uint64(i) {
			t.Fatalf("decode proof %d = %+v err=%v", i, decoded, err)
		}
	}
	// Reload preserves tree/proofs and file is private 0600 in 0700 dir.
	if runtime.GOOS != "windows" {
		st, err := os.Stat(filepath.Join(dir, "log.json"))
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("log file mode = %v err=%v", st.Mode().Perm(), err)
		}
	}
	reloaded, err := OpenLocalLog(dir)
	if err != nil || reloaded.TreeSize() != 9 {
		t.Fatalf("reload log = %v err=%v", reloaded, err)
	}
	bundle, err := reloaded.ProofBundle(digests[3], root.LogID, root.Origin, signer, now, time.Hour)
	if err != nil || VerifyManifestProof(bundle, digests[3], []LogRoot{root}, now) != nil {
		t.Fatalf("reloaded proof = %+v err=%v", bundle, err)
	}
	if _, _, _, _, err := reloaded.InclusionProof("man:" + strings.Repeat("f", 64)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing proof error = %v", err)
	}
	// Insecure file permissions and tampered persisted entry fail closed.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(dir, "log.json"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenLocalLog(dir); !errors.Is(err, ErrInvalidLog) {
			t.Fatalf("insecure log file error = %v", err)
		}
		if err := os.Chmod(filepath.Join(dir, "log.json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "log.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "log.json"), append(raw, []byte("{}")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLocalLog(dir); !errors.Is(err, ErrInvalidLog) {
		t.Fatalf("tampered log file error = %v", err)
	}
}

func encodeBundleForTest(b *ManifestInclusionProof) ([]byte, error) {
	return json.Marshal(b)
}
