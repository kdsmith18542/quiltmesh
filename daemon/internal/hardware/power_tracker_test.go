package hardware

import (
	"testing"
	"time"
)

func testPower(osB, osOK bool) (*PowerTracker, *time.Time) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	t := &PowerTracker{osPower: func() (bool, bool) { return osB, osOK }}
	t.now = func() time.Time { return now }
	return t, &now
}

func TestPowerUnknownIsBattery(t *testing.T) {
	tr, _ := testPower(false, false)
	if st := tr.State(); !st.OnBattery || st.Known || st.Source != PowerSourceUnknown {
		t.Fatalf("unknown power state must count as on battery: %+v", st)
	}
}

func TestPowerOS(t *testing.T) {
	tr, _ := testPower(false, true)
	if st := tr.State(); st.OnBattery || st.Source != PowerSourceOS {
		t.Fatalf("mains: %+v", st)
	}
	tr, _ = testPower(true, true)
	if !tr.OnBattery() {
		t.Fatal("battery not reported")
	}
}

func TestPowerReportWinsThenExpires(t *testing.T) {
	tr, now := testPower(false, false)
	tr.Report(false)
	if st := tr.State(); st.OnBattery || st.Source != PowerSourceReport {
		t.Fatalf("fresh report: %+v", st)
	}
	*now = now.Add(PowerReportTTL + time.Second)
	if st := tr.State(); !st.OnBattery || st.Source != PowerSourceUnknown {
		t.Fatalf("expired report must fall back to unknown (battery): %+v", st)
	}
	tr.Report(true)
	if !tr.OnBattery() {
		t.Fatal("battery report ignored")
	}
	// A backwards clock jump must not extend a stale report's TTL.
	*now = now.Add(-time.Hour)
	if st := tr.State(); !st.OnBattery || st.Known || st.Source != PowerSourceUnknown {
		t.Fatalf("stale report survived clock rollback: %+v", st)
	}
}

func TestParsePmset(t *testing.T) {
	cases := map[string][2]bool{
		"Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t100%; charged; 0:00 remaining present: true": {false, true},
		"Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1)\t80%; discharging":                       {true, true},
		"Now drawing from 'UPS Power'\n -InternalBattery-0 (id=1)\t80%; discharging":                           {true, true},
		"Now drawing from 'AC Power'\n": {false, true},
		"":                              {false, false},
		"something else":                {false, false},
	}
	for in, want := range cases {
		b, k := parsePmset(in)
		if b != want[0] || k != want[1] {
			t.Errorf("%q: got (%v,%v) want %v", in, b, k, want)
		}
	}
}
