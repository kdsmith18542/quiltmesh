// Package reciprocity implements v1 pairwise receipts and the local
// reciprocity ledger from 12-identity-reciprocity-credits.md.
//
// Receipts are deterministic CBOR metadata signed by both parties (no
// prompts, answers, tokens, activations, IPs or model-use history), and the
// ledger is a bounded local metadata store keyed by peer node key. This
// package also provides portable receipt bundles and a receipt issuer (bounded
// in-memory state with optional metadata-only 0600 persistence) with a
// TLS-only redemption handler (bundle.go, portable_issuer.go);
// blind priority tokens live in internal/blindtoken.
package reciprocity

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"lukechampine.com/blake3"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

const (
	ReceiptVersion = 0

	KindSeedBytes  = "seed_bytes"
	KindCacheBytes = "cache_bytes"
	KindGenSteps   = "gen_steps"
	KindStageSteps = "stage_steps"
	KindSpotCheck  = "spot_check"

	// MaxSignedReceiptBytes bounds decoder work and memory.
	MaxSignedReceiptBytes = 16 << 10
)

var (
	signatureDomain = []byte("quiltmesh/receipt/v0\x00")
	idDomain        = []byte("quiltmesh/receipt-id/v0\x00")

	manIDRE   = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	anyIDRE   = regexp.MustCompile(`^(man|tile):[0-9a-f]{64}$`)
	hashRE    = regexp.MustCompile(`^(sha256|blake3):[0-9a-f]{64}$`)
	safeRefRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/#-]{0,127}$`)
)

var validKinds = map[string]bool{
	KindSeedBytes:  true,
	KindCacheBytes: true,
	KindGenSteps:   true,
	KindStageSteps: true,
	KindSpotCheck:  true,
}

// HashSHA256 returns the canonical receipt hash form of data.
func HashSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// HashBLAKE3 returns the canonical BLAKE3 receipt hash form of data.
func HashBLAKE3(data []byte) string {
	sum := blake3.Sum256(data)
	return "blake3:" + hex.EncodeToString(sum[:])
}

// Receipt is the unsigned, metadata-only payload. Start and End are Unix
// milliseconds (UTC). Optional fields are omitted from canonical CBOR when
// empty/nil.
type Receipt struct {
	Version   int
	Kind      string
	Manifest  string
	Stage     string
	Donor     string
	Requester string
	Units     uint64
	Lease     string
	Start     int64
	End       int64
	InHash    string
	OutHash   string
	Steps     *[2]uint64
	SpotCheck string
}

// SignedReceipt is a Receipt plus both Ed25519 signatures over the
// domain-separated canonical unsigned CBOR payload.
type SignedReceipt struct {
	Receipt            Receipt
	DonorSignature     []byte
	RequesterSignature []byte
}

// Validate checks the structural and privacy bounds of a receipt. It never
// accepts raw prompt/answer/model-file fields.
func (r Receipt) Validate() error {
	if r.Version != ReceiptVersion {
		return fmt.Errorf("unsupported receipt version %d", r.Version)
	}
	if !validKinds[r.Kind] {
		return fmt.Errorf("unsupported receipt kind %q", r.Kind)
	}
	if r.Kind == KindSeedBytes || r.Kind == KindCacheBytes {
		if !anyIDRE.MatchString(r.Manifest) {
			return errors.New("seed/cache receipt needs a man: or tile: digest")
		}
	} else if !manIDRE.MatchString(r.Manifest) {
		return errors.New("receipt needs a man: manifest digest")
	}
	if r.Stage != "" && !validSafeRef(r.Stage) {
		return errors.New("invalid receipt stage reference")
	}
	if r.Kind == KindStageSteps && r.Stage == "" {
		return errors.New("stage_steps receipt requires a stage id")
	}
	if r.Lease != "" && !validSafeRef(r.Lease) {
		return errors.New("invalid receipt lease id")
	}
	if (r.Kind == KindGenSteps || r.Kind == KindStageSteps) && r.Lease == "" {
		return errors.New("inference receipt requires a lease id")
	}
	if r.Units == 0 {
		return errors.New("receipt units must be positive")
	}
	if r.Start <= 0 || r.End < r.Start {
		return errors.New("invalid receipt time range")
	}
	if !hashRE.MatchString(r.InHash) || !hashRE.MatchString(r.OutHash) {
		return errors.New("receipt in_hash/out_hash must be sha256/blake3 prefixed 64-hex digests")
	}
	if r.Steps != nil && r.Steps[1] <= r.Steps[0] {
		return errors.New("receipt steps range must be increasing")
	}
	if r.SpotCheck != "" && !validSafeRef(r.SpotCheck) {
		return errors.New("invalid spot_check reference")
	}
	donorPub, err := identity.ParseNodeID(r.Donor)
	if err != nil {
		return fmt.Errorf("receipt donor: %w", err)
	}
	requesterPub, err := identity.ParseNodeID(r.Requester)
	if err != nil {
		return fmt.Errorf("receipt requester: %w", err)
	}
	if ed25519.PublicKey(donorPub).Equal(ed25519.PublicKey(requesterPub)) {
		return errors.New("receipt donor and requester must be distinct keys")
	}
	return nil
}

func validSafeRef(s string) bool {
	return safeRefRE.MatchString(s) && !strings.Contains(s, "..")
}

func (r Receipt) unsignedEntries() ([]cborEntry, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	entries := []cborEntry{
		{key: "v", value: cborUint(uint64(r.Version))},
		{key: "kind", value: cborText(r.Kind)},
		{key: "man", value: cborText(r.Manifest)},
		{key: "donor", value: cborText(r.Donor)},
		{key: "requester", value: cborText(r.Requester)},
		{key: "units", value: cborUint(r.Units)},
		{key: "start", value: cborUint(uint64(r.Start))},
		{key: "end", value: cborUint(uint64(r.End))},
		{key: "in_hash", value: cborText(r.InHash)},
		{key: "out_hash", value: cborText(r.OutHash)},
	}
	if r.Stage != "" {
		entries = append(entries, cborEntry{key: "stage", value: cborText(r.Stage)})
	}
	if r.Lease != "" {
		entries = append(entries, cborEntry{key: "lease", value: cborText(r.Lease)})
	}
	if r.Steps != nil {
		entries = append(entries, cborEntry{
			key:   "steps",
			value: cborArray(cborUint(r.Steps[0]), cborUint(r.Steps[1])),
		})
	}
	if r.SpotCheck != "" {
		entries = append(entries, cborEntry{key: "spot_check", value: cborText(r.SpotCheck)})
	}
	return entries, nil
}

// CanonicalCBOR returns the deterministic RFC 8949 encoding of the unsigned
// receipt payload. Signatures and receipt_id are not part of these bytes.
func (r Receipt) CanonicalCBOR() ([]byte, error) {
	entries, err := r.unsignedEntries()
	if err != nil {
		return nil, err
	}
	return encodeCBORMap(entries)
}

// ID derives the deterministic receipt id from the domain-separated canonical
// unsigned payload: rcpt:<sha256 hex>.
func (r Receipt) ID() (string, error) {
	canonical, err := r.CanonicalCBOR()
	if err != nil {
		return "", err
	}
	return receiptIDFromCanonical(canonical), nil
}

func receiptIDFromCanonical(canonical []byte) string {
	h := sha256.New()
	_, _ = h.Write(idDomain)
	_, _ = h.Write(canonical)
	return "rcpt:" + hex.EncodeToString(h.Sum(nil))
}

func signingMessage(canonical []byte) []byte {
	msg := make([]byte, 0, len(signatureDomain)+len(canonical))
	msg = append(msg, signatureDomain...)
	msg = append(msg, canonical...)
	return msg
}

// MakeSignedReceipt validates r, fills in Donor/Requester node IDs from the
// provided keys if empty (or verifies they match), and signs with both keys.
// Signatures are deterministic Ed25519 over domain-separated canonical CBOR.
func MakeSignedReceipt(r Receipt, donorPriv, requesterPriv ed25519.PrivateKey) (SignedReceipt, error) {
	if len(donorPriv) != ed25519.PrivateKeySize || len(requesterPriv) != ed25519.PrivateKeySize {
		return SignedReceipt{}, errors.New("receipt signing requires two Ed25519 private keys")
	}
	donorPub := donorPriv.Public().(ed25519.PublicKey)
	requesterPub := requesterPriv.Public().(ed25519.PublicKey)
	donorID := identity.NodeID(donorPub)
	requesterID := identity.NodeID(requesterPub)
	if r.Donor == "" {
		r.Donor = donorID
	} else if r.Donor != donorID {
		return SignedReceipt{}, errors.New("receipt donor field does not match donor signing key")
	}
	if r.Requester == "" {
		r.Requester = requesterID
	} else if r.Requester != requesterID {
		return SignedReceipt{}, errors.New("receipt requester field does not match requester signing key")
	}
	canonical, err := r.CanonicalCBOR()
	if err != nil {
		return SignedReceipt{}, err
	}
	msg := signingMessage(canonical)
	sr := SignedReceipt{
		Receipt:            r,
		DonorSignature:     ed25519.Sign(donorPriv, msg),
		RequesterSignature: ed25519.Sign(requesterPriv, msg),
	}
	if _, _, err := sr.Verify(); err != nil {
		return SignedReceipt{}, err
	}
	return sr, nil
}

func encodeSignedReceipt(sr SignedReceipt) ([]byte, error) {
	entries, err := sr.Receipt.unsignedEntries()
	if err != nil {
		return nil, err
	}
	if len(sr.DonorSignature) != ed25519.SignatureSize || len(sr.RequesterSignature) != ed25519.SignatureSize {
		return nil, errors.New("signed receipt requires both 64-byte signatures")
	}
	entries = append(entries,
		cborEntry{key: "donor_sig", value: cborBytes(sr.DonorSignature)},
		cborEntry{key: "requester_sig", value: cborBytes(sr.RequesterSignature)},
	)
	return encodeCBORMap(entries)
}

// MarshalCBOR verifies both signatures and returns the canonical signed
// receipt envelope as deterministic CBOR.
func (sr SignedReceipt) MarshalCBOR() ([]byte, error) {
	if _, _, err := sr.Verify(); err != nil {
		return nil, err
	}
	return encodeSignedReceipt(sr)
}

// Verify checks structural validity and both Ed25519 signatures, returning a
// copy of the receipt and its deterministic ID.
func (sr SignedReceipt) Verify() (Receipt, string, error) {
	r := sr.Receipt
	if err := r.Validate(); err != nil {
		return Receipt{}, "", err
	}
	canonical, err := r.CanonicalCBOR()
	if err != nil {
		return Receipt{}, "", err
	}
	msg := signingMessage(canonical)
	donorPub, err := identity.ParseNodeID(r.Donor)
	if err != nil {
		return Receipt{}, "", err
	}
	requesterPub, err := identity.ParseNodeID(r.Requester)
	if err != nil {
		return Receipt{}, "", err
	}
	if len(sr.DonorSignature) != ed25519.SignatureSize || !ed25519.Verify(donorPub, msg, sr.DonorSignature) {
		return Receipt{}, "", errors.New("invalid donor receipt signature")
	}
	if len(sr.RequesterSignature) != ed25519.SignatureSize || !ed25519.Verify(requesterPub, msg, sr.RequesterSignature) {
		return Receipt{}, "", errors.New("invalid requester receipt signature")
	}
	return r, receiptIDFromCanonical(canonical), nil
}

// decodeReceiptFields strict-decodes the canonical receipt fields from a CBOR
// map. Signatures are optional only for unsigned canonical receipt decoding.
func decodeReceiptFields(m map[string]any, allowSigs bool) (Receipt, []byte, []byte, error) {
	var r Receipt
	var donorSig, requesterSig []byte
	readUint := func(v any) (uint64, bool) {
		n, ok := v.(uint64)
		return n, ok
	}
	for key, value := range m {
		switch key {
		case "v":
			n, ok := readUint(value)
			if !ok || n > math.MaxInt32 {
				return Receipt{}, nil, nil, errors.New("receipt v is not a uint")
			}
			r.Version = int(n)
		case "kind":
			s, ok := value.(string)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt kind is not text")
			}
			r.Kind = s
		case "man":
			s, ok := value.(string)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt man is not text")
			}
			r.Manifest = s
		case "stage":
			s, ok := value.(string)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt stage is not text")
			}
			r.Stage = s
		case "donor":
			s, ok := value.(string)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt donor is not text")
			}
			r.Donor = s
		case "requester":
			s, ok := value.(string)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt requester is not text")
			}
			r.Requester = s
		case "units":
			n, ok := readUint(value)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt units is not a uint")
			}
			r.Units = n
		case "lease":
			s, ok := value.(string)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt lease is not text")
			}
			r.Lease = s
		case "start":
			n, ok := readUint(value)
			if !ok || n > math.MaxInt64 {
				return Receipt{}, nil, nil, errors.New("receipt start is not a uint")
			}
			r.Start = int64(n)
		case "end":
			n, ok := readUint(value)
			if !ok || n > math.MaxInt64 {
				return Receipt{}, nil, nil, errors.New("receipt end is not a uint")
			}
			r.End = int64(n)
		case "in_hash":
			s, ok := value.(string)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt in_hash is not text")
			}
			r.InHash = s
		case "out_hash":
			s, ok := value.(string)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt out_hash is not text")
			}
			r.OutHash = s
		case "steps":
			arr, ok := value.([]any)
			if !ok || len(arr) != 2 {
				return Receipt{}, nil, nil, errors.New("receipt steps must be a two-element array")
			}
			from, ok1 := readUint(arr[0])
			to, ok2 := readUint(arr[1])
			if !ok1 || !ok2 {
				return Receipt{}, nil, nil, errors.New("receipt steps must be uints")
			}
			r.Steps = &[2]uint64{from, to}
		case "spot_check":
			s, ok := value.(string)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt spot_check is not text")
			}
			r.SpotCheck = s
		case "donor_sig":
			if !allowSigs {
				return Receipt{}, nil, nil, fmt.Errorf("unknown receipt field %q", key)
			}
			b, ok := value.([]byte)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt donor_sig is not bytes")
			}
			donorSig = b
		case "requester_sig":
			if !allowSigs {
				return Receipt{}, nil, nil, fmt.Errorf("unknown receipt field %q", key)
			}
			b, ok := value.([]byte)
			if !ok {
				return Receipt{}, nil, nil, errors.New("receipt requester_sig is not bytes")
			}
			requesterSig = b
		default:
			// Unknown fields are rejected so no prompt/answer/usage data can be
			// smuggled into a receipt map.
			return Receipt{}, nil, nil, fmt.Errorf("unknown receipt field %q", key)
		}
	}
	return r, donorSig, requesterSig, nil
}

// UnmarshalReceipt strictly decodes an unsigned canonical receipt payload.
func UnmarshalReceipt(raw []byte) (Receipt, error) {
	if len(raw) == 0 || len(raw) > MaxSignedReceiptBytes {
		return Receipt{}, errors.New("receipt size out of bounds")
	}
	val, rest, err := parseCBORValue(raw, 0, MaxSignedReceiptBytes)
	if err != nil {
		return Receipt{}, fmt.Errorf("receipt CBOR: %w", err)
	}
	if len(rest) != 0 {
		return Receipt{}, errors.New("trailing bytes after receipt CBOR")
	}
	m, ok := val.(map[string]any)
	if !ok {
		return Receipt{}, errors.New("receipt must be a CBOR map")
	}
	r, _, _, err := decodeReceiptFields(m, false)
	if err != nil {
		return Receipt{}, err
	}
	if err := r.Validate(); err != nil {
		return Receipt{}, err
	}
	expected, err := r.CanonicalCBOR()
	if err != nil {
		return Receipt{}, err
	}
	if !bytesEqual(expected, raw) {
		return Receipt{}, errors.New("receipt CBOR is not canonical")
	}
	return r, nil
}

// UnmarshalSignedReceipt strictly decodes deterministic CBOR, rejects unknown
// or non-canonical fields, and verifies both signatures.
func UnmarshalSignedReceipt(raw []byte) (SignedReceipt, error) {
	if len(raw) == 0 || len(raw) > MaxSignedReceiptBytes {
		return SignedReceipt{}, errors.New("receipt size out of bounds")
	}
	val, rest, err := parseCBORValue(raw, 0, MaxSignedReceiptBytes)
	if err != nil {
		return SignedReceipt{}, fmt.Errorf("receipt CBOR: %w", err)
	}
	if len(rest) != 0 {
		return SignedReceipt{}, errors.New("trailing bytes after receipt CBOR")
	}
	m, ok := val.(map[string]any)
	if !ok {
		return SignedReceipt{}, errors.New("receipt must be a CBOR map")
	}
	r, donorSig, requesterSig, err := decodeReceiptFields(m, true)
	if err != nil {
		return SignedReceipt{}, err
	}
	sr := SignedReceipt{Receipt: r, DonorSignature: donorSig, RequesterSignature: requesterSig}
	expected, err := encodeSignedReceipt(sr)
	if err != nil {
		return SignedReceipt{}, err
	}
	if !bytesEqual(expected, raw) {
		return SignedReceipt{}, errors.New("receipt CBOR is not canonical")
	}
	if _, _, err := sr.Verify(); err != nil {
		return SignedReceipt{}, err
	}
	return sr, nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// String is intentionally metadata-only to avoid accidentally logging content
// or key material; it reports the ID and fields without signatures.
func (r Receipt) String() string {
	id, err := r.ID()
	if err != nil {
		id = "rcpt:<invalid>"
	}
	return strings.TrimSpace(fmt.Sprintf("%s kind=%s man=%s donor=%s requester=%s units=%d", id, r.Kind, r.Manifest, r.Donor, r.Requester, r.Units))
}
