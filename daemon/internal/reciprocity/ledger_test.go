package reciprocity

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func testReceipt(kind, manifest string, donor, requester string, units uint64, start, end int64, nonce string) Receipt {
	r := Receipt{
		Version:   ReceiptVersion,
		Kind:      kind,
		Manifest:  manifest,
		Donor:     donor,
		Requester: requester,
		Units:     units,
		Start:     start,
		End:       end,
		InHash:    HashSHA256([]byte("in:" + nonce)),
		OutHash:   HashSHA256([]byte("out:" + nonce)),
	}
	if kind == KindGenSteps || kind == KindStageSteps {
		r.Lease = "lease-" + nonce
		if kind == KindStageSteps {
			r.Stage = "stage/" + nonce
		}
	}
	return r
}

func applySigned(t *testing.T, l *Ledger, r Receipt, donorPriv, requesterPriv ed25519.PrivateKey, now time.Time) (ApplyResult, SignedReceipt) {
	t.Helper()
	sr, err := MakeSignedReceipt(r, donorPriv, requesterPriv)
	if err != nil {
		t.Fatalf("sign receipt: %v", err)
	}
	res, err := l.Apply(sr, now)
	if err != nil {
		t.Fatalf("apply receipt: %v", err)
	}
	return res, sr
}

func closeFloat(a, b float64) bool {
	return math.Abs(a-b) <= 0.000001*math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
}

func TestLedgerCreditDecayCapsDedupeAndReset(t *testing.T) {
	localKey := testKey(20)
	peerKey := testKey(21)
	peer2Key := testKey(22)
	peer3Key := testKey(23)
	thirdKey := testKey(24)
	localID := nodeID(localKey)
	peerID := nodeID(peerKey)
	peer2ID := nodeID(peer2Key)
	peer3ID := nodeID(peer3Key)
	manifest := "man:" + strings.Repeat("a", 64)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	start := now.Add(-time.Second).UnixMilli()
	end := now.UnixMilli()
	cfg := Config{
		HalfLife:               30 * 24 * time.Hour,
		MaxPeerBalance:         1000,
		DailyCreditCap:         500,
		DailyDiminishThreshold: 100,
		DiminishFactor:         0.25,
		MaxReceiptsPerPeer:     3,
		Weights:                map[string]float64{KindSeedBytes: 1},
	}
	stateDir := t.TempDir()
	path := filepath.Join(stateDir, "ledger.json")
	modelFile := filepath.Join(stateDir, "model.gguf")
	if err := os.WriteFile(modelFile, []byte("local model bytes must survive ledger reset"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLedger(path, localID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if l.LocalNode() != localID || l.Path() != path {
		t.Fatalf("ledger identity/path = %s/%s", l.LocalNode(), l.Path())
	}

	// First inbound receipt: peer served us 100 seed bytes.
	const promptCanary = "QM-LEDGER-CANARY-PROMPT-1f9c"
	r1 := testReceipt(KindSeedBytes, manifest, peerID, localID, 100, start, end, promptCanary)
	r1.InHash = HashSHA256([]byte(promptCanary))
	res, sr1 := applySigned(t, l, r1, peerKey, localKey, now)
	if res.Direction != "peer_served_us" || res.Units != 100 || !closeFloat(res.Weighted, 100) ||
		!closeFloat(res.Credited, 100) || !closeFloat(res.Balance, 100) || !closeFloat(res.Priority, 100) ||
		res.Peer != peerID || !strings.HasPrefix(res.ReceiptID, "rcpt:") {
		t.Fatalf("apply 1 = %+v", res)
	}
	// Replay of the same signed receipt earns zero and is rejected.
	if _, err := l.Apply(sr1, now); !errors.Is(err, ErrDuplicateReceipt) {
		t.Fatalf("duplicate apply error = %v", err)
	}
	if got := l.Priority(peerID, now); !closeFloat(got, 100) {
		t.Fatalf("priority after duplicate = %v", got)
	}
	// Storage is private metadata-only; raw prompt canary never persists.
	if runtime.GOOS != "windows" {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("ledger file mode = %v", st.Mode().Perm())
		}
		dirSt, err := os.Stat(stateDir)
		if err != nil || dirSt.Mode().Perm() != 0o700 {
			t.Fatalf("ledger dir mode = %v err=%v", dirSt, err)
		}
	}
	rawState, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawState), promptCanary) {
		t.Fatal("raw prompt canary persisted in ledger")
	}

	// Daily diminishing returns above threshold (100): next 200 units earn 50.
	r2 := testReceipt(KindSeedBytes, manifest, peerID, localID, 200, start, end, "r2")
	res, _ = applySigned(t, l, r2, peerKey, localKey, now)
	if !closeFloat(res.Credited, 50) || !closeFloat(res.Balance, 150) {
		t.Fatalf("diminishing result = %+v", res)
	}
	// Above threshold earnings are 25%, then capped by remaining daily cap 500.
	r3 := testReceipt(KindSeedBytes, manifest, peerID, localID, 2000, start, end, "r3")
	res, _ = applySigned(t, l, r3, peerKey, localKey, now)
	if !closeFloat(res.Credited, 350) || !closeFloat(res.Balance, 500) {
		t.Fatalf("daily cap result = %+v", res)
	}
	// Daily cap exhausted: verified units still recorded but no credit.
	r4 := testReceipt(KindSeedBytes, manifest, peerID, localID, 100, start, end, "r4")
	res, _ = applySigned(t, l, r4, peerKey, localKey, now)
	if !closeFloat(res.Credited, 0) || !closeFloat(res.Balance, 500) {
		t.Fatalf("exhausted cap result = %+v", res)
	}
	stats, ok := l.Peer(peerID, now)
	if !ok || stats.ServedUsUnits != 2400 || stats.ServedByUsUnits != 0 || stats.VerifiedUnits != 2400 ||
		!closeFloat(stats.DailyCredited, 500) || len(stats.LastReceipts) != 3 {
		t.Fatalf("peer stats = %+v ok=%v", stats, ok)
	}

	// Decay: 30-day half-life halves balance at +30 days, then new credit is
	// added on the new UTC day.
	later := now.Add(30 * 24 * time.Hour)
	if got := l.Priority(peerID, later); !closeFloat(got, 250) {
		t.Fatalf("decayed priority = %v want 250", got)
	}
	r5 := testReceipt(KindSeedBytes, manifest, peerID, localID, 10, later.Add(-time.Second).UnixMilli(), later.UnixMilli(), "r5")
	res, _ = applySigned(t, l, r5, peerKey, localKey, later)
	if !closeFloat(res.Credited, 10) || !closeFloat(res.Balance, 260) {
		t.Fatalf("post-decay result = %+v", res)
	}
	stats, _ = l.Peer(peerID, later)
	if !closeFloat(stats.DailyCredited, 10) || !closeFloat(stats.Balance, 260) {
		t.Fatalf("post-decay stats = %+v", stats)
	}

	// Outbound receipt (we served peer2) is recorded for visibility only; it
	// does not create local priority credit.
	rOut := testReceipt(KindSeedBytes, manifest, localID, peer2ID, 42, start, end, "outbound")
	out, _ := applySigned(t, l, rOut, localKey, peer2Key, now)
	if out.Direction != "we_served_peer" || out.Credited != 0 || out.Balance != 0 || out.Priority != 0 {
		t.Fatalf("outbound result = %+v", out)
	}
	stats2, ok := l.Peer(peer2ID, now)
	if !ok || stats2.ServedByUsUnits != 42 || stats2.ServedUsUnits != 0 || stats2.Balance != 0 {
		t.Fatalf("outbound stats = %+v ok=%v", stats2, ok)
	}
	if got := l.Priority(peer2ID, now); got != 0 {
		t.Fatalf("outbound priority = %v", got)
	}

	// Receipt where neither party is the local node is rejected.
	rOther := testReceipt(KindSeedBytes, manifest, peer2ID, peer3ID, 10, start, end, "other")
	srOther, err := MakeSignedReceipt(rOther, peer2Key, peer3Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Apply(srOther, now); !errors.Is(err, ErrNotParty) {
		t.Fatalf("not-party error = %v", err)
	}
	// Unknown peer priority is fair-use zero, not an error.
	if got := l.Priority(nodeID(thirdKey), now); got != 0 {
		t.Fatalf("unknown priority = %v", got)
	}

	// Peers output is sorted and reload preserves state.
	if peers := l.Peers(now); len(peers) != 2 || peers[0].NodeID > peers[1].NodeID {
		t.Fatalf("peers = %+v", peers)
	}
	reloaded, err := OpenLedger(path, localID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Priority(peerID, later); !closeFloat(got, 260) {
		t.Fatalf("reloaded priority = %v", got)
	}
	// Reset deletes only the ledger; chosen local files remain.
	if err := reloaded.Reset(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ledger file still exists after reset: %v", err)
	}
	if got := reloaded.Priority(peerID, later); got != 0 {
		t.Fatalf("priority after reset = %v", got)
	}
	if len(reloaded.Peers(later)) != 0 {
		t.Fatal("peers remain after reset")
	}
	if raw, err := os.ReadFile(modelFile); err != nil || string(raw) != "local model bytes must survive ledger reset" {
		t.Fatalf("local model file changed by reset: %q err=%v", raw, err)
	}
}

func TestLedgerVoidLeaseRejectsReceiptsAndPersists(t *testing.T) {
	localKey := testKey(50)
	peerKey := testKey(51)
	localID := nodeID(localKey)
	peerID := nodeID(peerKey)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	manifest := "man:" + strings.Repeat("d", 64)
	path := filepath.Join(t.TempDir(), "ledger.json")
	cfg := Config{HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 4,
		Weights: map[string]float64{KindGenSteps: 1}}
	l, err := OpenLedger(path, localID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.VoidLease("bad lease"); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("invalid lease error = %v", err)
	}
	if err := l.VoidLease("lease-voided-0001"); err != nil {
		t.Fatal(err)
	}
	if err := l.VoidLease("lease-voided-0001"); err != nil {
		t.Fatalf("duplicate void should be idempotent: %v", err)
	}
	if !l.LeaseVoided("lease-voided-0001") || l.LeaseVoided("lease-other-0001") || l.VoidedLeaseCount() != 1 {
		t.Fatal("voided lease state mismatch")
	}
	r := testReceipt(KindGenSteps, manifest, localID, peerID, 1, now.Add(-time.Second).UnixMilli(), now.UnixMilli(), "voided")
	r.Lease = "lease-voided-0001"
	sr, err := MakeSignedReceipt(r, localKey, peerKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Apply(sr, now); !errors.Is(err, ErrReceiptVoided) {
		t.Fatalf("voided lease receipt error = %v", err)
	}
	// A different lease applies normally; voided set persists across reload.
	r2 := testReceipt(KindGenSteps, manifest, localID, peerID, 1, now.Add(-time.Second).UnixMilli(), now.UnixMilli(), "ok")
	r2.Lease = "lease-okay-000001"
	sr2, err := MakeSignedReceipt(r2, localKey, peerKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Apply(sr2, now); err != nil {
		t.Fatalf("unvoided receipt rejected: %v", err)
	}
	reloaded, err := OpenLedger(path, localID, cfg)
	if err != nil || !reloaded.LeaseVoided("lease-voided-0001") || reloaded.VoidedLeaseCount() != 1 {
		t.Fatalf("reloaded voided leases = %v err=%v", reloaded != nil, err)
	}
	if err := reloaded.Reset(); err != nil {
		t.Fatal(err)
	}
	if reloaded.LeaseVoided("lease-voided-0001") || reloaded.VoidedLeaseCount() != 0 {
		t.Fatal("reset did not clear voided leases")
	}
}

func TestLedgerPeerBalanceCapAndBoundedReceipts(t *testing.T) {
	localKey := testKey(30)
	peerKey := testKey(31)
	localID := nodeID(localKey)
	peerID := nodeID(peerKey)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	start := now.Add(-time.Second).UnixMilli()
	end := now.UnixMilli()
	manifest := "man:" + strings.Repeat("b", 64)
	cfg := Config{
		HalfLife:               30 * 24 * time.Hour,
		MaxPeerBalance:         150,
		DailyCreditCap:         10000,
		DailyDiminishThreshold: 10000,
		DiminishFactor:         0.5,
		MaxReceiptsPerPeer:     2,
		Weights:                map[string]float64{KindSeedBytes: 1},
	}
	l, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.json"), localID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r1 := testReceipt(KindSeedBytes, manifest, peerID, localID, 100, start, end, "cap1")
	res, _ := applySigned(t, l, r1, peerKey, localKey, now)
	if !closeFloat(res.Credited, 100) || !closeFloat(res.Balance, 100) {
		t.Fatalf("cap r1 = %+v", res)
	}
	r2 := testReceipt(KindSeedBytes, manifest, peerID, localID, 100, start, end, "cap2")
	res, _ = applySigned(t, l, r2, peerKey, localKey, now)
	if !closeFloat(res.Credited, 50) || !closeFloat(res.Balance, 150) {
		t.Fatalf("peer cap r2 = %+v", res)
	}
	r3 := testReceipt(KindSeedBytes, manifest, peerID, localID, 10, start, end, "cap3")
	res, _ = applySigned(t, l, r3, peerKey, localKey, now)
	if !closeFloat(res.Credited, 0) || !closeFloat(res.Balance, 150) {
		t.Fatalf("peer cap r3 = %+v", res)
	}
	stats, _ := l.Peer(peerID, now)
	if len(stats.LastReceipts) != 2 {
		t.Fatalf("bounded receipt ids = %d", len(stats.LastReceipts))
	}
	if fmt.Sprint(stats.LastReceipts) == "" {
		t.Fatal("missing receipt ids")
	}
}

func TestLedgerReplayTimeInvalidAndPeerLimit(t *testing.T) {
	localKey := testKey(40)
	peerKey := testKey(41)
	peer2Key := testKey(42)
	otherKey := testKey(43)
	localID := nodeID(localKey)
	peerID := nodeID(peerKey)
	peer2ID := nodeID(peer2Key)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	manifest := "man:" + strings.Repeat("c", 64)
	cfg := Config{
		HalfLife:               30 * 24 * time.Hour,
		MaxPeerBalance:         1000,
		DailyCreditCap:         1000,
		DailyDiminishThreshold: 1000,
		DiminishFactor:         0.5,
		MaxReceiptsPerPeer:     4,
		MaxPeers:               1,
		MaxReceiptAge:          1 * time.Hour,
		MaxClockSkew:           1 * time.Minute,
		Weights:                map[string]float64{KindSeedBytes: 1},
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state", "ledger.json")
	l, err := OpenLedger(path, localID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(donor, requester string, ktime time.Time, nonce string) SignedReceipt {
		r := testReceipt(KindSeedBytes, manifest, donor, requester, 5, ktime.Add(-time.Second).UnixMilli(), ktime.UnixMilli(), nonce)
		sr, err := MakeSignedReceipt(r, peerKey, localKey)
		if donor == localID {
			sr, err = MakeSignedReceipt(r, localKey, peerKey)
		}
		if donor == peer2ID {
			sr, err = MakeSignedReceipt(r, peer2Key, localKey)
		}
		if requester == nodeID(otherKey) {
			sr, err = MakeSignedReceipt(r, peerKey, otherKey)
		}
		if err != nil {
			t.Fatal(err)
		}
		return sr
	}
	// Expired and future receipts are rejected before touching state.
	if _, err := l.Apply(mk(peerID, localID, now.Add(-2*time.Hour), "old"), now); !errors.Is(err, ErrReceiptExpired) {
		t.Fatalf("expired error = %v", err)
	}
	if _, err := l.Apply(mk(peerID, localID, now.Add(2*time.Minute), "future"), now); !errors.Is(err, ErrReceiptFuture) {
		t.Fatalf("future error = %v", err)
	}
	if len(l.Peers(now)) != 0 {
		t.Fatal("invalid receipt changed ledger state")
	}
	// Tampered signatures are rejected before applying.
	valid := mk(peerID, localID, now, "valid")
	bad := valid
	bad.Receipt.Units = 99
	if _, err := l.Apply(bad, now); err == nil {
		t.Fatal("tampered receipt applied")
	}
	if _, err := l.Apply(valid, now); err != nil {
		t.Fatalf("valid receipt rejected: %v", err)
	}
	// Peer limit is bounded.
	if _, err := l.Apply(mk(peer2ID, localID, now, "p2"), now); !errors.Is(err, ErrLedgerFull) {
		t.Fatalf("peer limit error = %v", err)
	}
	// A different local node cannot open the same ledger file.
	if _, err := OpenLedger(path, nodeID(testKey(44)), cfg); !errors.Is(err, ErrWrongLedgerNode) {
		t.Fatalf("wrong node error = %v", err)
	}
	// Corrupt or unsupported state fails closed.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	badJSON := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSON, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLedger(badJSON, localID, cfg); err == nil {
		t.Fatal("accepted corrupt ledger JSON")
	}
	var st ledgerState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	st.Version = 99
	verRaw, _ := json.Marshal(st)
	verPath := filepath.Join(dir, "ver.json")
	if err := os.WriteFile(verPath, verRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLedger(verPath, localID, cfg); err == nil {
		t.Fatal("accepted unsupported ledger version")
	}
	if _, err := OpenLedger("", localID, cfg); err == nil {
		t.Fatal("accepted empty ledger path")
	}
	if _, err := OpenLedger(filepath.Join(dir, "x.json"), "bad-node", cfg); err == nil {
		t.Fatal("accepted bad local node id")
	}
}

func TestLedgerDailyRolloverAndWeights(t *testing.T) {
	localKey := testKey(50)
	peerKey := testKey(51)
	localID := nodeID(localKey)
	peerID := nodeID(peerKey)
	manifest := "man:" + strings.Repeat("d", 64)
	day1 := time.Date(2026, 12, 18, 23, 59, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 19, 0, 1, 0, 0, time.UTC)
	cfg := Config{
		HalfLife:               30 * 24 * time.Hour,
		MaxPeerBalance:         100000,
		DailyCreditCap:         100,
		DailyDiminishThreshold: 50,
		DiminishFactor:         0.25,
		Weights:                map[string]float64{KindSeedBytes: 1},
	}
	l, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.json"), localID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r1 := testReceipt(KindSeedBytes, manifest, peerID, localID, 60, day1.Add(-time.Second).UnixMilli(), day1.UnixMilli(), "day1")
	res, _ := applySigned(t, l, r1, peerKey, localKey, day1)
	// First 50 at full, remaining 10 at 25% = 52.5.
	if !closeFloat(res.Credited, 52.5) {
		t.Fatalf("day1 credit = %+v", res)
	}
	stats, _ := l.Peer(peerID, day2)
	if !closeFloat(stats.DailyCredited, 0) {
		t.Fatalf("next-day reported daily credit = %v", stats.DailyCredited)
	}
	r2 := testReceipt(KindSeedBytes, manifest, peerID, localID, 60, day2.Add(-time.Second).UnixMilli(), day2.UnixMilli(), "day2")
	res, _ = applySigned(t, l, r2, peerKey, localKey, day2)
	if !closeFloat(res.Credited, 52.5) {
		t.Fatalf("day2 credit after rollover = %+v", res)
	}
	stats, _ = l.Peer(peerID, day2)
	if !closeFloat(stats.DailyCredited, 52.5) {
		t.Fatalf("day2 daily credit = %v", stats.DailyCredited)
	}
	if got := l.Priority(peerID, day2); math.Abs(got-105) > 0.01 {
		t.Fatalf("day2 balance = %v want ~105", got)
	}

	// Default work weights treat inference steps in MiB-equivalents.
	if w := cfg.normalizedDefaultWeightForTest(t, KindGenSteps); !closeFloat(w, float64(1<<20)) {
		t.Fatalf("gen step default weight = %v", w)
	}
}

func (c Config) normalizedDefaultWeightForTest(t *testing.T, kind string) float64 {
	t.Helper()
	norm, err := c.normalized()
	if err != nil {
		t.Fatal(err)
	}
	return norm.Weights[kind]
}

func TestLedgerConfigRejectsInvalidValues(t *testing.T) {
	localID := nodeID(testKey(60))
	path := filepath.Join(t.TempDir(), "ledger.json")
	for _, cfg := range []Config{
		{Weights: map[string]float64{KindSeedBytes: 0}},
		{Weights: map[string]float64{KindSeedBytes: -1}},
		{MaxPeerBalance: math.NaN()},
		{DailyCreditCap: math.Inf(1)},
		{DiminishFactor: math.NaN()},
	} {
		if _, err := OpenLedger(path, localID, cfg); err == nil {
			t.Fatalf("accepted invalid config %+v", cfg)
		}
	}
}

func TestLedgerApplyAsRequesterUsesEphemeralKeyAndRejectsVoided(t *testing.T) {
	persistentKey := testKey(70)
	donorKey := testKey(71)
	convKey := testKey(72)
	otherKey := testKey(73)
	persistentID := nodeID(persistentKey)
	donorID := nodeID(donorKey)
	convID := nodeID(convKey)
	otherID := nodeID(otherKey)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	manifest := "man:" + strings.Repeat("e", 64)
	path := filepath.Join(t.TempDir(), "ledger.json")
	cfg := Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 4,
		Weights: map[string]float64{KindGenSteps: 1},
	}
	l, err := OpenLedger(path, persistentID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	start, end := now.Add(-time.Second).UnixMilli(), now.UnixMilli()
	const promptCanary = "QM-EPHEMERAL-LEDGER-CANARY-77a1"
	r := testReceipt(KindGenSteps, manifest, donorID, convID, 7, start, end, promptCanary)
	r.Lease = "lease-conv-000001"
	sr, err := MakeSignedReceipt(r, donorKey, convKey)
	if err != nil {
		t.Fatal(err)
	}
	// The explicit requester id must be the ephemeral conversation key that
	// signed the receipt; the persistent node key is never accepted.
	for _, tc := range []struct {
		name        string
		requesterID string
	}{
		{"other conversation key", otherID},
		{"persistent node id", persistentID},
		{"malformed node id", "not-a-node-id"},
	} {
		if _, err := l.ApplyAsRequester(sr, tc.requesterID, now); !errors.Is(err, ErrNotParty) {
			t.Fatalf("%s error = %v, want ErrNotParty", tc.name, err)
		}
	}
	// Without the explicit ephemeral id, neither party matches the persistent
	// local node, so the generic Apply path also refuses the receipt.
	if _, err := l.Apply(sr, now); !errors.Is(err, ErrNotParty) {
		t.Fatalf("generic Apply ephemeral receipt error = %v", err)
	}
	// A receipt signed by the persistent local node key must be refused even
	// when the caller passes that key id explicitly.
	rPersistent := testReceipt(KindGenSteps, manifest, donorID, persistentID, 7, start, end, "persistent")
	rPersistent.Lease = "lease-conv-000002"
	srPersistent, err := MakeSignedReceipt(rPersistent, donorKey, persistentKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ApplyAsRequester(srPersistent, persistentID, now); !errors.Is(err, ErrNotParty) {
		t.Fatalf("persistent requester key error = %v", err)
	}
	// A receipt naming the local persistent node as donor is not an inbound
	// requester receipt for this node.
	rLocalDonor := testReceipt(KindGenSteps, manifest, persistentID, convID, 7, start, end, "localdonor")
	rLocalDonor.Lease = "lease-conv-000003"
	srLocalDonor, err := MakeSignedReceipt(rLocalDonor, persistentKey, convKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ApplyAsRequester(srLocalDonor, convID, now); !errors.Is(err, ErrNotParty) {
		t.Fatalf("local donor error = %v", err)
	}

	res, err := l.ApplyAsRequester(sr, convID, now)
	if err != nil {
		t.Fatalf("apply as requester: %v", err)
	}
	if res.Direction != "peer_served_us" || res.Peer != donorID || res.Units != 7 ||
		!closeFloat(res.Credited, 7) || !closeFloat(res.Balance, 7) || !closeFloat(res.Priority, 7) {
		t.Fatalf("apply as requester result = %+v", res)
	}
	if _, err := l.ApplyAsRequester(sr, convID, now); !errors.Is(err, ErrDuplicateReceipt) {
		t.Fatalf("duplicate apply as requester error = %v", err)
	}

	rVoid := testReceipt(KindGenSteps, manifest, donorID, convID, 3, start, end, "void")
	rVoid.Lease = "lease-conv-void-02"
	srVoid, err := MakeSignedReceipt(rVoid, donorKey, convKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.VoidLease(rVoid.Lease); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ApplyAsRequester(srVoid, convID, now); !errors.Is(err, ErrReceiptVoided) {
		t.Fatalf("voided apply as requester error = %v", err)
	}
	if l.VoidedLeaseCount() != 1 {
		t.Fatalf("voided lease count = %d", l.VoidedLeaseCount())
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), promptCanary) || strings.Contains(string(raw), convID) {
		t.Fatalf("ledger persisted prompt canary or ephemeral key id: %s", raw)
	}
	if !strings.Contains(string(raw), donorID) {
		t.Fatalf("ledger missing donor peer metadata: %s", raw)
	}
}

func TestOwnRequestersAreBoundedAndNeverSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	_, local, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	l, err := OpenLedger(path, nodeID(local), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	for i := range maxOwnRequesters + 1 {
		l.AddOwnRequester(fmt.Sprintf("own-%d", i))
	}
	if l.IsOwnRequester("own-0") || !l.IsOwnRequester("own-1") || !l.IsOwnRequester(fmt.Sprintf("own-%d", maxOwnRequesters)) {
		t.Fatal("the oldest request key was not the one forgotten")
	}
	if err := l.VoidLease("lease-saved"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "own-") {
		t.Fatalf("saved ledger holds request keys: %v", err)
	}
}
