package audit

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"runtime"
)

func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv, identity.NodeID(pub)
}

func testRecord(t *testing.T, donor, lease string, now time.Time) DenyRecord {
	t.Helper()
	return DenyRecord{
		V: RecordVersion, Donor: donor, Lease: lease, Reason: ReasonCanaryDisclosure,
		EvidenceHash: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		TimeMs:       now.UTC().UnixMilli(),
	}
}

func TestDenyRecordSignVerifyAndStore(t *testing.T) {
	_, auditorPriv, auditorID := testKey(t)
	_, _, otherAuditorID := testKey(t)
	_, _, donorID := testKey(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	rec := testRecord(t, donorID, "lease-0123456789", now)
	raw, err := SignDenyRecord(rec, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	got, gotAuditor, err := DecodeVerifiedRecord(raw, []string{auditorID})
	if err != nil || got != rec || gotAuditor != auditorID {
		t.Fatalf("decode verified = %+v auditor=%q err=%v", got, gotAuditor, err)
	}
	if _, _, err := DecodeVerifiedRecord(raw, []string{otherAuditorID}); !errors.Is(err, ErrInvalidSig) {
		t.Fatalf("untrusted auditor error = %v", err)
	}
	// Tampering signature/fields and content smuggling fail closed.
	bad := append([]byte(nil), raw...)
	bad[len(bad)-1] ^= 0xff
	if _, _, err := DecodeVerifiedRecord(bad, []string{auditorID}); err == nil {
		t.Fatal("accepted tampered signed record")
	}
	m, err := cbor.DecodeMap(raw)
	if err != nil {
		t.Fatal(err)
	}
	inner := m["record"].(map[string]any)
	inner["prompt"] = "QM-AUDIT-CANARY-33b1"
	smuggled, err := cbor.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := DecodeVerifiedRecord(smuggled, []string{auditorID}); err == nil {
		t.Fatal("accepted content-smuggled denylist record")
	} else if strings.Contains(err.Error(), "QM-AUDIT-CANARY") {
		t.Fatalf("error echoed canary: %v", err)
	}
	// Invalid reasons/ids/hashes rejected.
	badRec := rec
	badRec.Reason = "free text canary"
	if _, err := SignDenyRecord(badRec, auditorPriv); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("bad reason error = %v", err)
	}
	badRec = rec
	badRec.EvidenceHash = "not-a-hash"
	if _, err := SignDenyRecord(badRec, auditorPriv); err == nil {
		t.Fatal("accepted invalid evidence hash")
	}
	if _, err := SignDenyRecord(rec, ed25519.PrivateKey(make([]byte, 5))); err == nil {
		t.Fatal("accepted short signing key")
	}

	dir := t.TempDir()
	storePath := filepath.Join(dir, "state", "denylist.json")
	revoked := []string{}
	store, err := OpenDenyStore(DenyStoreConfig{
		Path: storePath, TrustedAuditors: []string{auditorID},
		Now: func() time.Time { return now }, OnRevoke: func(lease string) { revoked = append(revoked, lease) },
	})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := store.Add(raw)
	if err != nil || entry.Record != rec || entry.Auditor != auditorID {
		t.Fatalf("add = %+v err=%v", entry, err)
	}
	if !store.IsDenied(donorID) || !store.RevokedLease(rec.Lease) || store.RevokedLease("lease-other") {
		t.Fatal("denylist lookup mismatch")
	}
	if len(revoked) != 1 || revoked[0] != rec.Lease {
		t.Fatalf("revoked callback = %v", revoked)
	}
	if _, err := store.Add(raw); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate add error = %v", err)
	}
	// Future-dated record fails closed.
	future := testRecord(t, donorID, "lease-future-0001", now.Add(time.Hour))
	futureRaw, _ := SignDenyRecord(future, auditorPriv)
	if _, err := store.Add(futureRaw); !errors.Is(err, ErrFutureRecord) {
		t.Fatalf("future record error = %v", err)
	}
	// File is private 0600 and reload verifies signatures again.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(storePath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("denylist mode = %v err=%v", info.Mode().Perm(), err)
		}
	}
	reopened, err := OpenDenyStore(DenyStoreConfig{Path: storePath, TrustedAuditors: []string{auditorID}, Now: func() time.Time { return now }})
	if err != nil || !reopened.IsDenied(donorID) || len(reopened.Entries()) != 1 {
		t.Fatalf("reopen denylist = %v err=%v", reopened, err)
	}
	// Corrupted persisted signature fails closed.
	fileRaw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	var f denyFile
	if err := json.Unmarshal(fileRaw, &f); err != nil || len(f.Records) != 1 {
		t.Fatalf("denylist file = %s err=%v", fileRaw, err)
	}
	tamperedSigned := append([]byte(nil), raw...)
	tamperedSigned[len(tamperedSigned)-1] ^= 0xff
	f.Records = []string{base64.StdEncoding.EncodeToString(tamperedSigned)}
	badRaw, _ := json.MarshalIndent(f, "", "  ")
	if err := os.WriteFile(storePath, badRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDenyStore(DenyStoreConfig{Path: storePath, TrustedAuditors: []string{auditorID}, Now: func() time.Time { return now }}); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("tampered store error = %v", err)
	}
}

func TestSpotCheckAssignmentsAuditRequestAndComparison(t *testing.T) {
	_, _, donorID := testKey(t)
	counter := uint64(0)
	sched, err := NewSpotScheduler(SpotConfig{
		StepsFn: func(n uint64) (uint64, error) { v := counter % n; counter++; return v, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	// First 20 leases are audited in full.
	for leaseNo := uint64(1); leaseNo <= 20; leaseNo++ {
		lease := "lease-" + strings.Repeat("a", 8) + string(rune('a'+leaseNo%26))
		as, err := sched.Assign(donorID, lease, 1000, leaseNo)
		if err != nil || !as.FullLease || !as.NewDonor || len(as.StepRanges) != 1 || as.StepRanges[0] != (Range{0, 1000}) {
			t.Fatalf("new donor lease %d assignment = %+v err=%v", leaseNo, as, err)
		}
	}
	// Lease 21 samples 2% (20 steps for 1000) unique sorted steps.
	as, err := sched.Assign(donorID, "lease-sampled-0001", 1000, 21)
	if err != nil {
		t.Fatal(err)
	}
	if as.FullLease || as.NewDonor || len(as.Sampled) != 20 {
		t.Fatalf("sampled assignment = %+v", as)
	}
	for i := 1; i < len(as.Sampled); i++ {
		if as.Sampled[i] <= as.Sampled[i-1] {
			t.Fatalf("sampled steps unsorted/duplicate: %v", as.Sampled)
		}
	}
	if len(as.StepRanges) == 0 || as.StepRanges[0].From != as.Sampled[0] || as.StepRanges[len(as.StepRanges)-1].To != as.Sampled[len(as.Sampled)-1]+1 {
		t.Fatalf("step ranges = %+v", as.StepRanges)
	}
	// Small step counts still sample at least one; max cap bounds huge leases.
	small, err := sched.Assign(donorID, "lease-small-0001", 10, 21)
	if err != nil || len(small.Sampled) != 1 {
		t.Fatalf("small assignment = %+v err=%v", small, err)
	}
	big, err := sched.Assign(donorID, "lease-big-00001", 1_000_000, 21)
	if err != nil || len(big.Sampled) != DefaultMaxSampledSteps {
		t.Fatalf("big sampled count = %d err=%v", len(big.Sampled), err)
	}
	for name, args := range map[string][4]any{
		"bad donor":  {"bad", "lease-00000001", uint64(1), uint64(1)},
		"bad lease":  {donorID, "short", uint64(1), uint64(1)},
		"zero steps": {donorID, "lease-00000001", uint64(0), uint64(1)},
		"zero lease": {donorID, "lease-00000001", uint64(1), uint64(0)},
	} {
		if _, err := sched.Assign(args[0].(string), args[1].(string), args[2].(uint64), args[3].(uint64)); !errors.Is(err, ErrSampling) {
			t.Fatalf("%s error = %v", name, err)
		}
	}
	req := AuditRequest{V: RecordVersion, Lease: "lease-sampled-0001", Donor: donorID, StepRanges: as.StepRanges,
		InputDigest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	rawReq, err := EncodeAuditRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	decReq, err := DecodeAuditRequest(rawReq)
	if err != nil || decReq.Lease != req.Lease || len(decReq.StepRanges) != len(req.StepRanges) || decReq.InputDigest != req.InputDigest {
		t.Fatalf("audit request roundtrip = %+v err=%v", decReq, err)
	}
	// Unknown content fields fail closed.
	m, _ := cbor.DecodeMap(rawReq)
	m["prompt"] = "QM-AUDIT-CANARY"
	badReq, _ := cbor.Encode(m)
	if _, err := DecodeAuditRequest(badReq); err == nil {
		t.Fatal("accepted audit request with content field")
	}
	// Cosine comparison threshold and validation.
	got := []float32{1, 2, 3, 4}
	want := []float32{1, 2, 3, 4}
	cos, ok, err := CosineSimilarity(got, want)
	if err != nil || !ok || cos < 0.999 {
		t.Fatalf("identical vectors = %v %v %v", cos, ok, err)
	}
	_, ok, _ = CosineSimilarity([]float32{1, 0}, []float32{0, 1})
	if ok {
		t.Fatal("orthogonal vectors passed spot check")
	}
	for _, bad := range [][2][]float32{
		{nil, nil},
		{{1}, {1, 2}},
		{{0, 0}, {0, 0}},
		{{float32(math.NaN())}, {1}},
	} {
		if _, _, err := CosineSimilarity(bad[0], bad[1]); err == nil {
			t.Fatalf("accepted bad comparison input %v", bad)
		}
	}
}
