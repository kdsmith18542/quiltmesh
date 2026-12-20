package reciprocity

import (
	"bytes"
	"crypto/ed25519"
	"strings"
	"testing"
)

func proposalKeys(t *testing.T) (ed25519.PrivateKey, ed25519.PrivateKey, string, string) {
	t.Helper()
	_, donorPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, reqPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorID := nodeID(donorPriv)
	reqID := nodeID(reqPriv)
	return donorPriv, reqPriv, donorID, reqID
}

func proposalReceipt(donorID, reqID string) Receipt {
	return Receipt{
		Version: ReceiptVersion, Kind: KindGenSteps,
		Manifest: "man:" + strings.Repeat("ab", 32),
		Donor:    donorID, Requester: reqID, Units: 2, Lease: "lease-0123456789",
		Start: 1000, End: 2000,
		InHash:  "sha256:" + strings.Repeat("11", 32),
		OutHash: "sha256:" + strings.Repeat("22", 32),
		Steps:   &[2]uint64{0, 2},
	}
}

func TestReceiptProposalExchangeAndCountersign(t *testing.T) {
	donorPriv, reqPriv, donorID, reqID := proposalKeys(t)
	r := proposalReceipt(donorID, reqID)
	raw, err := SignReceiptProposal(r, SignerRequester, reqPriv)
	if err != nil {
		t.Fatal(err)
	}
	prop, err := UnmarshalReceiptProposal(raw)
	rCanon, _ := r.CanonicalCBOR()
	propCanon, _ := prop.Receipt.CanonicalCBOR()
	if err != nil || prop.Signer != SignerRequester || !bytes.Equal(rCanon, propCanon) {
		t.Fatalf("proposal = %+v err=%v", prop, err)
	}
	sr, err := prop.Countersign(SignerDonor, donorPriv)
	if err != nil {
		t.Fatal(err)
	}
	got, id, err := sr.Verify()
	if err != nil || got.Manifest != r.Manifest || id == "" {
		t.Fatalf("signed receipt = %+v id=%q err=%v", got, id, err)
	}
	encoded, err := sr.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalSignedReceipt(encoded)
	if err != nil || decoded.Receipt.String() != sr.Receipt.String() {
		t.Fatalf("signed receipt decode = %+v err=%v", decoded, err)
	}
	// Tampered proposals, wrong signer/key and duplicate countersign fail.
	bad := append([]byte(nil), raw...)
	bad[len(bad)-1] ^= 0xff
	if _, err := UnmarshalReceiptProposal(bad); err == nil {
		t.Fatal("accepted tampered proposal")
	}
	if _, err := SignReceiptProposal(r, SignerRequester, donorPriv); err == nil {
		t.Fatal("accepted mismatched proposal key")
	}
	if _, err := SignReceiptProposal(r, "other", reqPriv); err == nil {
		t.Fatal("accepted invalid proposal signer")
	}
	if _, err := prop.Countersign(SignerRequester, reqPriv); err == nil {
		t.Fatal("countersigned with same party role")
	}
	if _, err := prop.Countersign(SignerDonor, reqPriv); err == nil {
		t.Fatal("countersigned with wrong key")
	}
	// Unknown fields / non-canonical CBOR rejected.
	if _, err := UnmarshalReceiptProposal(append(raw, 0)); err == nil {
		t.Fatal("accepted trailing bytes after proposal")
	}
	if _, err := UnmarshalReceipt([]byte{0}); err == nil {
		t.Fatal("accepted invalid canonical receipt")
	}
	if _, err := UnmarshalReceiptProposal(nil); err == nil {
		t.Fatal("accepted empty proposal")
	}
	// Proposal helper only supports opposite-party countersigning with valid keys.
	if _, err := (ReceiptProposal{Receipt: r, Signer: SignerDonor}).Countersign(SignerRequester, reqPriv); err == nil {
		t.Fatal("accepted proposal without signature")
	}
	if _, _, err := (&SignedReceipt{}).Verify(); err == nil {
		t.Fatal("accepted empty signed receipt")
	}
}
