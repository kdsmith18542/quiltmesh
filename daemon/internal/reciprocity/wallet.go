package reciprocity

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"sync"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

const (
	ReceiptWalletStateVersion = 0
	DefaultWalletMaxReceipts  = 128
	MaxWalletReceipts         = 256
	MaxWalletSignedBytes      = 4 << 20
)

var (
	ErrInvalidWalletConfig = errors.New("reciprocity: invalid receipt wallet config")
	ErrWalletInvalid       = errors.New("reciprocity: invalid receipt wallet state")
	ErrWalletFull          = errors.New("reciprocity: receipt wallet full")
	ErrWalletEmpty         = errors.New("reciprocity: receipt wallet empty")
	ErrWalletState         = errors.New("reciprocity: receipt wallet state unavailable")
)

// ReceiptWalletConfig configures a bounded local collection of earned
// dual-signed metadata-only receipts for later portable redemption.
type ReceiptWalletConfig struct {
	// DeviceID binds the wallet to the local donor/device node key that signed
	// the collected receipts. BuildRedemptionRequest requires the matching
	// private key.
	DeviceID    string
	MaxReceipts int
	// StatePath optionally persists only metadata-only signed receipts in a
	// strict private 0600 JSON file across restarts.
	StatePath string
}

// ReceiptWalletSnapshot is the metadata-only view of collected receipts.
type ReceiptWalletSnapshot struct {
	ReceiptCount     int               `json:"receiptCount"`
	MaxReceipts      int               `json:"maxReceipts"`
	ReceiptIDs       []string          `json:"receiptIds"`
	UnitsByKind      map[string]uint64 `json:"unitsByKind"`
	TotalSignedBytes int               `json:"totalSignedBytes"`
	Persistent       bool              `json:"persistent"`
}

type walletEntry struct {
	receipt SignedReceipt
	raw     []byte
}

// ReceiptWallet is a bounded, optionally persisted collection of verified
// donor-side metadata-only SignedReceipts. It never stores prompts, answers,
// tokens, activations or model content.
type ReceiptWallet struct {
	mu        sync.Mutex
	deviceID  string
	max       int
	statePath string
	order     []string
	entries   map[string]walletEntry
	total     int
}

type receiptWalletRow struct {
	Raw string `json:"raw"`
}

type receiptWalletStateFile struct {
	V        int                `json:"v"`
	Receipts []receiptWalletRow `json:"receipts"`
}

// OpenReceiptWallet validates config and loads optional private state.
func OpenReceiptWallet(cfg ReceiptWalletConfig) (*ReceiptWallet, error) {
	if _, err := identity.ParseNodeID(cfg.DeviceID); err != nil {
		return nil, ErrInvalidWalletConfig
	}
	if cfg.MaxReceipts == 0 {
		cfg.MaxReceipts = DefaultWalletMaxReceipts
	}
	if cfg.MaxReceipts < 1 || cfg.MaxReceipts > MaxWalletReceipts {
		return nil, ErrInvalidWalletConfig
	}
	w := &ReceiptWallet{
		deviceID: cfg.DeviceID, max: cfg.MaxReceipts, statePath: cfg.StatePath,
		entries: map[string]walletEntry{},
	}
	if cfg.StatePath != "" {
		if err := ensurePortableStateDir(cfg.StatePath); err != nil {
			return nil, ErrWalletState
		}
		if err := w.loadStateLocked(); err != nil {
			return nil, ErrWalletState
		}
	}
	return w, nil
}

func (w *ReceiptWallet) loadStateLocked() error {
	raw, exists, err := readPortablePrivateState(w.statePath)
	if err != nil || !exists {
		if err != nil {
			return err
		}
		return nil
	}
	var f receiptWalletStateFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("reciprocity: trailing receipt wallet state")
	}
	if f.V != ReceiptWalletStateVersion || len(f.Receipts) > w.max {
		return errors.New("reciprocity: invalid receipt wallet state bounds")
	}
	for _, row := range f.Receipts {
		rawReceipt, err := base64.RawStdEncoding.DecodeString(row.Raw)
		if err != nil || len(rawReceipt) == 0 || len(rawReceipt) > MaxSignedReceiptBytes {
			return errors.New("reciprocity: invalid receipt wallet entry")
		}
		sr, err := UnmarshalSignedReceipt(rawReceipt)
		if err != nil {
			return errors.New("reciprocity: invalid receipt wallet receipt")
		}
		receipt, id, err := sr.Verify()
		if err != nil || receipt.Donor != w.deviceID {
			return errors.New("reciprocity: receipt wallet party mismatch")
		}
		if _, dup := w.entries[id]; dup {
			return errors.New("reciprocity: duplicate receipt wallet entry")
		}
		canonical, err := encodeSignedReceipt(sr)
		if err != nil || !bytes.Equal(canonical, rawReceipt) {
			return errors.New("reciprocity: non-canonical receipt wallet entry")
		}
		if w.total+len(canonical) > MaxWalletSignedBytes {
			return errors.New("reciprocity: receipt wallet exceeds size limit")
		}
		w.entries[id] = walletEntry{receipt: sr, raw: canonical}
		w.order = append(w.order, id)
		w.total += len(canonical)
	}
	return nil
}

func (w *ReceiptWallet) saveStateLocked() error {
	if w.statePath == "" {
		return nil
	}
	rows := make([]receiptWalletRow, 0, len(w.order))
	for _, id := range w.order {
		entry, ok := w.entries[id]
		if !ok {
			continue
		}
		rows = append(rows, receiptWalletRow{Raw: base64.RawStdEncoding.EncodeToString(entry.raw)})
	}
	return writePortablePrivateState(w.statePath, receiptWalletStateFile{V: ReceiptWalletStateVersion, Receipts: rows})
}

// Add verifies and stores one donor-side SignedReceipt. Duplicate receipt IDs
// are idempotent and report added=false. The wallet is bounded by count and
// total signed bytes; persistence failures roll back the in-memory change.
func (w *ReceiptWallet) Add(sr SignedReceipt) (bool, error) {
	if w == nil {
		return false, ErrInvalidWalletConfig
	}
	r, id, err := sr.Verify()
	if err != nil || r.Donor != w.deviceID {
		return false, ErrWalletInvalid
	}
	raw, err := encodeSignedReceipt(sr)
	if err != nil || len(raw) == 0 || len(raw) > MaxSignedReceiptBytes {
		return false, ErrWalletInvalid
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.entries[id]; ok {
		return false, nil
	}
	if len(w.order) >= w.max || w.total+len(raw) > MaxWalletSignedBytes {
		return false, ErrWalletFull
	}
	srCopy := sr
	srCopy.DonorSignature = append([]byte(nil), sr.DonorSignature...)
	srCopy.RequesterSignature = append([]byte(nil), sr.RequesterSignature...)
	if sr.Receipt.Steps != nil {
		steps := *sr.Receipt.Steps
		srCopy.Receipt.Steps = &steps
	}
	w.entries[id] = walletEntry{receipt: srCopy, raw: append([]byte(nil), raw...)}
	w.order = append(w.order, id)
	w.total += len(raw)
	if err := w.saveStateLocked(); err != nil {
		delete(w.entries, id)
		w.order = w.order[:len(w.order)-1]
		w.total -= len(raw)
		return false, ErrWalletState
	}
	return true, nil
}

// Snapshot returns metadata-only counts and receipt IDs. No signatures or
// requester/donor key material are returned.
func (w *ReceiptWallet) Snapshot() ReceiptWalletSnapshot {
	if w == nil {
		return ReceiptWalletSnapshot{ReceiptIDs: []string{}, UnitsByKind: map[string]uint64{}}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := append([]string(nil), w.order...)
	units := map[string]uint64{}
	for _, id := range w.order {
		entry := w.entries[id]
		units[entry.receipt.Receipt.Kind] += entry.receipt.Receipt.Units
	}
	return ReceiptWalletSnapshot{
		ReceiptCount: len(w.order), MaxReceipts: w.max, ReceiptIDs: ids,
		UnitsByKind: units, TotalSignedBytes: w.total, Persistent: w.statePath != "",
	}
}

// BuildRedemptionRequest constructs a bounded deterministic-CBOR receipt
// bundle and device-signed redemption request from up to maxReceipts collected
// receipts (0 means the bundle maximum). It does not mutate the wallet.
func (w *ReceiptWallet) BuildRedemptionRequest(deviceKey ed25519.PrivateKey, maxReceipts int, spotChecks []string) (ReceiptRedeemRequest, []string, error) {
	if w == nil || len(deviceKey) != ed25519.PrivateKeySize {
		return ReceiptRedeemRequest{}, nil, ErrInvalidWalletConfig
	}
	pub := deviceKey.Public().(ed25519.PublicKey)
	if identity.NodeID(pub) != w.deviceID {
		return ReceiptRedeemRequest{}, nil, ErrPortableSignature
	}
	if maxReceipts == 0 {
		maxReceipts = MaxBundleReceipts
	}
	if maxReceipts < 1 || maxReceipts > MaxBundleReceipts {
		return ReceiptRedeemRequest{}, nil, ErrInvalidWalletConfig
	}
	if len(spotChecks) > MaxBundleSpotChecks {
		return ReceiptRedeemRequest{}, nil, ErrInvalidBundle
	}
	seenRefs := map[string]bool{}
	for _, ref := range spotChecks {
		if !validBundleRef(ref) || seenRefs[ref] {
			return ReceiptRedeemRequest{}, nil, ErrInvalidBundle
		}
		seenRefs[ref] = true
	}
	w.mu.Lock()
	var selected []SignedReceipt
	var ids []string
	var lastRaw []byte
	for _, id := range w.order {
		if len(selected) >= maxReceipts {
			break
		}
		entry, ok := w.entries[id]
		if !ok {
			continue
		}
		selected = append(selected, entry.receipt)
		raw, err := (ReceiptBundle{Version: ReceiptBundleVersion, Receipts: selected, SpotChecks: spotChecks}).MarshalCBOR()
		if err != nil {
			selected = selected[:len(selected)-1]
			if len(selected) == 0 {
				w.mu.Unlock()
				return ReceiptRedeemRequest{}, nil, ErrInvalidBundle
			}
			break
		}
		ids = append(ids, id)
		lastRaw = raw
	}
	w.mu.Unlock()
	if len(selected) == 0 || len(lastRaw) == 0 {
		return ReceiptRedeemRequest{}, nil, ErrWalletEmpty
	}
	sig, err := SignReceiptBundleSubmission(deviceKey, lastRaw)
	if err != nil {
		return ReceiptRedeemRequest{}, nil, ErrPortableSignature
	}
	return ReceiptRedeemRequest{
		V: ReceiptBundleVersion, Bundle: append([]byte(nil), lastRaw...),
		DeviceKey: append([]byte(nil), pub...), Signature: sig,
	}, ids, nil
}

// Remove deletes the selected receipt IDs from the wallet atomically; state
// persistence failure rolls back the in-memory removal and returns
// ErrWalletState. Unknown IDs are ignored.
func (w *ReceiptWallet) Remove(ids []string) (int, error) {
	if w == nil {
		return 0, ErrInvalidWalletConfig
	}
	if len(ids) == 0 {
		return 0, nil
	}
	remove := map[string]bool{}
	for _, id := range ids {
		remove[id] = true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	oldOrder := append([]string(nil), w.order...)
	oldEntries := make(map[string]walletEntry, len(w.entries))
	for k, v := range w.entries {
		oldEntries[k] = v
	}
	oldTotal := w.total
	removed := 0
	w.order = w.order[:0]
	for _, id := range oldOrder {
		if remove[id] {
			removed++
			delete(w.entries, id)
			continue
		}
		w.order = append(w.order, id)
	}
	if removed == 0 {
		w.order = oldOrder
		return 0, nil
	}
	w.total = 0
	for _, id := range w.order {
		w.total += len(w.entries[id].raw)
	}
	if err := w.saveStateLocked(); err != nil {
		w.order = oldOrder
		w.entries = oldEntries
		w.total = oldTotal
		return 0, ErrWalletState
	}
	return removed, nil
}
