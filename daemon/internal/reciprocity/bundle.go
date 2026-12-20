package reciprocity

import (
	"bytes"
	"errors"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
)

const (
	ReceiptBundleVersion  = 0
	MaxReceiptBundleBytes = 2 << 20
	MaxBundleReceipts     = 64
	MaxBundleSpotChecks   = 64
)

var (
	ErrInvalidBundle      = errors.New("reciprocity: invalid receipt bundle")
	ErrBundleSpent        = errors.New("reciprocity: receipt already redeemed")
	ErrPortableRequest    = errors.New("reciprocity: invalid portable redemption request")
	ErrPortableRejected   = errors.New("reciprocity: portable receipt rejected")
	ErrPortableManifest   = errors.New("reciprocity: portable receipt manifest not allowed")
	ErrPortableSignature  = errors.New("reciprocity: invalid receipt redemption signature")
	ErrPortableExpired    = errors.New("reciprocity: portable receipt expired or future-dated")
	ErrPortableSpentFull  = errors.New("reciprocity: portable issuer spent set full")
	ErrPortableIssuerBusy = errors.New("reciprocity: portable issuer device table full")
	ErrPortableState      = errors.New("reciprocity: portable issuer state unavailable")
)

// ReceiptBundle is a bounded portable collection of dual-signed metadata-only
// receipts plus optional metadata-only spot-check references. It contains no
// prompts, answers, token values or tensor content.
type ReceiptBundle struct {
	Version    int
	Receipts   []SignedReceipt
	SpotChecks []string
}

func validBundleRef(s string) bool {
	return validSafeRef(s)
}

// MarshalCBOR verifies every receipt and returns the canonical deterministic
// CBOR bundle envelope.
func (b ReceiptBundle) MarshalCBOR() ([]byte, error) {
	if b.Version != ReceiptBundleVersion || len(b.Receipts) == 0 || len(b.Receipts) > MaxBundleReceipts ||
		len(b.SpotChecks) > MaxBundleSpotChecks {
		return nil, ErrInvalidBundle
	}
	seenIDs := map[string]bool{}
	receipts := make([]any, 0, len(b.Receipts))
	for _, sr := range b.Receipts {
		if _, _, err := sr.Verify(); err != nil {
			return nil, ErrInvalidBundle
		}
		raw, err := encodeSignedReceipt(sr)
		if err != nil {
			return nil, ErrInvalidBundle
		}
		id, err := sr.Receipt.ID()
		if err != nil || id == "" || seenIDs[id] {
			return nil, ErrInvalidBundle
		}
		seenIDs[id] = true
		receipts = append(receipts, append([]byte(nil), raw...))
	}
	m := map[string]any{
		"v":        uint64(ReceiptBundleVersion),
		"receipts": receipts,
	}
	if len(b.SpotChecks) > 0 {
		seenRefs := map[string]bool{}
		refs := make([]any, 0, len(b.SpotChecks))
		for _, ref := range b.SpotChecks {
			if !validBundleRef(ref) || seenRefs[ref] {
				return nil, ErrInvalidBundle
			}
			seenRefs[ref] = true
			refs = append(refs, ref)
		}
		m["spot_checks"] = refs
	}
	raw, err := cbor.Encode(m)
	if err != nil || len(raw) > MaxReceiptBundleBytes {
		return nil, ErrInvalidBundle
	}
	return raw, nil
}

// UnmarshalReceiptBundle strict-decodes one canonical bundle and verifies all
// receipt signatures and bundle structure.
func UnmarshalReceiptBundle(raw []byte) (ReceiptBundle, error) {
	if len(raw) == 0 || len(raw) > MaxReceiptBundleBytes {
		return ReceiptBundle{}, ErrInvalidBundle
	}
	m, err := cbor.DecodeMap(raw)
	if err != nil {
		return ReceiptBundle{}, ErrInvalidBundle
	}
	for k := range m {
		switch k {
		case "v", "receipts", "spot_checks":
		default:
			return ReceiptBundle{}, ErrInvalidBundle
		}
	}
	v, ok := m["v"].(uint64)
	rawReceipts, okR := m["receipts"].([]any)
	if !ok || !okR || v != ReceiptBundleVersion || len(rawReceipts) == 0 || len(rawReceipts) > MaxBundleReceipts {
		return ReceiptBundle{}, ErrInvalidBundle
	}
	bundle := ReceiptBundle{Version: ReceiptBundleVersion, Receipts: make([]SignedReceipt, 0, len(rawReceipts))}
	seenIDs := map[string]bool{}
	for _, item := range rawReceipts {
		rawReceipt, ok := item.([]byte)
		if !ok || len(rawReceipt) == 0 || len(rawReceipt) > MaxSignedReceiptBytes {
			return ReceiptBundle{}, ErrInvalidBundle
		}
		sr, err := UnmarshalSignedReceipt(rawReceipt)
		if err != nil {
			return ReceiptBundle{}, ErrInvalidBundle
		}
		id, err := sr.Receipt.ID()
		if err != nil || id == "" || seenIDs[id] {
			return ReceiptBundle{}, ErrInvalidBundle
		}
		seenIDs[id] = true
		bundle.Receipts = append(bundle.Receipts, sr)
	}
	if refsRaw, exists := m["spot_checks"]; exists {
		refs, ok := refsRaw.([]any)
		if !ok || len(refs) == 0 || len(refs) > MaxBundleSpotChecks {
			return ReceiptBundle{}, ErrInvalidBundle
		}
		seen := map[string]bool{}
		for _, item := range refs {
			ref, ok := item.(string)
			if !ok || !validBundleRef(ref) || seen[ref] {
				return ReceiptBundle{}, ErrInvalidBundle
			}
			seen[ref] = true
			bundle.SpotChecks = append(bundle.SpotChecks, ref)
		}
	}
	// Re-encoding must match the input bytes exactly (already canonical from
	// DecodeMap; this also catches any bundle invariant drift).
	canonical, err := bundle.MarshalCBOR()
	if err != nil || !bytes.Equal(canonical, raw) {
		return ReceiptBundle{}, ErrInvalidBundle
	}
	return bundle, nil
}
