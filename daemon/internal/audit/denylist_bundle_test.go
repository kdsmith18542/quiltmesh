package audit

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
)

func TestDenyBundleCanonicalVerifyAndAtomicStoreImport(t *testing.T) {
	_, auditorPriv, auditorID := testKey(t)
	_, _, donorID := testKey(t)
	_, _, otherDonorID := testKey(t)
	now := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	rec1 := testRecord(t, donorID, "lease-bundle-0001", now)
	rec2 := testRecord(t, otherDonorID, "lease-bundle-0002", now.Add(time.Second))
	raw1, err := SignDenyRecord(rec1, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := SignDenyRecord(rec2, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	// Duplicate input records are de-duplicated deterministically.
	bundle, err := BuildDenyBundle([][]byte{raw2, raw1, raw2}, []string{auditorID})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := DecodeDenyBundle(bundle, []string{auditorID})
	if err != nil || len(entries) != 2 {
		t.Fatalf("decoded bundle entries=%d err=%v", len(entries), err)
	}
	if entries[0].Record != rec1 && entries[0].Record != rec2 {
		t.Fatalf("unexpected bundle entry: %+v", entries[0])
	}
	if _, err := DecodeDenyBundle(bundle, []string{"ed25519:" + string(bytes.Repeat([]byte("A"), 43))}); err == nil {
		t.Fatal("decoded bundle with untrusted auditor")
	}
	// Tampered, content-smuggled, unsorted and duplicate-record bundles fail closed.
	tampered := append([]byte(nil), bundle...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := DecodeDenyBundle(tampered, []string{auditorID}); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("tampered bundle error = %v", err)
	}
	top, err := cbor.DecodeMap(bundle)
	if err != nil {
		t.Fatal(err)
	}
	top["prompt"] = "QM-BUNDLE-CANARY"
	smuggled, err := cbor.Encode(top)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeDenyBundle(smuggled, []string{auditorID}); err == nil {
		t.Fatal("accepted content-smuggled denylist bundle")
	}
	ordered := top["records"].([]any)
	reversedRecords := []any{append([]byte(nil), ordered[1].([]byte)...), append([]byte(nil), ordered[0].([]byte)...)}
	reversed, err := cbor.Encode(map[string]any{
		"v": uint64(DenyBundleVersion), "records": reversedRecords,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeDenyBundle(reversed, []string{auditorID}); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("unsorted bundle error = %v", err)
	}
	dup, err := cbor.Encode(map[string]any{
		"v": uint64(DenyBundleVersion), "records": []any{append([]byte(nil), raw1...), append([]byte(nil), raw1...)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeDenyBundle(dup, []string{auditorID}); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("duplicate bundle error = %v", err)
	}
	if _, err := BuildDenyBundle(nil, []string{auditorID}); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("empty build error = %v", err)
	}

	dir := t.TempDir()
	storePath := filepath.Join(dir, "state", "denylist.json")
	revoked := map[string]int{}
	store, err := OpenDenyStore(DenyStoreConfig{
		Path: storePath, TrustedAuditors: []string{auditorID}, Now: func() time.Time { return now },
		OnRevoke: func(lease string) { revoked[lease]++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	added, err := store.AddBundle(bundle)
	if err != nil || len(added) != 2 || !store.IsDenied(donorID) || !store.IsDenied(otherDonorID) ||
		!store.RevokedLease(rec1.Lease) || !store.RevokedLease(rec2.Lease) || len(revoked) != 2 {
		t.Fatalf("add bundle added=%+v revoked=%v err=%v", added, revoked, err)
	}
	// Re-import is idempotent and calls no extra revoke callback.
	added, err = store.AddBundle(bundle)
	if err != nil || len(added) != 0 || len(store.Entries()) != 2 || len(revoked) != 2 {
		t.Fatalf("re-import bundle added=%d count=%d revoked=%v err=%v", len(added), len(store.Entries()), revoked, err)
	}
	// A future-dated record rejects the whole bundle without adding earlier valid records.
	future := testRecord(t, donorID, "lease-bundle-future", now.Add(time.Hour))
	futureRaw, err := SignDenyRecord(future, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	extra := testRecord(t, donorID, "lease-bundle-extra1", now)
	extraRaw, err := SignDenyRecord(extra, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	futureBundle, err := BuildDenyBundle([][]byte{extraRaw, futureRaw}, []string{auditorID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddBundle(futureBundle); !errors.Is(err, ErrFutureRecord) {
		t.Fatalf("future bundle error = %v", err)
	}
	if len(store.Entries()) != 2 || store.RevokedLease(extra.Lease) {
		t.Fatalf("future bundle mutated store: %+v", store.Entries())
	}
	// Untrusted-auditor bundles reject atomically.
	_, otherPriv, otherID := testKey(t)
	untrustedRec := testRecord(t, donorID, "lease-bundle-untrusted", now)
	untrustedRaw, _ := SignDenyRecord(untrustedRec, otherPriv)
	if _, err := BuildDenyBundle([][]byte{untrustedRaw}, []string{otherID}); err != nil {
		t.Fatal(err)
	}
	validPlusUntrusted, err := BuildDenyBundle([][]byte{extraRaw, untrustedRaw}, []string{auditorID, otherID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddBundle(validPlusUntrusted); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("untrusted stored bundle error = %v", err)
	}
	if len(store.Entries()) != 2 {
		t.Fatalf("untrusted bundle mutated store: %+v", store.Entries())
	}
	// Reload verifies persisted bundle-added records.
	reopened, err := OpenDenyStore(DenyStoreConfig{Path: storePath, TrustedAuditors: []string{auditorID}, Now: func() time.Time { return now }})
	if err != nil || len(reopened.Entries()) != 2 || !reopened.IsDenied(donorID) {
		t.Fatalf("reopened bundle store = %+v err=%v", reopened, err)
	}
	// Persistence failure rolls back every record from the bundle.
	if err := os.Remove(storePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(storePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddBundle(bundleWithOnly(t, []DenyRecord{extra}, auditorPriv, auditorID)); err == nil {
		t.Fatal("bundle import succeeded with broken persistence path")
	}
	if len(store.Entries()) != 2 || store.RevokedLease(extra.Lease) {
		t.Fatalf("failed bundle import mutated store: %+v", store.Entries())
	}
}

func bundleWithOnly(t *testing.T, records []DenyRecord, priv ed25519.PrivateKey, auditorID string) []byte {
	t.Helper()
	var raws [][]byte
	for _, rec := range records {
		raw, err := SignDenyRecord(rec, priv)
		if err != nil {
			t.Fatal(err)
		}
		raws = append(raws, raw)
	}
	bundle, err := BuildDenyBundle(raws, []string{auditorID})
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}
