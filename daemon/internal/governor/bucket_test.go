package governor

import (
	"testing"
	"time"
)

func mustBucket(t *testing.T, pct float64, windowMs, burstMs int64, now time.Time) *DutyBucket {
	t.Helper()
	b, err := NewDutyBucket(DutyLimit{DutyPct: pct, WindowMs: windowMs, BurstMs: burstMs}, now)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDutyBucketBurstFormulaAndDefaults(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	// B = min(burstMs, windowMs*pct/100, windowMs)
	b := mustBucket(t, 10, 10000, 250, now)
	if b.Burst() != 250*time.Millisecond || b.HardWindowLimit() != 1250*time.Millisecond {
		t.Fatalf("burst=%v hard=%v", b.Burst(), b.HardWindowLimit())
	}
	snap := b.Snapshot(now)
	if snap.Tokens != 250*time.Millisecond || snap.Available != 250*time.Millisecond || snap.Debt != 0 ||
		snap.WindowBudget != time.Second || snap.HardWindowLimit != 1250*time.Millisecond ||
		snap.RefillRate != 0.1 || snap.Window != 10*time.Second || snap.DutyPct != 10 {
		t.Fatalf("snapshot = %+v", snap)
	}

	// small pct caps burst below burstMs.
	b2 := mustBucket(t, 1, 1000, 250, now)
	if b2.Burst() != 10*time.Millisecond || b2.HardWindowLimit() != 20*time.Millisecond {
		t.Fatalf("pct-scaled burst=%v hard=%v", b2.Burst(), b2.HardWindowLimit())
	}
	// burstMs greater than window is capped to window (and window*pct below it).
	b3 := mustBucket(t, 10, 1000, 5000, now)
	if b3.Burst() != 100*time.Millisecond || b3.HardWindowLimit() != 200*time.Millisecond {
		t.Fatalf("window-capped burst=%v hard=%v", b3.Burst(), b3.HardWindowLimit())
	}
	// pct=0 yields zero budget and never funds work.
	b0 := mustBucket(t, 0, 1000, 250, now)
	if b0.Burst() != 0 || b0.TryConsume(now, time.Millisecond) || b0.CanConsume(now, time.Millisecond) {
		t.Fatal("zero-duty bucket funded work")
	}
	if _, ok := b0.EarliestFundTime(now, time.Millisecond); ok {
		t.Fatal("zero-duty bucket reported a fund time")
	}
	if _, err := NewDutyBucket(DutyLimit{DutyPct: 101, WindowMs: 1000, BurstMs: 1}, now); err == nil {
		t.Fatal("accepted pct > 100")
	}
	if _, err := NewDutyBucket(DutyLimit{DutyPct: 10, WindowMs: 0, BurstMs: 1}, now); err == nil {
		t.Fatal("accepted zero window")
	}
	if _, err := NewDutyBucket(DutyLimit{DutyPct: 10, WindowMs: 1000, BurstMs: -1}, now); err == nil {
		t.Fatal("accepted negative burst")
	}
	if _, err := NewDutyBucket(DutyLimit{DutyPct: 10, WindowMs: maxDutyWindowMs + 1, BurstMs: 1}, now); err == nil {
		t.Fatal("accepted overflowing window")
	}
	if _, err := NewDutyBucket(DutyLimit{DutyPct: 10, WindowMs: 1000, BurstMs: maxDutyWindowMs + 1}, now); err == nil {
		t.Fatal("accepted overflowing burst")
	}
}

func TestDutyBucketBurstRefillAndSlidingWindow(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	b := mustBucket(t, 10, 10000, 250, now)
	if !b.TryConsume(now, 250*time.Millisecond) {
		t.Fatal("initial burst refused")
	}
	if b.TryConsume(now, time.Millisecond) {
		t.Fatal("consumed beyond burst")
	}
	// Idle time refills at r=0.1, capped at B.
	if b.TryConsume(now.Add(time.Second), 150*time.Millisecond) {
		t.Fatal("refilled more than 10% per second")
	}
	if !b.TryConsume(now.Add(time.Second), 100*time.Millisecond) {
		t.Fatal("refill at 1s should fund 100ms")
	}
	// After a long idle period tokens cap at burst, not unbounded.
	afterIdle := now.Add(100 * time.Second)
	snap := b.Snapshot(afterIdle)
	if snap.Tokens != 250*time.Millisecond || snap.WindowSpent != 0 {
		t.Fatalf("idle snapshot = %+v", snap)
	}
	if !b.TryConsume(afterIdle, 250*time.Millisecond) {
		t.Fatal("full burst after idle refused")
	}

	// Strict trailing-window bound: even with tokens available, window spend
	// plus next quantum may not exceed window*pct/100 + burst.
	b.mu.Lock()
	b.tokens = float64(250 * time.Millisecond)
	b.events = []spendEvent{{at: afterIdle, amount: float64(1200 * time.Millisecond)}}
	b.spent = float64(1200 * time.Millisecond)
	b.mu.Unlock()
	if b.CanConsume(afterIdle, 100*time.Millisecond) {
		t.Fatal("window bound allowed 1300ms > 1250ms")
	}
	if b.TryConsume(afterIdle, 100*time.Millisecond) {
		t.Fatal("TryConsume bypassed strict window bound")
	}
	// The oversize event expires after windowMs, allowing work again.
	if !b.TryConsume(afterIdle.Add(10*time.Second), 100*time.Millisecond) {
		t.Fatal("quantum refused after window slid past oversize event")
	}

	// Backward timestamps are clamped and cannot mint tokens.
	b2 := mustBucket(t, 10, 10000, 250, now)
	b2.TryConsume(now, 250*time.Millisecond)
	if b2.TryConsume(now.Add(-time.Second), 100*time.Millisecond) {
		t.Fatal("backward clock minted tokens")
	}
}

func TestDutyBucketDebitOvershootAndEarliestFund(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	b := mustBucket(t, 10, 10000, 250, now)
	res := b.Debit(now, 400*time.Millisecond)
	if res.Tokens != -150*time.Millisecond || res.WindowSpent != 400*time.Millisecond || res.LastOvershoot != 0 || res.TotalOvershoot != 0 {
		t.Fatalf("debit result = %+v", res)
	}
	snap := b.Snapshot(now)
	if snap.Debt != 150*time.Millisecond || snap.Available != 0 || snap.Tokens != -150*time.Millisecond {
		t.Fatalf("debt snapshot = %+v", snap)
	}
	if b.CanConsume(now, time.Millisecond) {
		t.Fatal("in debt but work allowed")
	}
	// To fund 100ms from -150ms at r=0.1 takes 2.5s wall time.
	at, ok := b.EarliestFundTime(now, 100*time.Millisecond)
	if !ok || !at.Equal(now.Add(2500*time.Millisecond)) {
		t.Fatalf("earliest = %v ok=%v", at, ok)
	}
	if !b.TryConsume(at, 100*time.Millisecond) {
		t.Fatal("TryConsume failed at earliest fund time")
	}
	// Quantum larger than burst can never be funded.
	if _, ok := b.EarliestFundTime(now, 300*time.Millisecond); ok {
		t.Fatal("reported fund time for quantum > burst")
	}

	// Overshoot beyond the hard trailing-window limit is reported honestly and
	// blocks the next quantum.
	b2 := mustBucket(t, 10, 10000, 250, now)
	b2.TryConsume(now, 250*time.Millisecond)
	res = b2.Debit(now, 2*time.Second)
	if res.LastOvershoot != time.Second || res.TotalOvershoot != time.Second || res.WindowSpent != 2250*time.Millisecond {
		t.Fatalf("overshoot result = %+v", res)
	}
	if res.Tokens != -2000*time.Millisecond {
		t.Fatalf("overshoot tokens = %v", res.Tokens)
	}
	snap = b2.Snapshot(now)
	if snap.LastOvershoot != time.Second || snap.TotalOvershoot != time.Second {
		t.Fatalf("overshoot snapshot = %+v", snap)
	}
	if b2.CanConsume(now, time.Millisecond) {
		t.Fatal("can consume while over window limit")
	}
	at, ok = b2.EarliestFundTime(now, 100*time.Millisecond)
	if !ok || at.Before(now.Add(20*time.Second)) {
		t.Fatalf("earliest after overshoot = %v ok=%v", at, ok)
	}
	if b2.CanConsume(now.Add(10*time.Second), 100*time.Millisecond) {
		// Window overshoot is gone at 10s, but token debt still needs time to refill.
		t.Fatal("overshoot freed too early while token debt remained")
	}
	if !b2.TryConsume(at.Add(time.Millisecond), 100*time.Millisecond) {
		t.Fatal("work not allowed after debt/window cleared")
	}
	// Negative/zero debit is a no-op (apart from refill/prune).
	if got := b2.Debit(now, -time.Second); got.WindowSpent < 0 {
		t.Fatalf("negative debit result = %+v", got)
	}
}

func TestDutyBucketUpdateLimitLowerAndRaise(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	b := mustBucket(t, 10, 10000, 250, now)
	b.TryConsume(now, 250*time.Millisecond)
	if err := b.UpdateLimit(DutyLimit{DutyPct: 5, WindowMs: 10000, BurstMs: 250}, now); err != nil {
		t.Fatal(err)
	}
	// New rate 0.05, hard window 500ms+250ms=750ms; existing spent event stays.
	snap := b.Snapshot(now)
	if snap.DutyPct != 5 || snap.WindowBudget != 500*time.Millisecond || snap.HardWindowLimit != 750*time.Millisecond ||
		snap.Tokens != 0 || snap.WindowSpent != 250*time.Millisecond {
		t.Fatalf("updated snapshot = %+v", snap)
	}
	if b.TryConsume(now.Add(time.Second), 100*time.Millisecond) {
		t.Fatal("lowered rate funded 100ms after 1s (only 50ms refilled)")
	}
	if !b.TryConsume(now.Add(2*time.Second), 100*time.Millisecond) {
		t.Fatal("lowered rate failed after 2s")
	}
	// Lowering burst clamps existing tokens down immediately.
	b2 := mustBucket(t, 10, 10000, 250, now)
	if err := b2.UpdateLimit(DutyLimit{DutyPct: 10, WindowMs: 10000, BurstMs: 100}, now); err != nil {
		t.Fatal(err)
	}
	if b2.Burst() != 100*time.Millisecond || b2.Snapshot(now).Tokens != 100*time.Millisecond {
		t.Fatalf("clamped burst = %v tokens=%v", b2.Burst(), b2.Snapshot(now).Tokens)
	}
	if err := b2.UpdateLimit(DutyLimit{DutyPct: 101, WindowMs: 10000, BurstMs: 100}, now); err == nil {
		t.Fatal("UpdateLimit accepted invalid limit")
	}
}

// A debit measured over a busy interval refills concurrently during that
// interval: the burst cap bounds idle refill (11 §3.1), not refill earned
// while the work was running.
func TestDutyBucketDebitRefillsDuringBusyInterval(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	mustBucket := func(t *testing.T, pct float64, operator bool, now time.Time) *DutyBucket {
		t.Helper()
		b, err := NewDutyBucket(DutyLimit{DutyPct: pct, WindowMs: 10000, BurstMs: 250, Operator: operator}, now)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	end := now.Add(200 * time.Millisecond)

	// Maintainer ceiling (25%): a 200 ms step earns 50 ms while costing 200 ms.
	op := mustBucket(t, MaxOperatorCPUDutyPct, true, now)
	if res := op.Debit(end, 200*time.Millisecond); res.Tokens != 100*time.Millisecond {
		t.Fatalf("25%% duty busy debit tokens = %v, want 100ms", res.Tokens)
	}

	// Volunteer ceiling (10%): the same step earns 20 ms.
	vol := mustBucket(t, MaxDutyPct, false, now)
	if res := vol.Debit(end, 200*time.Millisecond); res.Tokens != 70*time.Millisecond {
		t.Fatalf("10%% duty busy debit tokens = %v, want 70ms", res.Tokens)
	}

	// Idle time before the busy interval still refills only up to the burst.
	idle := mustBucket(t, MaxOperatorCPUDutyPct, true, now)
	late := now.Add(10 * time.Second)
	if res := idle.Debit(late, 200*time.Millisecond); res.Tokens != 100*time.Millisecond {
		t.Fatalf("idle-then-busy debit tokens = %v, want 100ms", res.Tokens)
	}
}

// CPU accounting passes normalized process CPU time over a wall interval:
// actual resource-time must be debited while refill accrues across the full
// wall interval, not only the (shorter) measured CPU interval.
func TestDutyBucketDebitIntervalNormalizedCPU(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	b, err := NewDutyBucket(DutyLimit{DutyPct: MaxOperatorCPUDutyPct, WindowMs: 10000, BurstMs: 250, Operator: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	// 1 s wall, 250 ms normalized CPU (three busy cores on a 12-core box at
	// the 25% maintainer duty ceiling): budget stays at the full burst.
	if res := b.DebitInterval(now.Add(time.Second), time.Second, 250*time.Millisecond); res.Tokens != 250*time.Millisecond {
		t.Fatalf("steady CPU interval tokens = %v, want 250ms", res.Tokens)
	}
	// 1 s wall, 500 ms normalized CPU (three cores over the ceiling): tokens
	// fall by the 250 ms overspend and the next 200 ms quantum is refused.
	if res := b.DebitInterval(now.Add(2*time.Second), time.Second, 500*time.Millisecond); res.Tokens != 0 {
		t.Fatalf("over-ceiling CPU interval tokens = %v, want 0", res.Tokens)
	}
	if b.CanConsume(now.Add(2*time.Second), 200*time.Millisecond) {
		t.Fatal("over-ceiling CPU interval left enough budget for a quantum")
	}
}

// Maintainer CPU duty is capped at 25%; a volunteer bucket at 100% (the
// envelope caps it further at the donor's share).
func TestDutyBucketCeilings(t *testing.T) {
	now := time.Now()
	if _, err := NewDutyBucket(DutyLimit{DutyPct: MaxOperatorCPUDutyPct + 0.1, WindowMs: 10000, BurstMs: 250, Operator: true}, now); err == nil {
		t.Fatal("maintainer bucket accepted duty above 25%")
	}
	if _, err := NewDutyBucket(DutyLimit{DutyPct: MaxSharePct + 0.1, WindowMs: 10000, BurstMs: 250}, now); err == nil {
		t.Fatal("volunteer bucket accepted duty above 100%")
	}
}
