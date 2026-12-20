package sharednode

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func tokenDigest(tokens []uint64) string {
	h := sha256.New()
	var buf [8]byte
	for _, tok := range tokens {
		binary.BigEndian.PutUint64(buf[:], tok)
		_, _ = h.Write(buf[:])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func requesterID(reqKey ed25519.PrivateKey) (string, error) {
	if len(reqKey) != ed25519.PrivateKeySize {
		return "", errors.New("invalid requester key")
	}
	return identity.NodeID(reqKey.Public().(ed25519.PublicKey)), nil
}

// exchangeRequesterReceipt sends the requester-signed receipt proposal over
// the encrypted link and returns the donor-countersigned dual-signed receipt.
func exchangeRequesterReceipt(ctx context.Context, link Link, r reciprocity.Receipt, reqKey ed25519.PrivateKey) (*reciprocity.SignedReceipt, error) {
	proposal, err := reciprocity.SignReceiptProposal(r, reciprocity.SignerRequester, reqKey)
	if err != nil {
		return nil, fmt.Errorf("%w: receipt proposal", ErrProtocol)
	}
	if err := link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeReceipt, Data: proposal}); err != nil {
		return nil, fmt.Errorf("%w: send receipt: %v", ErrProtocol, err)
	}
	msg, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive receipt: %v", ErrProtocol, err)
	}
	if msg.Type != sharedproto.TypeReceipt {
		return nil, fmt.Errorf("%w: unexpected receipt response %s", ErrProtocol, msg.Type)
	}
	sr, err := reciprocity.UnmarshalSignedReceipt(msg.Data)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid countersigned receipt", ErrProtocol)
	}
	expectedCanonical, err := r.CanonicalCBOR()
	if err != nil {
		return nil, fmt.Errorf("%w: receipt canonical encoding", ErrProtocol)
	}
	actualCanonical, err := sr.Receipt.CanonicalCBOR()
	if err != nil || !bytes.Equal(expectedCanonical, actualCanonical) {
		return nil, fmt.Errorf("%w: receipt fields mismatch", ErrProtocol)
	}
	return &sr, nil
}

func validateReceiptFields(r reciprocity.Receipt, kind, manifest, stage, lease, donorID string,
	units uint64, steps *[2]uint64, inHash, outHash string, now time.Time) error {
	if r.Kind != kind || r.Manifest != manifest || r.Stage != stage || r.Lease != lease ||
		r.Donor != donorID || r.Units != units || r.InHash != inHash || r.OutHash != outHash {
		return errors.New("receipt fields mismatch")
	}
	if steps == nil || r.Steps == nil || *r.Steps != *steps {
		return errors.New("receipt steps mismatch")
	}
	if r.Start <= 0 || r.End < r.Start || r.End > now.Add(5*time.Minute).UnixMilli() {
		return errors.New("receipt time bounds invalid")
	}
	return nil
}

func donorReceiveAndCountersign(ctx context.Context, link Link, donorKey ed25519.PrivateKey,
	validate func(reciprocity.Receipt) error,
	onReceipt func(reciprocity.SignedReceipt)) (*reciprocity.SignedReceipt, error) {
	msg, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive receipt proposal: %v", ErrProtocol, err)
	}
	if msg.Type != sharedproto.TypeReceipt {
		return nil, fmt.Errorf("%w: expected receipt proposal", ErrProtocol)
	}
	prop, err := reciprocity.UnmarshalReceiptProposal(msg.Data)
	if err != nil || prop.Signer != reciprocity.SignerRequester {
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeReceipt, Data: []byte{0}})
		return nil, fmt.Errorf("%w: invalid receipt proposal", ErrProtocol)
	}
	if err := validate(prop.Receipt); err != nil {
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeReceipt, Data: []byte{0}})
		return nil, fmt.Errorf("%w: receipt rejected", ErrProtocol)
	}
	sr, err := prop.Countersign(reciprocity.SignerDonor, donorKey)
	if err != nil {
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeReceipt, Data: []byte{0}})
		return nil, fmt.Errorf("%w: receipt countersign failed", ErrProtocol)
	}
	raw, err := sr.MarshalCBOR()
	if err != nil {
		return nil, fmt.Errorf("%w: receipt encoding failed", ErrProtocol)
	}
	if err := link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeReceipt, Data: raw}); err != nil {
		return nil, fmt.Errorf("%w: send receipt: %v", ErrProtocol, err)
	}
	if onReceipt != nil {
		onReceipt(sr)
	}
	return &sr, nil
}
