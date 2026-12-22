package governor

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// DutyLimit is one duty resource's envelope parameters. WindowMs and BurstMs
// are milliseconds to match the wire/JSON envelope.
type DutyLimit struct {
	DutyPct  float64
	WindowMs int64
	BurstMs  int64
	// Operator selects the maintainer CPU ceiling (25%) instead of the
	// volunteer bound (the share, at most 100%, 06 #60).
	Operator bool
}

func validateDutyLimit(limit DutyLimit) error {
	maxPct := MaxSharePct
	if limit.Operator {
		maxPct = MaxOperatorCPUDutyPct
	}
	if math.IsNaN(limit.DutyPct) || math.IsInf(limit.DutyPct, 0) || limit.DutyPct < 0 || limit.DutyPct > maxPct {
		return fmt.Errorf("dutyPct must be between 0 and %g", maxPct)
	}
	if limit.WindowMs <= 0 || limit.WindowMs > maxDutyWindowMs {
		return fmt.Errorf("windowMs must be between 1 and %d", maxDutyWindowMs)
	}
	if limit.BurstMs < 0 || limit.BurstMs > maxDutyWindowMs {
		return fmt.Errorf("burstMs must be between 0 and %d", maxDutyWindowMs)
	}
	return nil
}

type spendEvent struct {
	at     time.Time
	amount float64 // resource-time in nanoseconds
}

// DutySnapshot is metadata-only state for UI/telemetry (11 §5).
type DutySnapshot struct {
	DutyPct         float64       `json:"dutyPct"`
	Window          time.Duration `json:"window"`
	Burst           time.Duration `json:"burst"`
	WindowBudget    time.Duration `json:"windowBudget"`
	HardWindowLimit time.Duration `json:"hardWindowLimit"`
	Tokens          time.Duration `json:"tokens"`
	Available       time.Duration `json:"available"`
	Debt            time.Duration `json:"debt"`
	WindowSpent     time.Duration `json:"windowSpent"`
	LastOvershoot   time.Duration `json:"lastOvershoot"`
	TotalOvershoot  time.Duration `json:"totalOvershoot"`
	RefillRate      float64       `json:"refillRate"`
}

// DebitResult reports measured resource-time accounting after a debit.
type DebitResult struct {
	Tokens         time.Duration `json:"tokens"`
	WindowSpent    time.Duration `json:"windowSpent"`
	LastOvershoot  time.Duration `json:"lastOvershoot"`
	TotalOvershoot time.Duration `json:"totalOvershoot"`
}

// DutyBucket implements the sliding-window/bounded-burst token bucket from
// 11 §3.1:
//
//	r = dutyPct/100 (resource-time per wall-clock time)
//	B = min(burstMs, windowMs*r, windowMs)
//
// Tokens refill up to B while idle; TryConsume requires both tokens >= q and
// (spent in the trailing window + q) <= windowMs*r + B. Debit records actual
// measured resource-time and honestly reports overshoot/debt. Times are
// expected to be monotonic; backward timestamps are clamped to the last
// timestamp so they cannot create tokens.
type DutyBucket struct {
	mu sync.Mutex

	dutyPct      float64
	window       time.Duration
	burst        time.Duration
	windowBudget time.Duration // window * r
	hardWindow   time.Duration // windowBudget + burst

	rate      float64 // resource-time (ns) per wall ns = pct/100
	last      time.Time
	tokens    float64 // ns; negative = debt after measured overshoot
	events    []spendEvent
	spent     float64 // ns in trailing window
	lastOver  float64 // ns
	totalOver float64 // ns
}

// NewDutyBucket validates a limit and starts at time now with a full burst
// allowance. Burst is capped per the spec formula.
func NewDutyBucket(limit DutyLimit, now time.Time) (*DutyBucket, error) {
	if err := validateDutyLimit(limit); err != nil {
		return nil, err
	}
	b := &DutyBucket{}
	if err := b.configureLocked(limit, now); err != nil {
		return nil, err
	}
	b.tokens = float64(b.burst)
	return b, nil
}

func (b *DutyBucket) configureLocked(limit DutyLimit, now time.Time) error {
	if err := validateDutyLimit(limit); err != nil {
		return err
	}
	window := time.Duration(limit.WindowMs) * time.Millisecond
	burstMs := time.Duration(limit.BurstMs) * time.Millisecond
	rate := limit.DutyPct / 100.0
	windowBudget := scaleDuration(window, rate)
	burst := scaleDuration(burstMs, 1)
	if budgetBurst := scaleDuration(window, rate); burst > budgetBurst {
		burst = budgetBurst
	}
	if burst > window {
		burst = window
	}
	b.dutyPct = limit.DutyPct
	b.window = window
	b.burst = burst
	b.windowBudget = windowBudget
	b.hardWindow = time.Duration(float64(windowBudget) + float64(burst))
	b.rate = rate
	b.last = now
	return nil
}

func scaleDuration(d time.Duration, factor float64) time.Duration {
	if d <= 0 || factor <= 0 {
		return 0
	}
	ns := float64(d) * factor
	if ns < 0 || math.IsNaN(ns) || math.IsInf(ns, 0) {
		return 0
	}
	return time.Duration(ns)
}

// UpdateLimit applies a new envelope limit at now. Tokens are clamped to the
// new burst, events are pruned under the new window, and existing measured
// overshoot/debt continues to gate work (so lowering caps cannot grant extra
// instant budget).
func (b *DutyBucket) UpdateLimit(limit DutyLimit, now time.Time) error {
	if err := validateDutyLimit(limit); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	effective := b.effectiveNowLocked(now)
	b.refillLocked(effective)
	// Configure temporarily resets only parameters; preserve token balance,
	// events, and last timestamp.
	tokens := b.tokens
	events := b.events
	spent := b.spent
	last := b.last
	if err := b.configureLocked(limit, effective); err != nil {
		return err
	}
	b.tokens = tokens
	b.events = events
	b.spent = spent
	b.last = last
	if b.burst == 0 {
		if b.tokens > 0 {
			b.tokens = 0
		}
	} else if b.tokens > float64(b.burst) {
		b.tokens = float64(b.burst)
	}
	// Prune under the (possibly changed) window.
	b.pruneLocked(effective)
	return nil
}

func (b *DutyBucket) effectiveNowLocked(now time.Time) time.Time {
	if now.Before(b.last) {
		return b.last
	}
	return now
}

func (b *DutyBucket) pruneLocked(now time.Time) {
	if len(b.events) == 0 {
		b.spent = 0
		return
	}
	cut := now.Add(-b.window)
	drop := 0
	for drop < len(b.events) && !b.events[drop].at.After(cut) {
		b.spent -= b.events[drop].amount
		drop++
	}
	if drop > 0 {
		b.events = append(b.events[:0], b.events[drop:]...)
	}
	if len(b.events) == 0 {
		b.spent = 0
	}
	if b.spent < 0 {
		b.spent = 0
	}
}

func (b *DutyBucket) refillLocked(now time.Time) {
	if now.After(b.last) {
		elapsed := now.Sub(b.last)
		b.tokens += float64(elapsed) * b.rate
		if b.tokens > float64(b.burst) {
			b.tokens = float64(b.burst)
		}
		b.last = now
	}
	b.pruneLocked(now)
}

func (b *DutyBucket) canLocked(quantum time.Duration) bool {
	q := float64(quantum)
	if q <= 0 || b.rate <= 0 || b.burst <= 0 {
		return false
	}
	// Small epsilon handles floating-point rounding at exact boundaries.
	const eps = 1e-6
	if b.tokens+eps < q {
		return false
	}
	if b.spent+q > float64(b.hardWindow)+eps {
		return false
	}
	return true
}

func (b *DutyBucket) recordLocked(at time.Time, amount float64) DebitResult {
	b.tokens -= amount
	b.events = append(b.events, spendEvent{at: at, amount: amount})
	b.spent += amount
	over := b.spent - float64(b.hardWindow)
	if over < 0 {
		over = 0
	}
	b.lastOver = over
	b.totalOver += over
	return b.resultLocked()
}

func (b *DutyBucket) resultLocked() DebitResult {
	return DebitResult{
		Tokens:         nsToDuration(b.tokens),
		WindowSpent:    nsToDuration(b.spent),
		LastOvershoot:  nsToDuration(b.lastOver),
		TotalOvershoot: nsToDuration(b.totalOver),
	}
}

func nsToDuration(ns float64) time.Duration {
	if math.IsNaN(ns) || math.IsInf(ns, 0) {
		return 0
	}
	if ns > float64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	if ns < float64(math.MinInt64) {
		return time.Duration(math.MinInt64)
	}
	return time.Duration(math.Round(ns))
}

// CanConsume reports whether a quantum of resource-time can be funded now
// without debiting it. Before each quantum/frame boundary the scheduler calls
// this (or TryConsume).
func (b *DutyBucket) CanConsume(now time.Time, quantum time.Duration) bool {
	if quantum <= 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now = b.effectiveNowLocked(now)
	b.refillLocked(now)
	return b.canLocked(quantum)
}

// TryConsume atomically checks and debits an estimated/requested quantum.
func (b *DutyBucket) TryConsume(now time.Time, quantum time.Duration) bool {
	if quantum <= 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now = b.effectiveNowLocked(now)
	b.refillLocked(now)
	if !b.canLocked(quantum) {
		return false
	}
	b.recordLocked(now, float64(quantum))
	return true
}

// Debit records actual measured resource-time at a frame/quantum boundary.
// It intentionally accepts measured overshoot (tokens may go negative and the
// over-window amount is reported) rather than hiding it; the next quantum is
// refused while debt/window bounds do not clear.
func (b *DutyBucket) Debit(now time.Time, actual time.Duration) DebitResult {
	return b.DebitInterval(now, actual, actual)
}

// DebitInterval records actual resource-time spent over a wall interval of
// wall. CPU accounting uses this when actual is measured process CPU time
// normalized to total-machine CPU capacity (CPU seconds / logical CPUs)
// while refill accrues over the wall interval; GPU accounting passes
// wall == actual busy time.
func (b *DutyBucket) DebitInterval(now time.Time, wall, actual time.Duration) DebitResult {
	if wall < 0 {
		wall = 0
	}
	if actual < 0 {
		actual = 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now = b.effectiveNowLocked(now)
	if wall == 0 && actual == 0 {
		b.refillLocked(now)
		return b.resultLocked()
	}
	if wall == 0 {
		wall = actual
	}
	// The measured spend ran over [now-wall, now]. Time before that was idle
	// and refills only up to B (11 §3.1); time inside the interval refills
	// while the work drains the bucket, so the burst cap is applied after the
	// debit. Otherwise one busy step longer than B leaves debt even at 100%
	// duty, where refill exactly matches spend.
	if busyStart := now.Add(-wall); busyStart.After(b.last) {
		b.refillLocked(busyStart)
	}
	if now.After(b.last) {
		b.tokens += float64(now.Sub(b.last)) * b.rate
		b.last = now
	}
	b.pruneLocked(now)
	if actual > 0 {
		b.recordLocked(now, float64(actual))
	}
	if b.tokens > float64(b.burst) {
		b.tokens = float64(b.burst)
	}
	return b.resultLocked()
}

// Snapshot returns a metadata-only view of current budget/overshoot state.
func (b *DutyBucket) Snapshot(now time.Time) DutySnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	now = b.effectiveNowLocked(now)
	b.refillLocked(now)
	avail := b.tokens
	if avail < 0 {
		avail = 0
	}
	debt := -b.tokens
	if debt < 0 {
		debt = 0
	}
	return DutySnapshot{
		DutyPct:         b.dutyPct,
		Window:          b.window,
		Burst:           b.burst,
		WindowBudget:    b.windowBudget,
		HardWindowLimit: b.hardWindow,
		Tokens:          nsToDuration(b.tokens),
		Available:       nsToDuration(avail),
		Debt:            nsToDuration(debt),
		WindowSpent:     nsToDuration(b.spent),
		LastOvershoot:   nsToDuration(b.lastOver),
		TotalOvershoot:  nsToDuration(b.totalOver),
		RefillRate:      b.rate,
	}
}

// EarliestFundTime returns the earliest time >= now at which quantum can be
// funded by both the token bucket and the strict trailing-window bound. If
// quantum can never fit (rate/burst too small) it returns false.
func (b *DutyBucket) EarliestFundTime(now time.Time, quantum time.Duration) (time.Time, bool) {
	if quantum <= 0 {
		return time.Time{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now = b.effectiveNowLocked(now)
	b.refillLocked(now)
	q := float64(quantum)
	if b.rate <= 0 || b.burst <= 0 || q > float64(b.burst)+1e-6 {
		return time.Time{}, false
	}
	if b.canLocked(quantum) {
		return now, true
	}
	// Token requirement: time until tokens reach q.
	tokenTime := now
	if b.tokens < q {
		need := q - b.tokens
		waitNs := need / b.rate
		if math.IsNaN(waitNs) || math.IsInf(waitNs, 0) || waitNs > float64(math.MaxInt64) {
			return time.Time{}, false
		}
		tokenTime = now.Add(time.Duration(math.Ceil(waitNs)))
	}
	// Window requirement: earliest time at which enough events expire that
	// spent + q <= hardWindow.
	limit := float64(b.hardWindow) - q
	if limit < 0 {
		return time.Time{}, false
	}
	windowTime := now
	if b.spent > limit+1e-6 {
		remaining := b.spent
		found := false
		for _, ev := range b.events {
			remaining -= ev.amount
			if remaining <= limit+1e-6 {
				windowTime = ev.at.Add(b.window)
				if windowTime.Before(now) {
					windowTime = now
				}
				found = true
				break
			}
		}
		if !found {
			return time.Time{}, false
		}
	}
	earliest := tokenTime
	if windowTime.After(earliest) {
		earliest = windowTime
	}
	return earliest, true
}

// Burst returns the effective burst capacity B.
func (b *DutyBucket) Burst() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.burst
}

// HardWindowLimit returns windowMs*r + B (the maximum resource-time allowed
// in any trailing window under the strict check).
func (b *DutyBucket) HardWindowLimit() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hardWindow
}
