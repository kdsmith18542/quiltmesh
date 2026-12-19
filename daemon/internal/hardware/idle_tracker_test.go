package hardware

import (
	"testing"
	"time"
)

func testTracker(assume bool, osD time.Duration, osOK bool) (*IdleTracker, *time.Time) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	t := &IdleTracker{assume: assume, osIdle: func() (time.Duration, bool) { return osD, osOK }}
	t.now = func() time.Time { return now }
	return t, &now
}

func TestIdleUnknownIsNotIdle(t *testing.T) {
	tr, _ := testTracker(false, 0, false)
	st := tr.State()
	if st.Idle || st.Known || st.Source != IdleSourceUnknown {
		t.Fatalf("unknown idle state must count as not idle: %+v", st)
	}
}

func TestIdleAssumedForHeadless(t *testing.T) {
	tr, _ := testTracker(true, 0, false)
	if st := tr.State(); !st.Idle || st.Source != IdleSourceAssumed {
		t.Fatalf("assume-idle: %+v", st)
	}
	// a real measurement still wins over the assumption
	tr, _ = testTracker(true, time.Minute, true)
	if st := tr.State(); st.Idle || st.Source != IdleSourceOS {
		t.Fatalf("OS measurement must win over assume-idle: %+v", st)
	}
}

func TestIdleOSThreshold(t *testing.T) {
	tr, _ := testTracker(false, IdleThreshold-time.Second, true)
	if tr.IsIdle() {
		t.Fatal("below threshold counted as idle")
	}
	tr, _ = testTracker(false, IdleThreshold, true)
	if !tr.IsIdle() {
		t.Fatal("at threshold not idle")
	}
}

func TestIdleReportWinsThenExpires(t *testing.T) {
	tr, now := testTracker(false, 0, false)
	tr.Report(10 * time.Minute)
	if st := tr.State(); !st.Idle || st.Source != IdleSourceReport || st.Seconds != 600 {
		t.Fatalf("fresh report: %+v", st)
	}
	// a report of "active" overrides an OS check that says idle
	tr2, _ := testTracker(false, time.Hour, true)
	tr2.Report(0)
	if tr2.IsIdle() {
		t.Fatal("fresh 'user active' report must win over the OS check")
	}
	// reports are not extrapolated and expire after the TTL
	*now = now.Add(IdleReportTTL + time.Second)
	if st := tr.State(); st.Idle || st.Source != IdleSourceUnknown {
		t.Fatalf("expired report must fall back (unknown -> not idle): %+v", st)
	}
	// a backwards clock jump must not revive or extend a stale report
	tr.Report(time.Hour)
	*now = now.Add(-2 * IdleReportTTL)
	if st := tr.State(); st.Source != IdleSourceUnknown || st.Idle {
		t.Fatalf("stale idle report survived clock rollback: %+v", st)
	}
}
