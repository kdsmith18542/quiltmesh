package reciprocity

import (
	"bytes"
	"crypto/ed25519"
	"errors"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

const (
	ReceiptProposalVersion = 0
	SignerRequester        = "requester"
	SignerDonor            = "donor"
	maxProposalBytes       = MaxSignedReceiptBytes + 1024
)

// ReceiptProposal is one party's deterministic-CBOR signed receipt proposal
// exchanged before the second party countersigns it.
type ReceiptProposal struct {
	Receipt   Receipt
	Signer    string
	Signature []byte
}

func validProposalSigner(signer string) bool {
	return signer == SignerRequester || signer == SignerDonor
}

func signerPublicID(r Receipt, signer string) (string, error) {
	switch signer {
	case SignerRequester:
		return r.Requester, nil
	case SignerDonor:
		return r.Donor, nil
	default:
		return "", errors.New("invalid receipt proposal signer")
	}
}

func signReceiptCanonical(canonical []byte, priv ed25519.PrivateKey) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("receipt signing requires an Ed25519 private key")
	}
	return ed25519.Sign(priv, signingMessage(canonical)), nil
}

// SignReceiptProposal signs an unsigned receipt as signer ("requester" or
// "donor") and returns canonical deterministic CBOR for over-wire exchange.
func SignReceiptProposal(r Receipt, signer string, priv ed25519.PrivateKey) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if !validProposalSigner(signer) || len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid receipt proposal signer/key")
	}
	id, err := signerPublicID(r, signer)
	if err != nil {
		return nil, err
	}
	pub, err := identity.ParseNodeID(id)
	if err != nil {
		return nil, errors.New("invalid receipt proposal signer key")
	}
	if !bytes.Equal(pub, priv.Public().(ed25519.PublicKey)) {
		return nil, errors.New("receipt proposal key does not match signer field")
	}
	canonical, err := r.CanonicalCBOR()
	if err != nil {
		return nil, err
	}
	sig, err := signReceiptCanonical(canonical, priv)
	if err != nil {
		return nil, err
	}
	raw, err := encodeCBORMap([]cborEntry{
		{key: "v", value: cborUint(ReceiptProposalVersion)},
		{key: "receipt", value: cborBytes(canonical)},
		{key: "signer", value: cborText(signer)},
		{key: "sig", value: cborBytes(sig)},
	})
	if err != nil || len(raw) > maxProposalBytes {
		return nil, errors.New("invalid receipt proposal encoding")
	}
	return raw, nil
}

// UnmarshalReceiptProposal strict-decodes a signed proposal and verifies its
// signature against the receipt's signer field.
func UnmarshalReceiptProposal(raw []byte) (ReceiptProposal, error) {
	if len(raw) == 0 || len(raw) > maxProposalBytes {
		return ReceiptProposal{}, errors.New("receipt proposal size out of bounds")
	}
	val, rest, err := parseCBORValue(raw, 0, maxProposalBytes)
	if err != nil || len(rest) != 0 {
		return ReceiptProposal{}, errors.New("invalid receipt proposal CBOR")
	}
	m, ok := val.(map[string]any)
	if !ok || len(m) != 4 {
		return ReceiptProposal{}, errors.New("invalid receipt proposal map")
	}
	v, okV := m["v"].(uint64)
	receiptRaw, okR := m["receipt"].([]byte)
	signer, okS := m["signer"].(string)
	sig, okSig := m["sig"].([]byte)
	if !okV || !okR || !okS || !okSig || v != ReceiptProposalVersion || !validProposalSigner(signer) || len(sig) != ed25519.SignatureSize {
		return ReceiptProposal{}, errors.New("invalid receipt proposal fields")
	}
	r, err := UnmarshalReceipt(receiptRaw)
	if err != nil {
		return ReceiptProposal{}, err
	}
	canonical, err := r.CanonicalCBOR()
	if err != nil || !bytes.Equal(canonical, receiptRaw) {
		return ReceiptProposal{}, errors.New("receipt proposal payload is not canonical")
	}
	id, err := signerPublicID(r, signer)
	if err != nil {
		return ReceiptProposal{}, err
	}
	pub, err := identity.ParseNodeID(id)
	if err != nil || !ed25519.Verify(pub, signingMessage(canonical), sig) {
		return ReceiptProposal{}, errors.New("invalid receipt proposal signature")
	}
	expected, err := encodeCBORMap([]cborEntry{
		{key: "v", value: cborUint(ReceiptProposalVersion)},
		{key: "receipt", value: cborBytes(canonical)},
		{key: "signer", value: cborText(signer)},
		{key: "sig", value: cborBytes(sig)},
	})
	if err != nil || !bytes.Equal(expected, raw) {
		return ReceiptProposal{}, errors.New("receipt proposal CBOR is not canonical")
	}
	return ReceiptProposal{Receipt: r, Signer: signer, Signature: sig}, nil
}

// Countersign adds the opposite party's signature to a verified proposal.
func (p ReceiptProposal) Countersign(signer string, priv ed25519.PrivateKey) (SignedReceipt, error) {
	if !validProposalSigner(p.Signer) || !validProposalSigner(signer) || signer == p.Signer || len(priv) != ed25519.PrivateKeySize {
		return SignedReceipt{}, errors.New("invalid receipt countersign request")
	}
	if err := p.Receipt.Validate(); err != nil {
		return SignedReceipt{}, err
	}
	if len(p.Signature) != ed25519.SignatureSize {
		return SignedReceipt{}, errors.New("invalid receipt proposal signature")
	}
	id, err := signerPublicID(p.Receipt, p.Signer)
	if err != nil {
		return SignedReceipt{}, err
	}
	pub, err := identity.ParseNodeID(id)
	if err != nil {
		return SignedReceipt{}, errors.New("invalid receipt proposal signer key")
	}
	canonical, err := p.Receipt.CanonicalCBOR()
	if err != nil {
		return SignedReceipt{}, err
	}
	if !ed25519.Verify(pub, signingMessage(canonical), p.Signature) {
		return SignedReceipt{}, errors.New("invalid receipt proposal signature")
	}
	id2, err := signerPublicID(p.Receipt, signer)
	if err != nil {
		return SignedReceipt{}, err
	}
	pub2, err := identity.ParseNodeID(id2)
	if err != nil || !bytes.Equal(pub2, priv.Public().(ed25519.PublicKey)) {
		return SignedReceipt{}, errors.New("receipt countersign key does not match signer field")
	}
	sig, err := signReceiptCanonical(canonical, priv)
	if err != nil {
		return SignedReceipt{}, err
	}
	sr := SignedReceipt{Receipt: p.Receipt}
	if signer == SignerDonor {
		sr.DonorSignature = sig
		sr.RequesterSignature = p.Signature
	} else {
		sr.DonorSignature = p.Signature
		sr.RequesterSignature = sig
	}
	if _, _, err := sr.Verify(); err != nil {
		return SignedReceipt{}, err
	}
	return sr, nil
}
