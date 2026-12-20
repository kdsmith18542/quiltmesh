package reciprocity

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
)

func bundleTestReceipt(donor, requester ed25519.PrivateKey, kind, manifest string, units uint64, start, end int64, nonce string) SignedReceipt {
	r := testReceipt(kind, manifest, nodeID(donor), nodeID(requester), units, start, end, nonce)
	sr, err := MakeSignedReceipt(r, donor, requester)
	if err != nil {
		panic(err)
	}
	return sr
}

func TestReceiptBundleCanonicalRoundTripAndValidation(t *testing.T) {
	donor := testKey(31)
	requester := testKey(32)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	start := now.Add(-2 * time.Second).UnixMilli()
	end := now.UnixMilli()
	manifest := "man:" + strings.Repeat("a", 64)
	canary := "QM-BUNDLE-CANARY-PROMPT-9a1e"

	r1 := testReceipt(KindSeedBytes, "tile:"+strings.Repeat("b", 64), nodeID(donor), nodeID(requester), 128, start, end, canary)
	r2 := testReceipt(KindGenSteps, manifest, nodeID(donor), nodeID(requester), 4, start, end, "bundle-2")
	sr1, err := MakeSignedReceipt(r1, donor, requester)
	if err != nil {
		t.Fatal(err)
	}
	sr2, err := MakeSignedReceipt(r2, donor, requester)
	if err != nil {
		t.Fatal(err)
	}
	bundle := ReceiptBundle{
		Version:    ReceiptBundleVersion,
		Receipts:   []SignedReceipt{sr1, sr2},
		SpotChecks: []string{"att:spot/0123456789abcdef"},
	}
	raw, err := bundle.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := bundle.MarshalCBOR()
	if err != nil || !bytes.Equal(raw, raw2) {
		t.Fatalf("bundle encoding not deterministic: %v", err)
	}
	if len(raw) == 0 || len(raw) > MaxReceiptBundleBytes {
		t.Fatalf("bundle size = %d", len(raw))
	}
	if bytes.Contains(raw, []byte(canary)) {
		t.Fatal("bundle leaked raw prompt canary")
	}
	got, err := UnmarshalReceiptBundle(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != ReceiptBundleVersion || len(got.Receipts) != 2 || len(got.SpotChecks) != 1 ||
		got.SpotChecks[0] != bundle.SpotChecks[0] {
		t.Fatalf("decoded bundle = %+v", got)
	}
	for i, want := range []SignedReceipt{sr1, sr2} {
		wantID, err := want.Receipt.ID()
		if err != nil {
			t.Fatal(err)
		}
		gotID, err := got.Receipts[i].Receipt.ID()
		if err != nil || gotID != wantID {
			t.Fatalf("receipt %d id = %q want %q err=%v", i, gotID, wantID, err)
		}
		if _, _, err := got.Receipts[i].Verify(); err != nil {
			t.Fatalf("receipt %d verify: %v", i, err)
		}
	}

	// Trailing bytes and bit flips are rejected as non-canonical/invalid.
	if _, err := UnmarshalReceiptBundle(append(append([]byte(nil), raw...), 0)); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("trailing bundle error = %v", err)
	}
	if _, err := UnmarshalReceiptBundle(raw[:len(raw)-1]); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("truncated bundle error = %v", err)
	}
	rawReceipt := mustReceiptBytes(t, sr1)
	rawReceipt[len(rawReceipt)-1] ^= 1
	tampered, err := cbor.Encode(map[string]any{
		"v":        uint64(ReceiptBundleVersion),
		"receipts": []any{rawReceipt},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalReceiptBundle(tampered); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("tampered receipt bundle error = %v", err)
	}
	if _, err := UnmarshalReceiptBundle(nil); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("empty bundle error = %v", err)
	}
	// Duplicate receipt IDs are rejected on marshal and decode construction.
	dup := bundle
	dup.Receipts = []SignedReceipt{sr1, sr1}
	if _, err := dup.MarshalCBOR(); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("duplicate receipt bundle error = %v", err)
	}
	// Invalid spot-check refs and wrong version/bounds fail closed.
	badRef := bundle
	badRef.SpotChecks = []string{"../escape"}
	if _, err := badRef.MarshalCBOR(); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("bad spot ref error = %v", err)
	}
	dupRef := bundle
	dupRef.SpotChecks = []string{"att:1", "att:1"}
	if _, err := dupRef.MarshalCBOR(); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("duplicate spot ref error = %v", err)
	}
	empty := ReceiptBundle{Version: ReceiptBundleVersion}
	if _, err := empty.MarshalCBOR(); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("empty receipts error = %v", err)
	}
	wrongVersion := bundle
	wrongVersion.Version = 1
	if _, err := wrongVersion.MarshalCBOR(); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("wrong version error = %v", err)
	}
	tooManyChecks := bundle
	tooManyChecks.SpotChecks = make([]string, MaxBundleSpotChecks+1)
	for i := range tooManyChecks.SpotChecks {
		tooManyChecks.SpotChecks[i] = "att:" + strings.Repeat("a", 8) + string(rune('a'+i%26))
	}
	if _, err := tooManyChecks.MarshalCBOR(); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("too many spot refs error = %v", err)
	}
	// Invalid signature is rejected before encoding.
	badSig := bundle
	badSig.Receipts = []SignedReceipt{sr1}
	badSig.Receipts[0].RequesterSignature = append([]byte(nil), sr1.RequesterSignature...)
	badSig.Receipts[0].RequesterSignature[0] ^= 0xff
	if _, err := badSig.MarshalCBOR(); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("bad signature bundle error = %v", err)
	}

	// Unknown fields in an otherwise canonical envelope are rejected.
	unknown, err := cbor.Encode(map[string]any{
		"v":        uint64(ReceiptBundleVersion),
		"receipts": []any{mustReceiptBytes(t, sr1)},
		"prompt":   "canary",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalReceiptBundle(unknown); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("unknown field bundle error = %v", err)
	}
	// A non-map bundle is rejected.
	notMap, err := cbor.Encode(uint64(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalReceiptBundle(notMap); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("non-map bundle error = %v", err)
	}
}

func mustReceiptBytes(t *testing.T, sr SignedReceipt) []byte {
	t.Helper()
	raw, err := sr.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
