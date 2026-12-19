package hardware

import (
	"sync"
	"time"
)

// IdleThreshold is how long the user must have been idle before idle-only
// seeding may run.
const IdleThreshold = 5 * time.Minute

// IdleReportTTL is how long a supervisor's idle report stays valid. The
// supervisor (desktop app / governor) re-reports more often than this.
const IdleReportTTL = 90 * time.Second

// Idle sources, as shown in the status API.
const (
	IdleSourceReport  = "report"  // supervisor outside the sandbox reported it
	IdleSourceOS      = "os"      // detected from the desktop session
	IdleSourceAssumed = "assumed" // headless donor, explicit opt-in
	IdleSourceUnknown = "unknown" // could not tell: treated as not idle
)

// IdleState is the user's idle time and where it came from.
type IdleState struct {
	Known   bool   `json:"known"`
	Seconds int64  `json:"seconds"`
	Source  string `json:"source"`
	Idle    bool   `json:"idle"`
}

// IdleTracker decides whether the user is away. Sources, best first: a
// fresh report from the supervisor (it runs outside the daemon's sandbox,
// where the desktop session can be asked), the daemon's own OS check, and
// an explicit headless opt-in. Unknown idle state counts as NOT idle, so
// idle-only seeding waits instead of running while the user is present.
type IdleTracker struct {
	assume bool
	osIdle func() (time.Duration, bool)
	now    func() time.Time

	mu         sync.Mutex
	reported   time.Duration
	reportedAt time.Time
}

// NewIdleTracker returns a tracker using the OS check. assumeIdle is for
// headless donor machines with nobody at a screen: when idle time can't be
// determined, the machine counts as idle.
func NewIdleTracker(assumeIdle bool) *IdleTracker {
	return &IdleTracker{assume: assumeIdle, osIdle: idleFor, now: time.Now}
}

// Report records the supervisor's measurement of the user's idle time.
func (t *IdleTracker) Report(idle time.Duration) {
	if idle < 0 {
		idle = 0
	}
	t.mu.Lock()
	t.reported, t.reportedAt = idle, t.now()
	t.mu.Unlock()
}

// State returns the current idle state.
func (t *IdleTracker) State() IdleState {
	now := t.now()
	t.mu.Lock()
	reported, at := t.reported, t.reportedAt
	t.mu.Unlock()
	if !at.IsZero() {
		if age := now.Sub(at); age >= 0 && age <= IdleReportTTL {
			// not extrapolated: the user may have come back since the report
			return mkState(reported, IdleSourceReport)
		}
	}
	if d, ok := t.osIdle(); ok {
		return mkState(d, IdleSourceOS)
	}
	if t.assume {
		return IdleState{Known: false, Source: IdleSourceAssumed, Idle: true}
	}
	return IdleState{Known: false, Source: IdleSourceUnknown, Idle: false}
}

// IsIdle reports whether idle-only work may run now.
func (t *IdleTracker) IsIdle() bool { return t.State().Idle }

func mkState(d time.Duration, source string) IdleState {
	return IdleState{Known: true, Seconds: int64(d / time.Second), Source: source, Idle: d >= IdleThreshold}
}

// IsIdle checks the OS only (no supervisor reports, no headless opt-in);
// unknown idle state counts as not idle.
func IsIdle() bool {
	d, known := idleFor()
	return known && d >= IdleThreshold
}
