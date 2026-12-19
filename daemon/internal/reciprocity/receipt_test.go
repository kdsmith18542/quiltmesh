package reciprocity

import (
	"crypto/ed25519"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testKey(seed byte) ed25519.PrivateKey {
	var raw [ed25519.SeedSize]byte
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return ed25519.NewKeyFromSeed(raw[:])
}

func baseReceipt() Receipt {
	start := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	return Receipt{
		Version:   ReceiptVersion,
		Kind:      KindGenSteps,
		Manifest:  "man:" + strings.Repeat("a", 64),
		Stage:     "stage/attn",
		Units:     4,
		Lease:     "lease-0001",
		Start:     start,
		End:       start + 250,
		InHash:    HashSHA256([]byte("input frame")),
		OutHash:   HashBLAKE3([]byte("output frame")),
		Steps:     &[2]uint64{0, 4},
		SpotCheck: "man:" + strings.Repeat("b", 64),
	}
}

func mustSign(t *testing.T, r Receipt, donor, requester ed25519.PrivateKey) SignedReceipt {
	t.Helper()
	sr, err := MakeSignedReceipt(r, donor, requester)
	if err != nil {
		t.Fatalf("MakeSignedReceipt: %v", err)
	}
	return sr
}

func sameReceipt(a, b Receipt) bool {
	if a.Steps == nil || b.Steps == nil {
		if a.Steps != nil || b.Steps != nil {
			return false
		}
	} else if *a.Steps != *b.Steps {
		return false
	}
	a.Steps, b.Steps = nil, nil
	return reflect.DeepEqual(a, b)
}

func TestReceiptCanonicalSigningAndID(t *testing.T) {
	donor := testKey(1)
	requester := testKey(2)
	r := baseReceipt()
	sr := mustSign(t, r, donor, requester)
	if sr.Receipt.Donor != nodeID(donor) || sr.Receipt.Requester != nodeID(requester) {
		t.Fatalf("node ids not filled: %+v", sr.Receipt)
	}
	got, id, err := sr.Verify()
	if err != nil {
		t.Fatal(err)
	}
	if !sameReceipt(got, sr.Receipt) {
		t.Fatalf("verify changed receipt: %+v vs %+v", got, sr.Receipt)
	}
	if !strings.HasPrefix(id, "rcpt:") || len(id) != len("rcpt:")+64 {
		t.Fatalf("receipt id = %q", id)
	}
	canonical, err := sr.Receipt.CanonicalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	if len(canonical) == 0 {
		t.Fatal("empty canonical CBOR")
	}
	if want := receiptIDFromCanonical(canonical); id != want {
		t.Fatalf("id = %s want deterministic hash %s", id, want)
	}
	// Fixed vector for baseReceipt signed by testKey(1)/testKey(2): guards the
	// deterministic canonical CBOR + domain-separated ID against accidental drift.
	const expectedVectorID = "rcpt:684400e68756f09668a42879e89b217493a108fecfa2aee4ccdb3b063c51cc6b"
	if id != expectedVectorID {
		t.Fatalf("deterministic vector ID = %s want %s", id, expectedVectorID)
	}
	id2, err := sr.Receipt.ID()
	if err != nil || id2 != id {
		t.Fatalf("Receipt.ID = %q err=%v", id2, err)
	}
	raw1, err := sr.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := sr.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	if string(raw1) != string(raw2) {
		t.Fatal("signed receipt encoding is not deterministic")
	}
	sr2 := mustSign(t, r, donor, requester)
	raw3, err := sr2.MarshalCBOR()
	if err != nil || string(raw1) != string(raw3) {
		t.Fatal("re-signing the same receipt is not deterministic")
	}
	decoded, err := UnmarshalSignedReceipt(raw1)
	if err != nil {
		t.Fatal(err)
	}
	_, id3, err := decoded.Verify()
	if err != nil || id3 != id {
		t.Fatalf("decoded verify id=%q err=%v", id3, err)
	}
	decodedRaw, err := decoded.MarshalCBOR()
	if err != nil || string(decodedRaw) != string(raw1) {
		t.Fatalf("decode/re-encode changed bytes: %v", err)
	}

	// Optional fields are omitted when empty/nil, including for seed receipts.
	seed := Receipt{
		Version:  ReceiptVersion,
		Kind:     KindSeedBytes,
		Manifest: "tile:" + strings.Repeat("c", 64),
		Units:    16,
		Start:    r.Start,
		End:      r.End,
		InHash:   HashSHA256(nil),
		OutHash:  HashSHA256([]byte("seed out")),
	}
	seedSR := mustSign(t, seed, donor, requester)
	seedCanonical, err := seedSR.Receipt.CanonicalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"stage", "lease", "steps", "spot_check"} {
		if strings.Contains(string(seedCanonical), key) {
			t.Fatalf("unexpected optional key %q in canonical CBOR", key)
		}
	}
	seedRaw, err := seedSR.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	seedDecoded, err := UnmarshalSignedReceipt(seedRaw)
	if err != nil {
		t.Fatal(err)
	}
	if seedDecoded.Receipt.Stage != "" || seedDecoded.Receipt.Lease != "" || seedDecoded.Receipt.Steps != nil || seedDecoded.Receipt.SpotCheck != "" {
		t.Fatalf("optional fields round-tripped non-empty: %+v", seedDecoded.Receipt)
	}
	// Hash encodings cover both accepted forms.
	if !strings.HasPrefix(HashSHA256([]byte("x")), "sha256:") || !strings.HasPrefix(HashBLAKE3([]byte("x")), "blake3:") {
		t.Fatal("hash prefix mismatch")
	}
}

func TestReceiptValidation(t *testing.T) {
	donor := testKey(3)
	requester := testKey(4)
	valid := baseReceipt()
	valid.Donor = nodeID(donor)
	valid.Requester = nodeID(requester)
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid receipt rejected: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*Receipt)
	}{
		{"bad version", func(r *Receipt) { r.Version = 1 }},
		{"bad kind", func(r *Receipt) { r.Kind = "prompt" }},
		{"bad manifest", func(r *Receipt) { r.Manifest = "https://example.com/prompt" }},
		{"tile manifest for generation", func(r *Receipt) { r.Manifest = "tile:" + strings.Repeat("c", 64) }},
		{"bad stage", func(r *Receipt) { r.Stage = "stage/../../prompt" }},
		{"stage_steps without stage", func(r *Receipt) { r.Kind = KindStageSteps; r.Stage = "" }},
		{"gen_steps without lease", func(r *Receipt) { r.Lease = "" }},
		{"bad lease", func(r *Receipt) { r.Lease = "lease with space" }},
		{"zero units", func(r *Receipt) { r.Units = 0 }},
		{"zero start", func(r *Receipt) { r.Start = 0 }},
		{"end before start", func(r *Receipt) { r.End = r.Start - 1 }},
		{"bad in hash", func(r *Receipt) { r.InHash = "QM-CANARY-PROMPT" }},
		{"bad out hash", func(r *Receipt) { r.OutHash = "sha256:abcd" }},
		{"bad steps order", func(r *Receipt) { r.Steps = &[2]uint64{4, 4} }},
		{"bad steps reversed", func(r *Receipt) { r.Steps = &[2]uint64{5, 4} }},
		{"bad spot check", func(r *Receipt) { r.SpotCheck = "spot\ncheck" }},
		{"bad donor node id", func(r *Receipt) { r.Donor = "not-a-node" }},
		{"bad requester node id", func(r *Receipt) { r.Requester = "ed25519:short" }},
		{"same donor requester", func(r *Receipt) { r.Requester = r.Donor }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := valid
			if r.Steps != nil {
				steps := *r.Steps
				r.Steps = &steps
			}
			tc.mut(&r)
			if err := r.Validate(); err == nil {
				t.Fatalf("accepted invalid receipt: %+v", r)
			}
		})
	}
	// Seed/cache accept both man: and tile: digests.
	seed := valid
	seed.Kind = KindSeedBytes
	seed.Lease = ""
	seed.Stage = ""
	seed.Manifest = "tile:" + strings.Repeat("d", 64)
	if err := seed.Validate(); err != nil {
		t.Fatalf("valid tile seed receipt rejected: %v", err)
	}
	// Stage steps require a stage and lease.
	stage := valid
	stage.Kind = KindStageSteps
	stage.Stage = "stage/expert-3"
	if err := stage.Validate(); err != nil {
		t.Fatalf("valid stage receipt rejected: %v", err)
	}
}

func TestReceiptTamperDetection(t *testing.T) {
	donor := testKey(5)
	requester := testKey(6)
	sr := mustSign(t, baseReceipt(), donor, requester)
	raw, err := sr.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalSignedReceipt(raw); err != nil {
		t.Fatalf("valid signed receipt rejected: %v", err)
	}
	mutations := []struct {
		name string
		mut  func(*SignedReceipt)
	}{
		{"units", func(s *SignedReceipt) { s.Receipt.Units++ }},
		{"manifest", func(s *SignedReceipt) { s.Receipt.Manifest = "man:" + strings.Repeat("f", 64) }},
		{"stage", func(s *SignedReceipt) { s.Receipt.Stage = "stage/other" }},
		{"lease", func(s *SignedReceipt) { s.Receipt.Lease = "lease-0002" }},
		{"start", func(s *SignedReceipt) { s.Receipt.Start++ }},
		{"end", func(s *SignedReceipt) { s.Receipt.End++ }},
		{"in hash", func(s *SignedReceipt) { s.Receipt.InHash = HashSHA256([]byte("other")) }},
		{"out hash", func(s *SignedReceipt) { s.Receipt.OutHash = HashSHA256([]byte("other")) }},
		{"steps", func(s *SignedReceipt) { s.Receipt.Steps = &[2]uint64{1, 4} }},
		{"spot check", func(s *SignedReceipt) { s.Receipt.SpotCheck = "man:" + strings.Repeat("e", 64) }},
		{"donor id", func(s *SignedReceipt) { s.Receipt.Donor = nodeID(testKey(7)) }},
		{"requester id", func(s *SignedReceipt) { s.Receipt.Requester = nodeID(testKey(8)) }},
		{"donor signature", func(s *SignedReceipt) { s.DonorSignature[0] ^= 1 }},
		{"requester signature", func(s *SignedReceipt) { s.RequesterSignature[0] ^= 1 }},
		{"swapped signatures", func(s *SignedReceipt) {
			s.DonorSignature, s.RequesterSignature = s.RequesterSignature, s.DonorSignature
		}},
		{"missing donor signature", func(s *SignedReceipt) { s.DonorSignature = nil }},
		{"short requester signature", func(s *SignedReceipt) { s.RequesterSignature = s.RequesterSignature[:10] }},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			bad := SignedReceipt{
				Receipt:            sr.Receipt,
				DonorSignature:     append([]byte(nil), sr.DonorSignature...),
				RequesterSignature: append([]byte(nil), sr.RequesterSignature...),
			}
			if bad.Receipt.Steps != nil {
				steps := *bad.Receipt.Steps
				bad.Receipt.Steps = &steps
			}
			tc.mut(&bad)
			if _, _, err := bad.Verify(); err == nil {
				t.Fatal("tampered signed receipt verified")
			}
			if _, err := bad.MarshalCBOR(); err == nil {
				t.Fatal("tampered signed receipt marshaled")
			}
		})
	}

	// Wrong signing key vs declared donor field.
	r := baseReceipt()
	r.Donor = nodeID(donor)
	if _, err := MakeSignedReceipt(r, testKey(9), requester); err == nil {
		t.Fatal("accepted receipt signed by mismatched donor key")
	}
	// Same key as donor and requester is rejected.
	if _, err := MakeSignedReceipt(baseReceipt(), donor, donor); err == nil {
		t.Fatal("accepted self-signed donor=requester receipt")
	}
	// Flip bytes inside an otherwise valid CBOR envelope and ensure decode/verify fails.
	for _, needle := range []string{"stage/attn", "lease-0001"} {
		idx := strings.Index(string(raw), needle)
		if idx < 0 {
			t.Fatalf("missing %q in encoded receipt", needle)
		}
		tampered := append([]byte(nil), raw...)
		tampered[idx] ^= 1
		if _, err := UnmarshalSignedReceipt(tampered); err == nil {
			t.Fatalf("tampered envelope with %q mutation accepted", needle)
		}
	}
}

func TestReceiptRejectsUnknownAndNoncanonicalCBOR(t *testing.T) {
	donor := testKey(10)
	requester := testKey(11)
	sr := mustSign(t, baseReceipt(), donor, requester)
	validRaw, err := sr.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}

	// Build raw entries from the valid map and add an unknown prompt/notes field.
	entries, err := sr.Receipt.unsignedEntries()
	if err != nil {
		t.Fatal(err)
	}
	entries = append(entries,
		cborEntry{key: "donor_sig", value: cborBytes(sr.DonorSignature)},
		cborEntry{key: "requester_sig", value: cborBytes(sr.RequesterSignature)},
	)
	unknown := append(append([]cborEntry(nil), entries...), cborEntry{key: "prompt", value: cborText("QM-CANARY-PROMPT")})
	unknownRaw, err := encodeCBORMap(unknown)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalSignedReceipt(unknownRaw); err == nil || !strings.Contains(err.Error(), "unknown receipt field") {
		t.Fatalf("unknown field error = %v", err)
	}

	// Non-canonical map order: serialize a map with keys in non-sorted order.
	rawNonCanon := make([]byte, 0)
	// Take the already-sorted map entries from validRaw by encoding individual
	// entries in reverse deterministic key order via the internal entry list.
	sorted := entriesWithSigs(sr)
	for i := len(sorted) - 1; i >= 0; i-- {
		rawNonCanon = append(rawNonCanon, cborText(sorted[i].key)...)
		rawNonCanon = append(rawNonCanon, sorted[i].value...)
	}
	nonCanon := append(cborHead(5, uint64(len(sorted))), rawNonCanon...)
	if _, err := UnmarshalSignedReceipt(nonCanon); err == nil || !strings.Contains(err.Error(), "not canonical") {
		t.Fatalf("non-canonical error = %v", err)
	}

	// Duplicate keys are rejected before canonicalization.
	dup := append(cborHead(5, 2), cborText("v")...)
	dup = append(dup, cborUint(0)...)
	dup = append(dup, cborText("v")...)
	dup = append(dup, cborUint(0)...)
	if _, err := UnmarshalSignedReceipt(dup); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate key error = %v", err)
	}

	// Indefinite-length maps, trailing bytes, oversize and wrong value types fail closed.
	if _, err := UnmarshalSignedReceipt([]byte{0xbf, 0xff}); err == nil {
		t.Fatal("indefinite map accepted")
	}
	if _, err := UnmarshalSignedReceipt(append(append([]byte(nil), validRaw...), 0x00)); err == nil {
		t.Fatal("trailing byte accepted")
	}
	if _, err := UnmarshalSignedReceipt(make([]byte, MaxSignedReceiptBytes+1)); err == nil || !strings.Contains(err.Error(), "bounds") {
		t.Fatalf("oversize error = %v", err)
	}
	badVal := make([]cborEntry, 0, len(entries))
	for _, e := range entries {
		if e.key == "units" {
			e.value = cborText("not-a-uint")
		}
		badVal = append(badVal, e)
	}
	badValRaw, err := encodeCBORMap(badVal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalSignedReceipt(badValRaw); err == nil {
		t.Fatal("wrong field type accepted")
	}
	// A valid receipt re-encoded with a changed field but old signatures fails verify.
	changed := sr
	changed.Receipt.Units++
	changedRaw, err := encodeSignedReceipt(changed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalSignedReceipt(changedRaw); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("changed field error = %v", err)
	}
}

func entriesWithSigs(sr SignedReceipt) []cborEntry {
	entries, _ := sr.Receipt.unsignedEntries()
	entries = append(entries,
		cborEntry{key: "donor_sig", value: cborBytes(sr.DonorSignature)},
		cborEntry{key: "requester_sig", value: cborBytes(sr.RequesterSignature)},
	)
	// Match encodeCBORMap's sorted order.
	sortEntries(entries)
	return entries
}

func sortEntries(entries []cborEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			ki := cborText(entries[j].key)
			kj := cborText(entries[j-1].key)
			if !bytesLess(ki, kj) {
				break
			}
			entries[j], entries[j-1] = entries[j-1], entries[j]
		}
	}
}

func bytesLess(a, b []byte) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

func TestReceiptPrivacyCanary(t *testing.T) {
	const promptCanary = "QM-RECEIPT-CANARY-PROMPT-7c2f"
	const replyCanary = "QM-RECEIPT-CANARY-REPLY-9a18"
	r := baseReceipt()
	r.InHash = HashSHA256([]byte(promptCanary))
	r.OutHash = HashBLAKE3([]byte(replyCanary))
	sr := mustSign(t, r, testKey(12), testKey(13))
	raw, err := sr.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), promptCanary) || strings.Contains(string(raw), replyCanary) {
		t.Fatal("raw prompt/answer canary appeared in receipt encoding")
	}
	if s := sr.Receipt.String(); strings.Contains(s, promptCanary) || strings.Contains(s, replyCanary) {
		t.Fatalf("canary appeared in receipt String: %s", s)
	}
	if strings.Contains(string(raw), `"prompt"`) || strings.Contains(string(raw), `"answer"`) || strings.Contains(string(raw), `"text"`) {
		t.Fatalf("content-like field names in receipt encoding: %x", raw)
	}
	if _, err := UnmarshalSignedReceipt(raw); err != nil {
		t.Fatal(err)
	}
}
