package reciprocity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	PortableReceiptIssuePath         = "/v1/receipts/redeem"
	ReceiptRedeemDomain              = "quiltmesh/receipt-redeem/v0\x00"
	DefaultPortableMaxSpent          = 65536
	DefaultPortableDevices           = 4096
	MaxPortableDevices               = 65536
	MaxPortableSpent                 = 1 << 20
	MaxPortableRequestBytes          = (MaxReceiptBundleBytes/3+1)*4 + (8 << 10)
	DefaultPortableRequesterShare    = 0.5
	DefaultPortableTrackedRequesters = 64
	MaxPortableTrackedRequesters     = 256
)

// ReceiptRedeemRequest is the strict JSON submission to a portable receipt
// issuer: a signed receipt bundle authenticated by a device key. No prompt or
// content fields are accepted.
type ReceiptRedeemRequest struct {
	V         int    `json:"v"`
	Bundle    []byte `json:"bundle"`
	DeviceKey []byte `json:"device_key"`
	Signature []byte `json:"signature"`
}

// ReceiptRedeemResult is the metadata-only result of redeeming one bundle.
type ReceiptRedeemResult struct {
	ReceiptIDs   []string          `json:"receiptIds"`
	ReceiptCount int               `json:"receiptCount"`
	UnitsByKind  map[string]uint64 `json:"unitsByKind"`
	Weighted     float64           `json:"weighted"`
	Credited     float64           `json:"credited"`
	CapReached   bool              `json:"capReached"`
	// RequesterLimited is true when this bundle was (partly) limited by the
	// per-requester daily diversity cap rather than the device daily cap.
	RequesterLimited bool `json:"requesterLimited,omitempty"`
}

// PortableIssuerConfig configures a bounded local portable receipt issuer.
type PortableIssuerConfig struct {
	Now                    func() time.Time
	MaxReceiptAge          time.Duration
	MaxClockSkew           time.Duration
	MaxSpent               int
	MaxDevices             int
	DailyCreditCap         float64
	DailyDiminishThreshold float64
	DiminishFactor         float64
	// RequesterDailyCap bounds how much daily credit one requester key can
	// contribute per device/day (distinct-requester diversity heuristic).
	// Zero uses DefaultPortableRequesterShare of DailyCreditCap.
	RequesterDailyCap float64
	// MaxTrackedRequesters bounds the per-device/day privacy-preserving
	// requester-hash table; zero uses DefaultPortableTrackedRequesters.
	MaxTrackedRequesters int
	Weights              map[string]float64
	// StatePath optionally persists only receipt IDs/expiry and hashed device
	// keys/daily credit counters in a strict private 0600 JSON file across
	// restarts.
	StatePath string
	// AllowManifest optionally restricts manifests/tombstones accepted by this
	// issuer; nil accepts all structurally valid receipts.
	AllowManifest func(manifest string) bool
	// DenyLease optionally rejects voided/denylisted leases.
	DenyLease func(lease string) bool
	// AuthorizeReceipt optionally verifies spot-check/credit policy metadata.
	AuthorizeReceipt func(receipt Receipt) error
	// AuthorizeBundle optionally verifies bundle-level metadata such as
	// spot-check references. The issuer wrapper has no separate signature, so
	// deployments relying on spot-check references must authenticate them
	// against pinned auditor data here.
	AuthorizeBundle func(bundle ReceiptBundle) error
}

type portableDeviceState struct {
	day        string
	credited   float64
	requesters map[string]float64 // requester-key hash -> credited today
}

// PortableIssuer verifies portable receipt bundles, enforces receipt
// time/manifest/lease/policy checks and a bounded per-issuer spent-receipt set,
// and grants bounded decaying/daily-capped credit per device-key hash. It
// stores only receipt IDs and hashed device keys (bounded memory, optionally
// persisted as metadata-only 0600 JSON), never raw receipt bytes or prompt
// content.
type PortableIssuer struct {
	cfg       PortableIssuerConfig
	now       func() time.Time
	weights   map[string]float64
	statePath string
	mu        sync.Mutex
	spent     map[string]int64 // receipt id -> replay-expiry unix ms
	devices   map[string]*portableDeviceState
}

func portableWeights(overrides map[string]float64) (map[string]float64, error) {
	def := DefaultConfig()
	weights := map[string]float64{}
	for _, kind := range []string{KindSeedBytes, KindCacheBytes, KindGenSteps, KindStageSteps, KindSpotCheck} {
		w := def.Weights[kind]
		if overrides != nil {
			if v, ok := overrides[kind]; ok {
				w = v
			}
		}
		if w <= 0 || math.IsNaN(w) || math.IsInf(w, 0) {
			return nil, ErrInvalidBundleConfig
		}
		weights[kind] = w
	}
	return weights, nil
}

var ErrInvalidBundleConfig = errors.New("reciprocity: invalid portable issuer config")

// NewPortableIssuer validates config and returns a bounded issuer, optionally
// loading/persisting metadata-only 0600 state when StatePath is set.
func NewPortableIssuer(cfg PortableIssuerConfig) (*PortableIssuer, error) {
	def := DefaultConfig()
	if cfg.MaxReceiptAge <= 0 {
		cfg.MaxReceiptAge = def.MaxReceiptAge
	}
	if cfg.MaxReceiptAge > 365*24*time.Hour {
		return nil, ErrInvalidBundleConfig
	}
	if cfg.MaxClockSkew <= 0 {
		cfg.MaxClockSkew = def.MaxClockSkew
	}
	if cfg.MaxClockSkew > time.Hour {
		return nil, ErrInvalidBundleConfig
	}
	if cfg.MaxSpent == 0 {
		cfg.MaxSpent = DefaultPortableMaxSpent
	}
	if cfg.MaxSpent < 1 || cfg.MaxSpent > MaxPortableSpent {
		return nil, ErrInvalidBundleConfig
	}
	if cfg.MaxDevices == 0 {
		cfg.MaxDevices = DefaultPortableDevices
	}
	if cfg.MaxDevices < 1 || cfg.MaxDevices > MaxPortableDevices {
		return nil, ErrInvalidBundleConfig
	}
	if cfg.DailyCreditCap == 0 {
		cfg.DailyCreditCap = def.DailyCreditCap
	}
	if cfg.DailyDiminishThreshold == 0 {
		cfg.DailyDiminishThreshold = def.DailyDiminishThreshold
	}
	if cfg.DiminishFactor == 0 {
		cfg.DiminishFactor = def.DiminishFactor
	}
	if cfg.RequesterDailyCap == 0 {
		cfg.RequesterDailyCap = cfg.DailyCreditCap * DefaultPortableRequesterShare
	}
	if cfg.MaxTrackedRequesters == 0 {
		cfg.MaxTrackedRequesters = DefaultPortableTrackedRequesters
	}
	if cfg.DailyCreditCap < 0 || math.IsNaN(cfg.DailyCreditCap) || math.IsInf(cfg.DailyCreditCap, 0) ||
		cfg.DailyDiminishThreshold < 0 || cfg.DailyDiminishThreshold > cfg.DailyCreditCap ||
		cfg.DiminishFactor <= 0 || cfg.DiminishFactor > 1 || math.IsNaN(cfg.DiminishFactor) ||
		cfg.RequesterDailyCap < 0 || math.IsNaN(cfg.RequesterDailyCap) || math.IsInf(cfg.RequesterDailyCap, 0) ||
		cfg.MaxTrackedRequesters < 1 || cfg.MaxTrackedRequesters > MaxPortableTrackedRequesters {
		return nil, ErrInvalidBundleConfig
	}
	weights, err := portableWeights(cfg.Weights)
	if err != nil {
		return nil, err
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	p := &PortableIssuer{
		cfg: cfg, now: now, weights: weights,
		spent: map[string]int64{}, devices: map[string]*portableDeviceState{},
	}
	if cfg.StatePath != "" {
		if err := ensurePortableStateDir(cfg.StatePath); err != nil {
			return nil, ErrPortableState
		}
		p.statePath = cfg.StatePath
		if err := p.loadStateLocked(); err != nil {
			return nil, ErrPortableState
		}
	}
	return p, nil
}

func receiptRedeemMessage(bundle []byte) []byte {
	sum := sha256.Sum256(bundle)
	msg := make([]byte, 0, len(ReceiptRedeemDomain)+len(sum))
	msg = append(msg, ReceiptRedeemDomain...)
	msg = append(msg, sum[:]...)
	return msg
}

// SignReceiptBundleSubmission signs a bundle submission with a device key
// (device authentication is only on the issuer link, never in tokens or
// public metadata).
func SignReceiptBundleSubmission(devicePriv ed25519.PrivateKey, bundle []byte) ([]byte, error) {
	if len(devicePriv) != ed25519.PrivateKeySize || len(bundle) == 0 {
		return nil, ErrPortableSignature
	}
	return ed25519.Sign(devicePriv, receiptRedeemMessage(bundle)), nil
}

func (p *PortableIssuer) pruneSpentLocked(nowMs int64) {
	for id, exp := range p.spent {
		if exp <= nowMs {
			delete(p.spent, id)
		}
	}
}

func creditPortableLocked(cfg PortableIssuerConfig, st *portableDeviceState, weighted float64, day string, requesterRemaining float64, enforceRequester bool) (credited float64, capReached bool, requesterLimited bool) {
	if st.day != day {
		st.day = day
		st.credited = 0
		st.requesters = map[string]float64{}
	}
	if st.credited < 0 || math.IsNaN(st.credited) {
		st.credited = 0
	}
	remaining := cfg.DailyCreditCap - st.credited
	if remaining <= 0 || weighted <= 0 {
		return 0, remaining <= 0, enforceRequester && requesterRemaining <= 0
	}
	thresholdRemaining := cfg.DailyDiminishThreshold - st.credited
	if thresholdRemaining < 0 {
		thresholdRemaining = 0
	}
	full := weighted
	if full > thresholdRemaining {
		full = thresholdRemaining
	}
	offered := full + (weighted-full)*cfg.DiminishFactor
	if offered > remaining {
		offered = remaining
	}
	if enforceRequester {
		if requesterRemaining <= 0 {
			return 0, st.credited >= cfg.DailyCreditCap, true
		}
		if offered > requesterRemaining {
			offered = requesterRemaining
			requesterLimited = true
		}
	}
	if offered < 0 || math.IsNaN(offered) {
		offered = 0
	}
	st.credited += offered
	return offered, st.credited >= cfg.DailyCreditCap, requesterLimited
}

func portableRequesterHash(deviceHash [32]byte, day, requester string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("quiltmesh/portable-requester/v0\x00"))
	_, _ = h.Write(deviceHash[:])
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(day))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(requester))
	return hex.EncodeToString(h.Sum(nil))
}

func clonePortableDeviceState(st *portableDeviceState) portableDeviceState {
	if st == nil {
		return portableDeviceState{}
	}
	out := portableDeviceState{day: st.day, credited: st.credited}
	if st.requesters != nil {
		out.requesters = make(map[string]float64, len(st.requesters))
		for k, v := range st.requesters {
			out.requesters[k] = v
		}
	}
	return out
}

// Redeem validates a signed bundle submission and credits bounded portable
// work units. The entire bundle is accepted atomically or rejected with no
// state mutation. Replays return ErrBundleSpent.
func (p *PortableIssuer) Redeem(req ReceiptRedeemRequest) (ReceiptRedeemResult, error) {
	if p == nil {
		return ReceiptRedeemResult{}, ErrInvalidBundleConfig
	}
	if req.V != ReceiptBundleVersion || len(req.Bundle) == 0 || len(req.Bundle) > MaxReceiptBundleBytes ||
		len(req.DeviceKey) != ed25519.PublicKeySize || allZeroBytes(req.DeviceKey) ||
		len(req.Signature) != ed25519.SignatureSize {
		return ReceiptRedeemResult{}, ErrPortableRequest
	}
	if !ed25519.Verify(ed25519.PublicKey(req.DeviceKey), receiptRedeemMessage(req.Bundle), req.Signature) {
		return ReceiptRedeemResult{}, ErrPortableSignature
	}
	bundle, err := UnmarshalReceiptBundle(req.Bundle)
	if err != nil {
		return ReceiptRedeemResult{}, ErrInvalidBundle
	}
	if p.cfg.AuthorizeBundle != nil {
		if aerr := p.cfg.AuthorizeBundle(bundle); aerr != nil {
			return ReceiptRedeemResult{}, fmt.Errorf("%w: %w", ErrPortableRejected, aerr)
		}
	}
	nowFn := p.now
	now := nowFn().UTC()
	nowMs := now.UnixMilli()
	skewMs := p.cfg.MaxClockSkew.Milliseconds()
	maxAgeMs := p.cfg.MaxReceiptAge.Milliseconds()
	deviceHash := sha256.Sum256(req.DeviceKey)
	deviceID := hex.EncodeToString(deviceHash[:])
	day := now.Format("2006-01-02")
	ids := make([]string, 0, len(bundle.Receipts))
	unitsByKind := map[string]uint64{}
	requesterWeights := map[string]float64{}
	var weighted float64
	var maxEnd int64
	for _, sr := range bundle.Receipts {
		receipt, id, verr := sr.Verify()
		if verr != nil || id == "" {
			return ReceiptRedeemResult{}, ErrPortableRejected
		}
		if receipt.End > nowMs+skewMs || receipt.Start > nowMs+skewMs || nowMs-receipt.End > maxAgeMs {
			return ReceiptRedeemResult{}, ErrPortableExpired
		}
		if p.cfg.AllowManifest != nil && !p.cfg.AllowManifest(receipt.Manifest) {
			return ReceiptRedeemResult{}, ErrPortableManifest
		}
		if p.cfg.DenyLease != nil && receipt.Lease != "" && p.cfg.DenyLease(receipt.Lease) {
			return ReceiptRedeemResult{}, ErrReceiptVoided
		}
		if p.cfg.AuthorizeReceipt != nil {
			if aerr := p.cfg.AuthorizeReceipt(receipt); aerr != nil {
				return ReceiptRedeemResult{}, fmt.Errorf("%w: %w", ErrPortableRejected, aerr)
			}
		}
		w := p.weights[receipt.Kind]
		if w <= 0 || math.IsNaN(w) || math.IsInf(w, 0) {
			return ReceiptRedeemResult{}, ErrPortableRejected
		}
		receiptWeight := w * float64(receipt.Units)
		weighted += receiptWeight
		if math.IsInf(weighted, 0) || math.IsNaN(weighted) {
			return ReceiptRedeemResult{}, ErrPortableRejected
		}
		reqKey := portableRequesterHash(deviceHash, day, receipt.Requester)
		requesterWeights[reqKey] += receiptWeight
		if receipt.End > maxEnd {
			maxEnd = receipt.End
		}
		unitsByKind[receipt.Kind] += receipt.Units
		ids = append(ids, id)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pruneSpentLocked(nowMs)
	for _, id := range ids {
		if _, used := p.spent[id]; used {
			return ReceiptRedeemResult{}, ErrBundleSpent
		}
	}
	if len(p.spent)+len(ids) > p.cfg.MaxSpent {
		return ReceiptRedeemResult{}, ErrPortableSpentFull
	}
	for key, st := range p.devices {
		if st == nil || st.day != day {
			delete(p.devices, key)
		}
	}
	st := p.devices[deviceID]
	existedDevice := st != nil
	var prevDevice portableDeviceState
	if existedDevice {
		prevDevice = clonePortableDeviceState(st)
	} else {
		if len(p.devices) >= p.cfg.MaxDevices {
			return ReceiptRedeemResult{}, ErrPortableIssuerBusy
		}
		st = &portableDeviceState{day: day, requesters: map[string]float64{}}
		p.devices[deviceID] = st
	}
	if st.day != day {
		st.day = day
		st.credited = 0
		st.requesters = map[string]float64{}
	}
	if st.requesters == nil {
		st.requesters = map[string]float64{}
	}
	requesterKeys := make([]string, 0, len(requesterWeights))
	for key := range requesterWeights {
		requesterKeys = append(requesterKeys, key)
	}
	sort.Strings(requesterKeys)
	var credited float64
	var capReached, requesterLimited bool
	for _, key := range requesterKeys {
		reqCredited, tracked := st.requesters[key]
		if !tracked && len(st.requesters) < p.cfg.MaxTrackedRequesters {
			st.requesters[key] = 0
			reqCredited = 0
			tracked = true
		}
		remaining := p.cfg.RequesterDailyCap - reqCredited
		got, capHit, reqHit := creditPortableLocked(p.cfg, st, requesterWeights[key], day, remaining, tracked)
		credited += got
		capReached = capReached || capHit
		requesterLimited = requesterLimited || reqHit
		if tracked {
			st.requesters[key] = reqCredited + got
		}
	}
	// A receipt remains redeemable through End+MaxReceiptAge (even if its
	// End is slightly ahead of now within clock skew), so spent entries must
	// outlive that full window rather than just now+MaxReceiptAge.
	expiry := maxEnd + maxAgeMs + 1
	if expiry <= nowMs {
		expiry = nowMs + 1
	}
	for _, id := range ids {
		p.spent[id] = expiry
	}
	if err := p.saveStateLocked(); err != nil {
		for _, id := range ids {
			delete(p.spent, id)
		}
		if existedDevice {
			*st = prevDevice
		} else {
			delete(p.devices, deviceID)
		}
		return ReceiptRedeemResult{}, ErrPortableState
	}
	return ReceiptRedeemResult{
		ReceiptIDs: ids, ReceiptCount: len(ids), UnitsByKind: unitsByKind,
		Weighted: weighted, Credited: credited, CapReached: capReached,
		RequesterLimited: requesterLimited,
	}, nil
}

func allZeroBytes(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return len(b) > 0
}

func writePortableError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func portableErrorStatus(err error) int {
	switch {
	case errors.Is(err, ErrBundleSpent):
		return http.StatusConflict
	case errors.Is(err, ErrPortableManifest), errors.Is(err, ErrReceiptVoided), errors.Is(err, ErrPortableRejected), errors.Is(err, ErrPortableSignature):
		return http.StatusForbidden
	case errors.Is(err, ErrPortableExpired), errors.Is(err, ErrInvalidBundle), errors.Is(err, ErrPortableRequest):
		return http.StatusBadRequest
	case errors.Is(err, ErrPortableSpentFull), errors.Is(err, ErrPortableIssuerBusy):
		return http.StatusServiceUnavailable
	case errors.Is(err, ErrPortableState):
		return http.StatusInternalServerError
	default:
		return http.StatusBadRequest
	}
}

// Handler returns the TLS-only strict JSON redemption endpoint
// (POST /v1/receipts/redeem). Responses contain metadata-only receipt IDs and
// credit counts, never receipt bytes/prompt content or device keys.
func (p *PortableIssuer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+PortableReceiptIssuePath, func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			writePortableError(w, http.StatusUpgradeRequired, "TLS required")
			return
		}
		media, _, err := mime.ParseMediaType(strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))))
		if err != nil || media != "application/json" {
			writePortableError(w, http.StatusUnsupportedMediaType, "JSON required")
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, MaxPortableRequestBytes+1))
		if err != nil || len(raw) == 0 || len(raw) > MaxPortableRequestBytes {
			writePortableError(w, http.StatusBadRequest, "invalid request")
			return
		}
		var req ReceiptRedeemRequest
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writePortableError(w, http.StatusBadRequest, "invalid request")
			return
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			writePortableError(w, http.StatusBadRequest, "invalid request")
			return
		}
		res, err := p.Redeem(req)
		if err != nil {
			writePortableError(w, portableErrorStatus(err), "redemption rejected")
			return
		}
		body, err := json.Marshal(res)
		if err != nil {
			writePortableError(w, http.StatusInternalServerError, "redemption unavailable")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
	return mux
}

// SpentCount returns the number of unexpired receipt IDs in the spent set.
func (p *PortableIssuer) SpentCount() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pruneSpentLocked(p.now().UTC().UnixMilli())
	return len(p.spent)
}

// DeviceCount returns the number of device-key hashes retained for today's
// caps (metadata only).
func (p *PortableIssuer) DeviceCount() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	day := p.now().UTC().Format("2006-01-02")
	for key, st := range p.devices {
		if st == nil || st.day != day {
			delete(p.devices, key)
		}
	}
	return len(p.devices)
}
