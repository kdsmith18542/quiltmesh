package reciprocity

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

const (
	ledgerVersion   = 1
	maxVoidedLeases = 4096

	weightSeedByte  = 1.0
	weightCacheByte = 1.0
	weightGenStep   = float64(1 << 20) // 1 MiB-equivalent per completed step
	weightStageStep = float64(1 << 20)
	weightSpotCheck = float64(1 << 20)
)

// Errors returned by ledger operations.
var (
	ErrDuplicateReceipt = errors.New("receipt already applied")
	ErrNotParty         = errors.New("local node is not a party to this receipt")
	ErrReceiptExpired   = errors.New("receipt expired for local replay context")
	ErrReceiptFuture    = errors.New("receipt timestamp is in the future")
	ErrLedgerFull       = errors.New("local ledger peer limit reached")
	ErrWrongLedgerNode  = errors.New("ledger belongs to a different local node")
	ErrReceiptVoided    = errors.New("receipt lease voided by denylist/audit")
	ErrInvalidLease     = errors.New("invalid lease id")
)

// Config controls starting-value decay/cap parameters (12 §3.3). Zero values
// are replaced with defaults; tests can lower caps to exercise bounds.
type Config struct {
	HalfLife               time.Duration
	MaxPeerBalance         float64
	DailyCreditCap         float64
	DailyDiminishThreshold float64
	DiminishFactor         float64
	MaxReceiptsPerPeer     int
	MaxPeers               int
	MaxReceiptAge          time.Duration
	MaxClockSkew           time.Duration
	Weights                map[string]float64
}

// DefaultConfig returns the published starting values: 30-day half-life,
// 100 GiB-equivalent peer cap, 10 GiB-equivalent daily credit cap with 25%
// credit above the 2 GiB-equivalent daily threshold, 30-day receipt replay
// window, 5-minute clock skew, and bounded peer/receipt storage.
func DefaultConfig() Config {
	return Config{
		HalfLife:               30 * 24 * time.Hour,
		MaxPeerBalance:         float64(100 << 30),
		DailyCreditCap:         float64(10 << 30),
		DailyDiminishThreshold: float64(2 << 30),
		DiminishFactor:         0.25,
		MaxReceiptsPerPeer:     256,
		MaxPeers:               4096,
		MaxReceiptAge:          30 * 24 * time.Hour,
		MaxClockSkew:           5 * time.Minute,
		Weights: map[string]float64{
			KindSeedBytes:  weightSeedByte,
			KindCacheBytes: weightCacheByte,
			KindGenSteps:   weightGenStep,
			KindStageSteps: weightStageStep,
			KindSpotCheck:  weightSpotCheck,
		},
	}
}

func (c Config) normalized() (Config, error) {
	def := DefaultConfig()
	if c.HalfLife <= 0 {
		c.HalfLife = def.HalfLife
	}
	if c.MaxPeerBalance <= 0 {
		c.MaxPeerBalance = def.MaxPeerBalance
	}
	if c.DailyCreditCap <= 0 {
		c.DailyCreditCap = def.DailyCreditCap
	}
	if c.DailyDiminishThreshold <= 0 {
		c.DailyDiminishThreshold = def.DailyDiminishThreshold
	}
	if c.DiminishFactor <= 0 || c.DiminishFactor > 1 {
		c.DiminishFactor = def.DiminishFactor
	}
	if c.MaxReceiptsPerPeer <= 0 {
		c.MaxReceiptsPerPeer = def.MaxReceiptsPerPeer
	}
	if c.MaxPeers <= 0 {
		c.MaxPeers = def.MaxPeers
	}
	if c.MaxReceiptAge <= 0 {
		c.MaxReceiptAge = def.MaxReceiptAge
	}
	if c.MaxClockSkew <= 0 {
		c.MaxClockSkew = def.MaxClockSkew
	}
	if math.IsNaN(c.MaxPeerBalance) || math.IsInf(c.MaxPeerBalance, 0) ||
		math.IsNaN(c.DailyCreditCap) || math.IsInf(c.DailyCreditCap, 0) ||
		math.IsNaN(c.DailyDiminishThreshold) || math.IsInf(c.DailyDiminishThreshold, 0) ||
		math.IsNaN(c.DiminishFactor) || math.IsInf(c.DiminishFactor, 0) {
		return Config{}, errors.New("invalid ledger numeric cap parameters")
	}
	if c.DailyDiminishThreshold > c.DailyCreditCap {
		c.DailyDiminishThreshold = c.DailyCreditCap
	}
	weights := map[string]float64{}
	for _, kind := range []string{KindSeedBytes, KindCacheBytes, KindGenSteps, KindStageSteps, KindSpotCheck} {
		w := def.Weights[kind]
		if c.Weights != nil {
			if override, ok := c.Weights[kind]; ok {
				w = override
			}
		}
		if w <= 0 || math.IsNaN(w) || math.IsInf(w, 0) {
			return Config{}, fmt.Errorf("invalid work weight for %s", kind)
		}
		weights[kind] = w
	}
	c.Weights = weights
	return c, nil
}

func (c Config) weightFor(kind string, units uint64) float64 {
	return c.Weights[kind] * float64(units)
}

type peerRecord struct {
	NodeID          string    `json:"node_id"`
	VerifiedUnits   uint64    `json:"verified_units"`
	ServedUsUnits   uint64    `json:"served_us_units"`
	ServedByUsUnits uint64    `json:"served_by_us_units"`
	Balance         float64   `json:"balance"`
	Day             string    `json:"day"`
	DayCredited     float64   `json:"day_credited"`
	LastReceipts    []string  `json:"last_receipts"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type ledgerState struct {
	Version      int                    `json:"version"`
	LocalNode    string                 `json:"local_node"`
	Peers        map[string]*peerRecord `json:"peers"`
	VoidedLeases []string               `json:"voided_leases,omitempty"`
}

// PeerStats is the public metadata-only view of a peer in the local ledger.
type PeerStats struct {
	NodeID          string    `json:"node_id"`
	VerifiedUnits   uint64    `json:"verified_units"`
	ServedUsUnits   uint64    `json:"served_us_units"`
	ServedByUsUnits uint64    `json:"served_by_us_units"`
	Balance         float64   `json:"balance"`
	DailyCredited   float64   `json:"daily_credited"`
	LastReceipts    []string  `json:"last_receipts"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// ApplyResult summarizes applying one verified receipt.
type ApplyResult struct {
	ReceiptID string  `json:"receipt_id"`
	Peer      string  `json:"peer"`
	Direction string  `json:"direction"` // peer_served_us | we_served_peer | self_served
	Units     uint64  `json:"units"`
	Weighted  float64 `json:"weighted"`
	Credited  float64 `json:"credited"`
	Balance   float64 `json:"balance"`
	Priority  float64 `json:"priority"`
}

// Ledger is the local pairwise reciprocity ledger. It persists metadata only
// at path (0600 file in a 0700 directory) and never stores prompts, answers,
// IPs, model usage history or raw receipt signatures.
type Ledger struct {
	mu        sync.Mutex
	path      string
	localNode string
	cfg       Config
	state     ledgerState
	own       []string // latest request keys of this PC, never saved
}

// maxOwnRequesters is far more requests than one PC has open at a time.
const maxOwnRequesters = 1024

// AddOwnRequester notes a request key that this PC made. Its own donor cannot
// tell such a request from another person's.
func (l *Ledger) AddOwnRequester(requesterID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.own) >= maxOwnRequesters {
		l.own = slices.Delete(l.own, 0, 1)
	}
	l.own = append(l.own, requesterID)
}

// IsOwnRequester reports whether this PC made the request key.
func (l *Ledger) IsOwnRequester(requesterID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.own, requesterID)
}

// OpenLedger loads or initializes the local ledger for localNodeID. An
// existing ledger bound to a different local node key is rejected so old
// credit cannot silently transfer across key rotation.
func OpenLedger(path, localNodeID string, cfg Config) (*Ledger, error) {
	if path == "" {
		return nil, errors.New("ledger path is required")
	}
	if _, err := identity.ParseNodeID(localNodeID); err != nil {
		return nil, fmt.Errorf("ledger local node: %w", err)
	}
	cfg, err := cfg.normalized()
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if dir != "." && dir != string(filepath.Separator) {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}
	l := &Ledger{
		path:      path,
		localNode: localNodeID,
		cfg:       cfg,
		state: ledgerState{
			Version:   ledgerVersion,
			LocalNode: localNodeID,
			Peers:     map[string]*peerRecord{},
		},
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	var st ledgerState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("ledger: read %s: %w", path, err)
	}
	if st.Version != ledgerVersion {
		return nil, fmt.Errorf("ledger: unsupported version %d", st.Version)
	}
	if st.LocalNode != localNodeID {
		return nil, ErrWrongLedgerNode
	}
	if st.Peers == nil {
		st.Peers = map[string]*peerRecord{}
	}
	for id, rec := range st.Peers {
		if rec == nil {
			return nil, errors.New("ledger: nil peer record")
		}
		if _, err := identity.ParseNodeID(id); err != nil {
			return nil, fmt.Errorf("ledger: bad peer node id: %w", err)
		}
		if rec.NodeID != "" && rec.NodeID != id {
			return nil, errors.New("ledger: peer node id mismatch")
		}
		rec.NodeID = id
		if rec.Balance < 0 || math.IsNaN(rec.Balance) || math.IsInf(rec.Balance, 0) ||
			rec.DayCredited < 0 || math.IsNaN(rec.DayCredited) || math.IsInf(rec.DayCredited, 0) {
			return nil, errors.New("ledger: invalid peer balance")
		}
		if len(rec.LastReceipts) > cfg.MaxReceiptsPerPeer {
			rec.LastReceipts = rec.LastReceipts[len(rec.LastReceipts)-cfg.MaxReceiptsPerPeer:]
		}
	}
	l.state = st
	return l, nil
}

func (l *Ledger) Path() string { return l.path }

func (l *Ledger) saveLocked() error {
	raw, err := json.MarshalIndent(l.state, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, l.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(l.path, 0o600)
}

func decayValue(value float64, elapsed, halfLife time.Duration) float64 {
	if value <= 0 {
		return 0
	}
	if elapsed <= 0 {
		return value
	}
	ratio := float64(elapsed) / float64(halfLife)
	// 0.5^ratio = exp(-ln2*ratio); avoid underflow surprises with math.Exp.
	return value * math.Exp(-math.Ln2*ratio)
}

func addUnits(a, b uint64) uint64 {
	if b > math.MaxUint64-a {
		return math.MaxUint64
	}
	return a + b
}

func clonePeer(rec *peerRecord) *peerRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	cp.LastReceipts = append([]string(nil), rec.LastReceipts...)
	return &cp
}

func (l *Ledger) decayedRecordLocked(rec *peerRecord, now time.Time) (float64, time.Time) {
	balance := decayValue(rec.Balance, now.Sub(rec.UpdatedAt), l.cfg.HalfLife)
	if balance > l.cfg.MaxPeerBalance {
		balance = l.cfg.MaxPeerBalance
	}
	if balance < 0 || math.IsNaN(balance) {
		balance = 0
	}
	return balance, rec.UpdatedAt
}

func (l *Ledger) containsReceipt(rec *peerRecord, id string) bool {
	for _, seen := range rec.LastReceipts {
		if seen == id {
			return true
		}
	}
	return false
}

func (l *Ledger) creditLocked(rec *peerRecord, weighted float64, day string) float64 {
	if rec.Day != day {
		rec.Day = day
		rec.DayCredited = 0
	}
	if rec.DayCredited < 0 || math.IsNaN(rec.DayCredited) {
		rec.DayCredited = 0
	}
	remainingDaily := l.cfg.DailyCreditCap - rec.DayCredited
	if remainingDaily <= 0 || weighted <= 0 {
		return 0
	}
	thresholdRemaining := l.cfg.DailyDiminishThreshold - rec.DayCredited
	if thresholdRemaining < 0 {
		thresholdRemaining = 0
	}
	full := weighted
	if full > thresholdRemaining {
		full = thresholdRemaining
	}
	rest := weighted - full
	offered := full + rest*l.cfg.DiminishFactor
	if offered > remainingDaily {
		offered = remainingDaily
	}
	peerRemaining := l.cfg.MaxPeerBalance - rec.Balance
	if peerRemaining < 0 {
		peerRemaining = 0
	}
	credited := offered
	if credited > peerRemaining {
		credited = peerRemaining
	}
	if credited < 0 || math.IsNaN(credited) {
		credited = 0
	}
	rec.Balance += credited
	rec.DayCredited += credited
	return credited
}

// Apply verifies a dual-signed receipt, enforces replay/time/party checks,
// updates decayed pairwise credit with daily/peer caps, and persists the
// bounded metadata ledger. Duplicate receipts return ErrDuplicateReceipt and
// earn zero. Outbound receipts (we served the peer) are recorded for
// reciprocity visibility but do not create local priority credit.
func (l *Ledger) Apply(sr SignedReceipt, now time.Time) (ApplyResult, error) {
	return l.apply(sr, now, "")
}

// ApplyAsRequester applies an inbound receipt where this node acted as the
// requester using an ephemeral conversation key. The caller must pass the
// conversation key id that signed the receipt; the persistent local node key
// stays out of receipts (SPEC §10.2/12 §1). Unlinkable conversation keys are
// not persisted beyond receipt metadata.
func (l *Ledger) ApplyAsRequester(sr SignedReceipt, requesterID string, now time.Time) (ApplyResult, error) {
	if _, err := identity.ParseNodeID(requesterID); err != nil {
		return ApplyResult{}, ErrNotParty
	}
	return l.apply(sr, now, requesterID)
}

func (l *Ledger) apply(sr SignedReceipt, now time.Time, explicitRequester string) (ApplyResult, error) {
	r, id, err := sr.Verify()
	if err != nil {
		return ApplyResult{}, err
	}
	now = now.UTC()
	end := time.UnixMilli(r.End).UTC()
	start := time.UnixMilli(r.Start).UTC()
	if start.After(now.Add(l.cfg.MaxClockSkew)) || end.After(now.Add(l.cfg.MaxClockSkew)) {
		return ApplyResult{}, ErrReceiptFuture
	}
	if now.Sub(end) > l.cfg.MaxReceiptAge {
		return ApplyResult{}, ErrReceiptExpired
	}
	var peer string
	var inbound bool
	if explicitRequester != "" {
		if r.Requester != explicitRequester || r.Requester == l.localNode || r.Donor == l.localNode {
			return ApplyResult{}, ErrNotParty
		}
		peer = r.Donor
		inbound = true
	} else {
		switch {
		case r.Donor == l.localNode && r.Requester == l.localNode:
			return ApplyResult{}, ErrNotParty
		case r.Requester == l.localNode:
			peer = r.Donor
			inbound = true // peer served us
		case r.Donor == l.localNode:
			peer = r.Requester
			inbound = false // we served peer
		default:
			return ApplyResult{}, ErrNotParty
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if r.Lease != "" && l.leaseVoidedLocked(r.Lease) {
		return ApplyResult{}, ErrReceiptVoided
	}
	existing, ok := l.state.Peers[peer]
	if !ok && len(l.state.Peers) >= l.cfg.MaxPeers {
		return ApplyResult{}, ErrLedgerFull
	}
	if ok && l.containsReceipt(existing, id) {
		return ApplyResult{}, ErrDuplicateReceipt
	}
	rec := clonePeer(existing)
	if rec == nil {
		rec = &peerRecord{NodeID: peer, UpdatedAt: now}
	}
	// Apply continuous decay before adding new credit.
	elapsed := now.Sub(rec.UpdatedAt)
	if elapsed > 0 {
		rec.Balance = decayValue(rec.Balance, elapsed, l.cfg.HalfLife)
	}
	rec.Balance = math.Min(rec.Balance, l.cfg.MaxPeerBalance)
	rec.UpdatedAt = now
	day := now.UTC().Format("2006-01-02")
	if rec.Day != day {
		rec.Day = day
		rec.DayCredited = 0
	}
	weighted := l.cfg.weightFor(r.Kind, r.Units)
	credited := 0.0
	direction := "we_served_peer"
	if inbound {
		direction = "peer_served_us"
		rec.ServedUsUnits = addUnits(rec.ServedUsUnits, r.Units)
		credited = l.creditLocked(rec, weighted, day)
	} else {
		rec.ServedByUsUnits = addUnits(rec.ServedByUsUnits, r.Units)
	}
	rec.VerifiedUnits = addUnits(rec.VerifiedUnits, r.Units)
	rec.LastReceipts = append(rec.LastReceipts, id)
	if len(rec.LastReceipts) > l.cfg.MaxReceiptsPerPeer {
		rec.LastReceipts = append([]string(nil), rec.LastReceipts[len(rec.LastReceipts)-l.cfg.MaxReceiptsPerPeer:]...)
	}
	l.state.Peers[peer] = rec
	if err := l.saveLocked(); err != nil {
		if existing != nil {
			l.state.Peers[peer] = existing
		} else {
			delete(l.state.Peers, peer)
		}
		return ApplyResult{}, err
	}
	return ApplyResult{
		ReceiptID: id,
		Peer:      peer,
		Direction: direction,
		Units:     r.Units,
		Weighted:  weighted,
		Credited:  credited,
		Balance:   rec.Balance,
		Priority:  rec.Balance,
	}, nil
}

// VoidLease records a denylisted/audit-voided lease id so future receipts
// carrying that lease are rejected; the bounded window persists with the
// metadata-only ledger (no prompts/content).
func (l *Ledger) VoidLease(lease string) error {
	if l == nil || !validSafeRef(lease) {
		return ErrInvalidLease
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.leaseVoidedLocked(lease) {
		return nil
	}
	old := append([]string(nil), l.state.VoidedLeases...)
	l.state.VoidedLeases = append(l.state.VoidedLeases, lease)
	if len(l.state.VoidedLeases) > maxVoidedLeases {
		l.state.VoidedLeases = l.state.VoidedLeases[len(l.state.VoidedLeases)-maxVoidedLeases:]
	}
	if err := l.saveLocked(); err != nil {
		l.state.VoidedLeases = old
		return err
	}
	return nil
}

func (l *Ledger) leaseVoidedLocked(lease string) bool {
	for _, v := range l.state.VoidedLeases {
		if v == lease {
			return true
		}
	}
	return false
}

// LeaseVoided reports whether lease was voided locally.
func (l *Ledger) LeaseVoided(lease string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.leaseVoidedLocked(lease)
}

// VoidedLeaseCount returns the number of lease ids in the bounded voided set.
func (l *Ledger) VoidedLeaseCount() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.state.VoidedLeases)
}

// Priority returns the decayed, capped priority credit earned by peerNodeID.
// Unknown peers return 0; callers must still grant fair-use access and treat
// this only as a queue/download accelerator.
func (l *Ledger) Priority(peerNodeID string, now time.Time) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.state.Peers[peerNodeID]
	if !ok {
		return 0
	}
	balance, _ := l.decayedRecordLocked(rec, now.UTC())
	return balance
}

// Peer returns a copy of one peer's current metadata stats with balance
// decayed to now. DailyCredited is zeroed if the stored day is not today.
func (l *Ledger) Peer(peerNodeID string, now time.Time) (PeerStats, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.state.Peers[peerNodeID]
	if !ok {
		return PeerStats{}, false
	}
	now = now.UTC()
	balance, _ := l.decayedRecordLocked(rec, now)
	daily := rec.DayCredited
	if rec.Day != now.Format("2006-01-02") {
		daily = 0
	}
	return PeerStats{
		NodeID:          rec.NodeID,
		VerifiedUnits:   rec.VerifiedUnits,
		ServedUsUnits:   rec.ServedUsUnits,
		ServedByUsUnits: rec.ServedByUsUnits,
		Balance:         balance,
		DailyCredited:   daily,
		LastReceipts:    append([]string(nil), rec.LastReceipts...),
		UpdatedAt:       rec.UpdatedAt,
	}, true
}

// Peers returns all peers sorted by node id, with balances decayed to now.
func (l *Ledger) Peers(now time.Time) []PeerStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	now = now.UTC()
	ids := make([]string, 0, len(l.state.Peers))
	for id := range l.state.Peers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]PeerStats, 0, len(ids))
	day := now.Format("2006-01-02")
	for _, id := range ids {
		rec := l.state.Peers[id]
		balance, _ := l.decayedRecordLocked(rec, now)
		daily := rec.DayCredited
		if rec.Day != day {
			daily = 0
		}
		out = append(out, PeerStats{
			NodeID:          rec.NodeID,
			VerifiedUnits:   rec.VerifiedUnits,
			ServedUsUnits:   rec.ServedUsUnits,
			ServedByUsUnits: rec.ServedByUsUnits,
			Balance:         balance,
			DailyCredited:   daily,
			LastReceipts:    append([]string(nil), rec.LastReceipts...),
			UpdatedAt:       rec.UpdatedAt,
		})
	}
	return out
}

// Reset deletes the local ledger file and clears in-memory reciprocity state
// without touching any local model files or other state.
func (l *Ledger) Reset() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.Remove(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l.state = ledgerState{
		Version:   ledgerVersion,
		LocalNode: l.localNode,
		Peers:     map[string]*peerRecord{},
	}
	return nil
}

// LocalNode returns the node id this ledger belongs to.
func (l *Ledger) LocalNode() string { return l.localNode }

// Helper for tests/callers deriving node ids from keys.
func nodeID(priv ed25519.PrivateKey) string {
	return identity.NodeID(priv.Public().(ed25519.PublicKey))
}
