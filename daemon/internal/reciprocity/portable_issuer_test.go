package reciprocity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type portableFixture struct {
	t          *testing.T
	now        time.Time
	manifest   string
	donor      ed25519.PrivateKey
	requester  ed25519.PrivateKey
	requester2 ed25519.PrivateKey
	device1    ed25519.PrivateKey
	device2    ed25519.PrivateKey
	device3    ed25519.PrivateKey
}

func newPortableFixture(t *testing.T) *portableFixture {
	t.Helper()
	return &portableFixture{
		t:          t,
		now:        time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC),
		manifest:   "man:" + strings.Repeat("c", 64),
		donor:      testKey(41),
		requester:  testKey(42),
		requester2: testKey(43),
		device1:    testKey(44),
		device2:    testKey(45),
		device3:    testKey(46),
	}
}

func (f *portableFixture) signedReceipt(kind string, requester ed25519.PrivateKey, units uint64, lease, nonce string, start, end time.Time) SignedReceipt {
	f.t.Helper()
	r := testReceipt(kind, f.manifest, nodeID(f.donor), nodeID(requester), units, start.UnixMilli(), end.UnixMilli(), nonce)
	if lease != "" {
		r.Lease = lease
	}
	sr, err := MakeSignedReceipt(r, f.donor, requester)
	if err != nil {
		f.t.Fatalf("sign receipt: %v", err)
	}
	return sr
}

func (f *portableFixture) receipt(units uint64, nonce string) SignedReceipt {
	f.t.Helper()
	return f.signedReceipt(KindSeedBytes, f.requester, units, "", nonce, f.now.Add(-time.Second), f.now)
}

func (f *portableFixture) submission(device ed25519.PrivateKey, receipts []SignedReceipt, spotChecks ...string) ReceiptRedeemRequest {
	f.t.Helper()
	raw, err := (ReceiptBundle{Version: ReceiptBundleVersion, Receipts: receipts, SpotChecks: spotChecks}).MarshalCBOR()
	if err != nil {
		f.t.Fatalf("marshal bundle: %v", err)
	}
	devicePub := device.Public().(ed25519.PublicKey)
	sig, err := SignReceiptBundleSubmission(device, raw)
	if err != nil {
		f.t.Fatalf("sign submission: %v", err)
	}
	return ReceiptRedeemRequest{V: ReceiptBundleVersion, Bundle: raw, DeviceKey: append([]byte(nil), devicePub...), Signature: sig}
}

func portableUnitConfig(now *time.Time, manifest string) PortableIssuerConfig {
	return PortableIssuerConfig{
		Now:                    func() time.Time { return *now },
		MaxReceiptAge:          24 * time.Hour,
		MaxClockSkew:           time.Minute,
		MaxSpent:               8,
		MaxDevices:             2,
		DailyCreditCap:         100,
		DailyDiminishThreshold: 50,
		DiminishFactor:         0.5,
		RequesterDailyCap:      1e12,
		Weights: map[string]float64{
			KindSeedBytes: 1, KindCacheBytes: 1, KindGenSteps: 1,
			KindStageSteps: 1, KindSpotCheck: 1,
		},
		AllowManifest: func(m string) bool { return m == manifest },
		DenyLease:     func(lease string) bool { return lease == "lease-voided" },
	}
}

func TestPortableIssuerRedeemCapsReplayAtomicityAndRotation(t *testing.T) {
	f := newPortableFixture(t)
	now := f.now
	cfg := portableUnitConfig(&now, f.manifest)
	cfg.AuthorizeReceipt = func(r Receipt) error {
		if r.Units == 999 {
			return errors.New("policy reject")
		}
		return nil
	}
	cfg.AuthorizeBundle = func(b ReceiptBundle) error {
		for _, ref := range b.SpotChecks {
			if !strings.HasPrefix(ref, "att:") {
				return errors.New("untrusted spot check")
			}
		}
		return nil
	}
	p, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	seed60 := f.receipt(60, "p1")
	cache40 := f.signedReceipt(KindCacheBytes, f.requester, 40, "", "p2", now.Add(-time.Second), now)
	req1 := f.submission(f.device1, []SignedReceipt{seed60, cache40}, "att:spot-1")
	res, err := p.Redeem(req1)
	if err != nil {
		t.Fatalf("redeem first bundle: %v", err)
	}
	if res.ReceiptCount != 2 || len(res.ReceiptIDs) != 2 || res.UnitsByKind[KindSeedBytes] != 60 ||
		res.UnitsByKind[KindCacheBytes] != 40 || !closeFloat(res.Weighted, 100) ||
		!closeFloat(res.Credited, 75) || res.CapReached {
		t.Fatalf("first redeem result = %+v", res)
	}
	if p.SpentCount() != 2 || p.DeviceCount() != 1 {
		t.Fatalf("after first redeem spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}
	// Exact replay fails without changing state.
	if _, err := p.Redeem(req1); !errors.Is(err, ErrBundleSpent) {
		t.Fatalf("replay error = %v", err)
	}
	if p.SpentCount() != 2 || p.DeviceCount() != 1 {
		t.Fatalf("replay mutated state spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}

	// Same device receives diminishing half credit above the threshold.
	gen10 := f.signedReceipt(KindGenSteps, f.requester, 10, "lease-gen-1", "p3", now.Add(-time.Second), now)
	res2, err := p.Redeem(f.submission(f.device1, []SignedReceipt{gen10}))
	if err != nil {
		t.Fatalf("second bundle: %v", err)
	}
	if !closeFloat(res2.Weighted, 10) || !closeFloat(res2.Credited, 5) || res2.CapReached {
		t.Fatalf("diminished result = %+v", res2)
	}
	if p.SpentCount() != 3 {
		t.Fatalf("spent after second bundle = %d", p.SpentCount())
	}

	// Overlapping bundle is atomic: the new receipt is not consumed or credited.
	newSeed := f.receipt(20, "p4")
	if _, err := p.Redeem(f.submission(f.device1, []SignedReceipt{gen10, newSeed})); !errors.Is(err, ErrBundleSpent) {
		t.Fatalf("overlap error = %v", err)
	}
	if p.SpentCount() != 3 || p.DeviceCount() != 1 {
		t.Fatalf("overlap mutated state spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}

	// Voided lease, manifest policy, per-receipt policy and bundle policy all
	// reject before any state mutation.
	voided := f.signedReceipt(KindGenSteps, f.requester, 5, "lease-voided", "p5", now.Add(-time.Second), now)
	if _, err := p.Redeem(f.submission(f.device1, []SignedReceipt{newSeed, voided})); !errors.Is(err, ErrReceiptVoided) {
		t.Fatalf("voided lease error = %v", err)
	}
	otherManifest := testReceipt(KindSeedBytes, "man:"+strings.Repeat("d", 64), nodeID(f.donor), nodeID(f.requester), 5, now.Add(-time.Second).UnixMilli(), now.UnixMilli(), "p6")
	otherSR, err := MakeSignedReceipt(otherManifest, f.donor, f.requester)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Redeem(f.submission(f.device1, []SignedReceipt{otherSR})); !errors.Is(err, ErrPortableManifest) {
		t.Fatalf("manifest policy error = %v", err)
	}
	policyBad := f.receipt(999, "p7")
	if _, err := p.Redeem(f.submission(f.device1, []SignedReceipt{policyBad})); !errors.Is(err, ErrPortableRejected) {
		t.Fatalf("receipt policy error = %v", err)
	}
	if _, err := p.Redeem(f.submission(f.device1, []SignedReceipt{newSeed}, "bad:spot")); !errors.Is(err, ErrPortableRejected) {
		t.Fatalf("bundle policy error = %v", err)
	}
	if p.SpentCount() != 3 || p.DeviceCount() != 1 {
		t.Fatalf("rejected policy mutated state spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}
	// The new receipt from the rejected bundles was never consumed; a clean
	// bundle with it now succeeds and reaches the daily cap after diminishing.
	res3, err := p.Redeem(f.submission(f.device1, []SignedReceipt{newSeed}, "att:spot-2"))
	if err != nil {
		t.Fatalf("clean bundle after rejects: %v", err)
	}
	if !closeFloat(res3.Credited, 10) || res3.CapReached { // 80 used, above threshold: 20 * 0.5 = 10
		t.Fatalf("third result = %+v", res3)
	}
	capOut := f.receipt(20, "p8")
	res4, err := p.Redeem(f.submission(f.device1, []SignedReceipt{capOut}))
	if err != nil || !closeFloat(res4.Credited, 10) || !res4.CapReached { // 90 used, remaining 10 cap
		t.Fatalf("cap-hitting result=%+v err=%v", res4, err)
	}
	overCap := f.receipt(10, "p8b")
	res5, err := p.Redeem(f.submission(f.device1, []SignedReceipt{overCap}))
	if err != nil || !closeFloat(res5.Credited, 0) || !res5.CapReached {
		t.Fatalf("cap-exhausted result=%+v err=%v", res5, err)
	}

	// A second device gets an independent daily cap but shares the global
	// spent set; a third device hits MaxDevices atomically.
	dev2Receipt := f.receipt(100, "p9")
	resDev2, err := p.Redeem(f.submission(f.device2, []SignedReceipt{dev2Receipt}))
	if err != nil || !closeFloat(resDev2.Credited, 75) || p.DeviceCount() != 2 {
		t.Fatalf("device2 result=%+v err=%v devices=%d", resDev2, err, p.DeviceCount())
	}
	spentBeforeBusy := p.SpentCount()
	dev3Receipt := f.receipt(10, "p10")
	if _, err := p.Redeem(f.submission(f.device3, []SignedReceipt{dev3Receipt})); !errors.Is(err, ErrPortableIssuerBusy) {
		t.Fatalf("device limit error = %v", err)
	}
	if p.SpentCount() != spentBeforeBusy || p.DeviceCount() != 2 {
		t.Fatalf("device-limit rejection mutated state spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}

	// On the next UTC day (and after the receipt replay window), device entries
	// and spent IDs are pruned, allowing the rotated device key to redeem.
	f.now = f.now.Add(25 * time.Hour)
	now = f.now
	fresh := f.receipt(10, "p11")
	resFresh, err := p.Redeem(f.submission(f.device3, []SignedReceipt{fresh}))
	if err != nil {
		t.Fatalf("fresh-day redeem: %v", err)
	}
	if !closeFloat(resFresh.Credited, 10) || p.DeviceCount() != 1 || p.SpentCount() != 1 {
		t.Fatalf("fresh-day result=%+v devices=%d spent=%d", resFresh, p.DeviceCount(), p.SpentCount())
	}
}

func TestPortableIssuerSpentWindowCoversFutureEndAndBounds(t *testing.T) {
	f := newPortableFixture(t)
	now := f.now
	cfg := portableUnitConfig(&now, f.manifest)
	cfg.MaxReceiptAge = time.Hour
	cfg.MaxClockSkew = 5 * time.Minute
	p, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	end := now.Add(30 * time.Second) // within allowed clock skew
	sr := f.signedReceipt(KindSeedBytes, f.requester, 10, "", "future-end", now.Add(-time.Second), end)
	req := f.submission(f.device1, []SignedReceipt{sr})
	if _, err := p.Redeem(req); err != nil {
		t.Fatalf("redeem future-end receipt: %v", err)
	}
	if p.SpentCount() != 1 {
		t.Fatalf("spent = %d", p.SpentCount())
	}
	// now+MaxReceiptAge is past the old buggy now-based expiry, but before
	// End+MaxReceiptAge; replay must still be refused as spent.
	now = f.now.Add(time.Hour + 10*time.Second)
	if _, err := p.Redeem(req); !errors.Is(err, ErrBundleSpent) {
		t.Fatalf("future-end replay error = %v", err)
	}
	// Once End+MaxReceiptAge passes the receipt is expired and the spent entry
	// is eligible for pruning.
	now = end.Add(time.Hour + time.Millisecond)
	if _, err := p.Redeem(req); !errors.Is(err, ErrPortableExpired) {
		t.Fatalf("expired replay error = %v", err)
	}
	if p.SpentCount() != 0 {
		t.Fatalf("pruned spent count = %d", p.SpentCount())
	}
	// Start in the future beyond skew and End older than MaxReceiptAge reject.
	future := f.signedReceipt(KindSeedBytes, f.requester, 1, "", "future", now.Add(6*time.Minute), now.Add(7*time.Minute))
	if _, err := p.Redeem(f.submission(f.device2, []SignedReceipt{future})); !errors.Is(err, ErrPortableExpired) {
		t.Fatalf("future start error = %v", err)
	}
	futureEnd := f.signedReceipt(KindSeedBytes, f.requester, 1, "", "future-end2", now.Add(-time.Second), now.Add(6*time.Minute))
	if _, err := p.Redeem(f.submission(f.device2, []SignedReceipt{futureEnd})); !errors.Is(err, ErrPortableExpired) {
		t.Fatalf("future end error = %v", err)
	}
	old := f.signedReceipt(KindSeedBytes, f.requester, 1, "", "old", now.Add(-2*time.Hour), now.Add(-time.Hour-time.Millisecond))
	if _, err := p.Redeem(f.submission(f.device2, []SignedReceipt{old})); !errors.Is(err, ErrPortableExpired) {
		t.Fatalf("old receipt error = %v", err)
	}
	if p.SpentCount() != 0 || p.DeviceCount() != 1 {
		t.Fatalf("rejected windows mutated state spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}
}

func TestPortableIssuerConfigValidationAndLimits(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	badConfigs := []PortableIssuerConfig{
		{MaxReceiptAge: 366 * 24 * time.Hour},
		{MaxClockSkew: 2 * time.Hour},
		{MaxSpent: -1},
		{MaxSpent: MaxPortableSpent + 1},
		{MaxDevices: -1},
		{MaxDevices: MaxPortableDevices + 1},
		{DailyCreditCap: -1},
		{DailyCreditCap: math.NaN()},
		{DailyDiminishThreshold: 200, DailyCreditCap: 100},
		{DiminishFactor: -0.1},
		{DiminishFactor: 1.1},
		{DiminishFactor: math.Inf(1)},
		{RequesterDailyCap: -1},
		{RequesterDailyCap: math.NaN()},
		{RequesterDailyCap: math.Inf(1)},
		{MaxTrackedRequesters: -1},
		{MaxTrackedRequesters: MaxPortableTrackedRequesters + 1},
		{Weights: map[string]float64{KindSeedBytes: 0}},
		{Weights: map[string]float64{KindGenSteps: -1}},
		{Weights: map[string]float64{KindStageSteps: math.NaN()}},
	}
	for i, cfg := range badConfigs {
		if _, err := NewPortableIssuer(cfg); !errors.Is(err, ErrInvalidBundleConfig) {
			t.Fatalf("config %d error = %v", i, err)
		}
	}
	var nilIssuer *PortableIssuer
	if _, err := nilIssuer.Redeem(ReceiptRedeemRequest{}); !errors.Is(err, ErrInvalidBundleConfig) {
		t.Fatalf("nil issuer error = %v", err)
	}
	if nilIssuer.SpentCount() != 0 || nilIssuer.DeviceCount() != 0 {
		t.Fatal("nil issuer counts must be zero")
	}

	f := newPortableFixture(t)
	clock := now
	cfg := portableUnitConfig(&clock, f.manifest)
	cfg.MaxSpent = 1
	cfg.MaxDevices = 1
	p, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := f.receipt(1, "limit-1"), f.receipt(1, "limit-2")
	// Atomically reject a bundle that would overflow the spent set.
	if _, err := p.Redeem(f.submission(f.device1, []SignedReceipt{r1, r2})); !errors.Is(err, ErrPortableSpentFull) {
		t.Fatalf("spent overflow error = %v", err)
	}
	if p.SpentCount() != 0 || p.DeviceCount() != 0 {
		t.Fatalf("spent overflow mutated state spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}
	if _, err := p.Redeem(f.submission(f.device1, []SignedReceipt{r1})); err != nil {
		t.Fatalf("single redeem: %v", err)
	}
	if p.SpentCount() != 1 || p.DeviceCount() != 1 {
		t.Fatalf("after single redeem spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}
	// Spent set full rejects even a fresh receipt before touching device state.
	if _, err := p.Redeem(f.submission(f.device2, []SignedReceipt{r2})); !errors.Is(err, ErrPortableSpentFull) {
		t.Fatalf("spent full error = %v", err)
	}
	if p.SpentCount() != 1 || p.DeviceCount() != 1 {
		t.Fatalf("spent full mutated state spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}
}

func encodeRedeemReq(t *testing.T, req ReceiptRedeemRequest) []byte {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestPortableIssuerHandlerTLSStrictJSONAndMetadataOnly(t *testing.T) {
	f := newPortableFixture(t)
	now := f.now
	cfg := portableUnitConfig(&now, f.manifest)
	cfg.MaxSpent = 4
	cfg.MaxDevices = 4
	p, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	receipt := f.receipt(40, "http-1")
	canary := "QM-PORTABLE-ISSUER-CANARY-PROMPT-77c3"
	_ = canary // receipt hashes contain only derived digests; ensure raw prompt never appears
	req := f.submission(f.device1, []SignedReceipt{receipt}, "att:spot-http")
	reqBody := encodeRedeemReq(t, req)

	// Plain HTTP is refused with TLS required before reading credentials/body.
	plain := httptest.NewServer(p.Handler())
	defer plain.Close()
	resp, err := plain.Client().Post(plain.URL+PortableReceiptIssuePath, "application/json", bytes.NewReader(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("plain HTTP status = %d body=%s", resp.StatusCode, body)
	}

	tlsSrv := httptest.NewTLSServer(p.Handler())
	defer tlsSrv.Close()
	client := tlsSrv.Client()
	client.Timeout = 10 * time.Second
	do := func(method, contentType string, raw []byte) (*http.Response, []byte) {
		t.Helper()
		httpReq, err := http.NewRequest(method, tlsSrv.URL+PortableReceiptIssuePath, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if contentType != "" {
			httpReq.Header.Set("Content-Type", contentType)
		}
		resp, err := client.Do(httpReq)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, b
	}

	// Strict request-shape failures.
	if resp, b := do(http.MethodGet, "", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d body=%s", resp.StatusCode, b)
	}
	if resp, b := do(http.MethodPost, "text/plain", reqBody); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content-type status = %d body=%s", resp.StatusCode, b)
	}
	if resp, b := do(http.MethodPost, "application/json", []byte("{}")); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty structure status = %d body=%s", resp.StatusCode, b)
	}
	if resp, b := do(http.MethodPost, "application/json", []byte("{bad")); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad JSON status = %d body=%s", resp.StatusCode, b)
	}
	unknown := append(append([]byte(nil), reqBody[:len(reqBody)-1]...), []byte(`,"prompt":"canary"}`)...)
	if resp, b := do(http.MethodPost, "application/json", unknown); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d body=%s", resp.StatusCode, b)
	}
	trailing := append(append([]byte(nil), reqBody...), []byte(" {}")...)
	if resp, b := do(http.MethodPost, "application/json", trailing); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("trailing JSON status = %d body=%s", resp.StatusCode, b)
	}
	oversized := bytes.Repeat([]byte(" "), MaxPortableRequestBytes+1)
	if resp, b := do(http.MethodPost, "application/json", oversized); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized body status = %d body=%s", resp.StatusCode, b)
	}
	// Invalid device signature fails before bundle decode.
	badSig := req
	badSig.Signature = append([]byte(nil), req.Signature...)
	badSig.Signature[0] ^= 1
	if resp, b := do(http.MethodPost, "application/json", encodeRedeemReq(t, badSig)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad signature status = %d body=%s", resp.StatusCode, b)
	}
	if p.SpentCount() != 0 || p.DeviceCount() != 0 {
		t.Fatalf("rejected requests mutated state spent=%d devices=%d", p.SpentCount(), p.DeviceCount())
	}

	// Valid redemption returns metadata only, with no bundle/device/signature.
	resp, body = do(http.MethodPost, "application/json", reqBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("redeem status = %d body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("security headers = %+v", resp.Header)
	}
	var result ReceiptRedeemResult
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode redeem result: %v body=%s", err, body)
	}
	if result.ReceiptCount != 1 || len(result.ReceiptIDs) != 1 || result.UnitsByKind[KindSeedBytes] != 40 ||
		!closeFloat(result.Weighted, 40) || !closeFloat(result.Credited, 40) {
		t.Fatalf("redeem result = %+v", result)
	}
	bundleB64 := base64.StdEncoding.EncodeToString(req.Bundle)
	deviceB64 := base64.StdEncoding.EncodeToString(req.DeviceKey)
	sigB64 := base64.StdEncoding.EncodeToString(req.Signature)
	for _, forbidden := range []string{canary, bundleB64, deviceB64, sigB64, "bundle", "device_key", "signature"} {
		if strings.Contains(string(body), forbidden) {
			t.Fatalf("redeem response leaked %q: %s", forbidden, body)
		}
	}

	// Replay maps to 409 conflict with a generic content-free body.
	resp, body = do(http.MethodPost, "application/json", reqBody)
	if resp.StatusCode != http.StatusConflict || strings.Contains(string(body), result.ReceiptIDs[0]) {
		t.Fatalf("replay status=%d body=%s", resp.StatusCode, body)
	}
	// A fresh request after the spent set is full maps to 503, and manifest /
	// lease / expiry policy failures map to 403/403/400.
	if p.SpentCount() != 1 {
		t.Fatalf("spent count = %d", p.SpentCount())
	}
	// Expired: 400.
	expiredReceipt := f.signedReceipt(KindSeedBytes, f.requester, 1, "", "http-expired", f.now.Add(-48*time.Hour), f.now.Add(-47*time.Hour))
	if resp, b := do(http.MethodPost, "application/json", encodeRedeemReq(t, f.submission(f.device2, []SignedReceipt{expiredReceipt}))); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expired status = %d body=%s", resp.StatusCode, b)
	}
	// Voided lease: 403.
	voidedReceipt := f.signedReceipt(KindGenSteps, f.requester, 1, "lease-voided", "http-void", now.Add(-time.Second), now)
	if resp, b := do(http.MethodPost, "application/json", encodeRedeemReq(t, f.submission(f.device2, []SignedReceipt{voidedReceipt}))); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("voided status = %d body=%s", resp.StatusCode, b)
	}
	// Manifest policy: 403.
	otherManifest := testReceipt(KindSeedBytes, "man:"+strings.Repeat("e", 64), nodeID(f.donor), nodeID(f.requester), 1, now.Add(-time.Second).UnixMilli(), now.UnixMilli(), "http-man")
	otherSR, err := MakeSignedReceipt(otherManifest, f.donor, f.requester)
	if err != nil {
		t.Fatal(err)
	}
	if resp, b := do(http.MethodPost, "application/json", encodeRedeemReq(t, f.submission(f.device2, []SignedReceipt{otherSR}))); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("manifest status = %d body=%s", resp.StatusCode, b)
	}
	// Fill the spent set (limit 4) then verify 503 for a fresh single receipt.
	for i := 0; i < 3; i++ {
		sr := f.receipt(1, "http-fill-"+string(rune('a'+i)))
		resp, b := do(http.MethodPost, "application/json", encodeRedeemReq(t, f.submission(f.device2, []SignedReceipt{sr})))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("fill %d status=%d body=%s", i, resp.StatusCode, b)
		}
	}
	if p.SpentCount() != 4 {
		t.Fatalf("spent before full = %d", p.SpentCount())
	}
	fullReq := f.receipt(1, "http-full")
	if resp, b := do(http.MethodPost, "application/json", encodeRedeemReq(t, f.submission(f.device3, []SignedReceipt{fullReq}))); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("spent full status = %d body=%s", resp.StatusCode, b)
	}
}

func TestPortableIssuerConcurrentReplayAndDailyCap(t *testing.T) {
	f := newPortableFixture(t)
	now := f.now
	cfg := portableUnitConfig(&now, f.manifest)
	cfg.MaxSpent = 32
	cfg.MaxDevices = 8
	cfg.DailyCreditCap = 50
	cfg.DailyDiminishThreshold = 50
	cfg.DiminishFactor = 0.5
	cfg.AuthorizeBundle = nil
	p, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Concurrent duplicate redemption: exactly one winner.
	sr := f.receipt(10, "concurrent-replay")
	req := f.submission(f.device1, []SignedReceipt{sr})
	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := p.Redeem(req)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	success := 0
	spentErr := 0
	for err := range errs {
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrBundleSpent):
			spentErr++
		default:
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if success != 1 || spentErr != workers-1 || p.SpentCount() != 1 || p.DeviceCount() != 1 {
		t.Fatalf("concurrent replay success=%d spentErr=%d spent=%d devices=%d", success, spentErr, p.SpentCount(), p.DeviceCount())
	}

	// Concurrent distinct receipts on one device obey the daily cap exactly.
	const receipts = 12
	start2 := make(chan struct{})
	credited := make(chan float64, receipts)
	for i := 0; i < receipts; i++ {
		i := i
		nsr := f.receipt(10, "concurrent-cap-"+string(rune('a'+i)))
		nreq := f.submission(f.device2, []SignedReceipt{nsr})
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start2
			res, err := p.Redeem(nreq)
			if err != nil {
				t.Errorf("concurrent cap redeem: %v", err)
				credited <- 0
				return
			}
			credited <- res.Credited
		}()
	}
	close(start2)
	wg.Wait()
	close(credited)
	total := 0.0
	for c := range credited {
		total += c
	}
	if !closeFloat(total, 50) || p.SpentCount() != 1+receipts || p.DeviceCount() != 2 {
		t.Fatalf("concurrent daily cap total=%v spent=%d devices=%d", total, p.SpentCount(), p.DeviceCount())
	}
}

func TestPortableIssuerPersistentStateRestartTamperAndRollback(t *testing.T) {
	f := newPortableFixture(t)
	now := f.now
	root := t.TempDir()
	statePath := filepath.Join(root, "portable", "state.json")
	cfg := portableUnitConfig(&now, f.manifest)
	cfg.StatePath = statePath
	p1, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req1 := f.submission(f.device1, []SignedReceipt{f.receipt(40, "persist-1")})
	res1, err := p1.Redeem(req1)
	if err != nil || !closeFloat(res1.Credited, 40) {
		t.Fatalf("persistent redeem 1 = %+v err=%v", res1, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(statePath)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("portable state file mode = %v err=%v", info, err)
		}
		dirInfo, err := os.Stat(filepath.Dir(statePath))
		if err != nil || dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("portable state dir mode = %v err=%v", dirInfo, err)
		}
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	devicePub := f.device1.Public().(ed25519.PublicKey)
	if strings.Contains(string(raw), string(devicePub)) || strings.Contains(string(raw), base64.StdEncoding.EncodeToString(devicePub)) {
		t.Fatalf("portable issuer state leaked raw device key: %s", raw)
	}
	if !strings.Contains(string(raw), "rcpt:") {
		t.Fatalf("portable issuer state missing receipt metadata: %s", raw)
	}
	// Restart refuses replay and preserves the diminished daily credit total.
	p2, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatalf("restart portable issuer: %v", err)
	}
	if _, err := p2.Redeem(req1); !errors.Is(err, ErrBundleSpent) {
		t.Fatalf("persisted replay error = %v", err)
	}
	req2 := f.submission(f.device1, []SignedReceipt{f.receipt(20, "persist-2")})
	res2, err := p2.Redeem(req2)
	if err != nil || !closeFloat(res2.Credited, 15) {
		t.Fatalf("persistent diminishing redeem = %+v err=%v", res2, err)
	}
	if p2.SpentCount() != 2 || p2.DeviceCount() != 1 {
		t.Fatalf("portable persisted counts spent=%d devices=%d", p2.SpentCount(), p2.DeviceCount())
	}
	// The next UTC day drops persisted daily device counters and expired spent
	// IDs, allowing a fresh daily cap.
	f.now = f.now.Add(25 * time.Hour)
	now = f.now
	p3, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatalf("next-day portable issuer: %v", err)
	}
	if p3.SpentCount() != 0 || p3.DeviceCount() != 0 {
		t.Fatalf("next-day loaded state spent=%d devices=%d", p3.SpentCount(), p3.DeviceCount())
	}
	req3 := f.submission(f.device2, []SignedReceipt{f.receipt(40, "persist-3")})
	res3, err := p3.Redeem(req3)
	if err != nil || !closeFloat(res3.Credited, 40) {
		t.Fatalf("next-day redeem = %+v err=%v", res3, err)
	}
	// Malformed, unknown-field and insecure state files fail closed.
	for name, mutate := range map[string]func() error{
		"bad json": func() error { return os.WriteFile(statePath, []byte("{bad"), 0o600) },
		"unknown": func() error {
			return os.WriteFile(statePath, []byte(`{"v":0,"spent":[],"devices":[],"prompt":"x"}`), 0o600)
		},
		"mode": func() error {
			if runtime.GOOS == "windows" {
				return os.WriteFile(statePath, []byte(`{"v":0,"spent":[],"devices":[],"prompt":"x"}`), 0o600)
			}
			return os.Chmod(statePath, 0o644)
		},
	} {
		backup, _ := os.ReadFile(statePath)
		_ = os.Chmod(statePath, 0o600)
		if err := mutate(); err != nil {
			t.Fatal(err)
		}
		if _, err := NewPortableIssuer(cfg); !errors.Is(err, ErrPortableState) {
			t.Fatalf("%s portable state error = %v", name, err)
		}
		_ = os.WriteFile(statePath, backup, 0o600)
		_ = os.Chmod(statePath, 0o600)
	}
	// Failed persistence rolls back spent/device mutations atomically.
	rollbackPath := filepath.Join(root, "rollback", "state.json")
	cfg2 := portableUnitConfig(&now, f.manifest)
	cfg2.StatePath = rollbackPath
	p4, err := NewPortableIssuer(cfg2)
	if err != nil {
		t.Fatal(err)
	}
	req4 := f.submission(f.device3, []SignedReceipt{f.receipt(10, "persist-4")})
	if err := os.Remove(rollbackPath); err == nil {
		// No state file exists before first successful redemption.
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	// Create a state file via a successful redemption, then break the path.
	if _, err := p4.Redeem(f.submission(f.device3, []SignedReceipt{f.receipt(10, "persist-seed")})); err != nil {
		t.Fatalf("seed redeem: %v", err)
	}
	if _, err := p4.Redeem(req4); err != nil {
		t.Fatalf("redeem before save failure: %v", err)
	}
	if err := os.Remove(rollbackPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(rollbackPath, 0o700); err != nil {
		t.Fatal(err)
	}
	req5 := f.submission(f.device3, []SignedReceipt{f.receipt(20, "persist-5")})
	if _, err := p4.Redeem(req5); !errors.Is(err, ErrPortableState) {
		t.Fatalf("portable save failure error = %v", err)
	}
	if err := os.Remove(rollbackPath); err != nil {
		t.Fatal(err)
	}
	res5, err := p4.Redeem(req5)
	if err != nil {
		t.Fatalf("redeem after restored state path: %v", err)
	}
	if !closeFloat(res5.Credited, 20) {
		t.Fatalf("rollback credited = %v want 20", res5.Credited)
	}
	if _, err := p4.Redeem(req5); !errors.Is(err, ErrBundleSpent) {
		t.Fatalf("replay after restored path error = %v", err)
	}
}

func TestPortableIssuerRequesterDiversityLimitsAndPersistence(t *testing.T) {
	f := newPortableFixture(t)
	now := f.now
	root := t.TempDir()
	statePath := filepath.Join(root, "diversity", "state.json")
	cfg := portableUnitConfig(&now, f.manifest)
	cfg.StatePath = statePath
	cfg.DailyCreditCap = 100
	cfg.DailyDiminishThreshold = 100
	cfg.DiminishFactor = 1
	cfg.RequesterDailyCap = 40
	cfg.MaxTrackedRequesters = 3
	p, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := f.requester, f.requester2
	r3, r4 := testKey(47), testKey(48)
	redeem := func(requester ed25519.PrivateKey, units uint64, nonce string) ReceiptRedeemResult {
		t.Helper()
		sr := f.signedReceipt(KindSeedBytes, requester, units, "", nonce, now.Add(-time.Second), now)
		res, err := p.Redeem(f.submission(f.device1, []SignedReceipt{sr}))
		if err != nil {
			t.Fatalf("redeem %s: %v", nonce, err)
		}
		return res
	}
	if res := redeem(r1, 30, "div-1"); !closeFloat(res.Credited, 30) || res.RequesterLimited || res.CapReached {
		t.Fatalf("r1 first = %+v", res)
	}
	if res := redeem(r1, 20, "div-2"); !closeFloat(res.Credited, 10) || !res.RequesterLimited || res.CapReached {
		t.Fatalf("r1 capped = %+v", res)
	}
	if res := redeem(r1, 10, "div-3"); !closeFloat(res.Credited, 0) || !res.RequesterLimited || res.CapReached {
		t.Fatalf("r1 exhausted = %+v", res)
	}
	if res := redeem(r2, 30, "div-4"); !closeFloat(res.Credited, 30) || res.RequesterLimited || res.CapReached {
		t.Fatalf("r2 = %+v", res)
	}
	if res := redeem(r3, 10, "div-5"); !closeFloat(res.Credited, 10) || res.RequesterLimited || res.CapReached {
		t.Fatalf("r3 = %+v", res)
	}
	// The tracker table is bounded at 3; a fourth distinct requester is not
	// tracked (best-effort heuristic, never blocks honest diversity) and can
	// still consume remaining device daily cap.
	if res := redeem(r4, 10, "div-6"); !closeFloat(res.Credited, 10) || res.RequesterLimited || res.CapReached {
		t.Fatalf("r4 untracked = %+v", res)
	}
	if res := redeem(r4, 10, "div-7"); !closeFloat(res.Credited, 10) || res.RequesterLimited || !res.CapReached {
		t.Fatalf("r4 device cap = %+v", res)
	}
	devHash := sha256.Sum256(f.device1.Public().(ed25519.PublicKey))
	devID := hex.EncodeToString(devHash[:])
	st := p.devices[devID]
	if st == nil || len(st.requesters) != 3 || !closeFloat(st.credited, 100) {
		t.Fatalf("device state = %+v", st)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, rawID := range []string{nodeID(r1), nodeID(r2), nodeID(r3), nodeID(r4)} {
		if strings.Contains(string(raw), rawID) {
			t.Fatalf("portable requester state leaked raw requester id %q", rawID)
		}
	}
	if strings.Contains(string(raw), string(r1.Public().(ed25519.PublicKey))) {
		t.Fatal("portable requester state leaked raw requester key bytes")
	}
	// Requester caps persist across restart; a fresh device gets its own caps.
	p2, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatalf("restart diversity issuer: %v", err)
	}
	p = p2
	res := redeem(r1, 5, "div-8")
	if !closeFloat(res.Credited, 0) || !res.RequesterLimited {
		t.Fatalf("persisted requester cap = %+v", res)
	}
	// Next UTC day rotates per-requester and device daily caps.
	f.now = f.now.Add(25 * time.Hour)
	now = f.now
	p3, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatalf("next-day issuer: %v", err)
	}
	p = p3
	sr := f.signedReceipt(KindSeedBytes, r1, 30, "", "div-nextday", now.Add(-time.Second), now)
	res, err = p.Redeem(f.submission(f.device1, []SignedReceipt{sr}))
	if err != nil || !closeFloat(res.Credited, 30) || res.RequesterLimited {
		t.Fatalf("next-day requester diversity = %+v err=%v", res, err)
	}
}
