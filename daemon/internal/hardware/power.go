package hardware

import (
	"sync"
	"time"
)

// PowerReportTTL is how long a supervisor's power report stays valid. The
// supervisor (desktop app / governor) re-reports more often than this.
const PowerReportTTL = 90 * time.Second

// Power sources, as shown in the status API.
const (
	PowerSourceReport  = "report"  // supervisor outside the sandbox reported it
	PowerSourceOS      = "os"      // read by the daemon itself
	PowerSourceUnknown = "unknown" // could not tell: treated as on battery
)

// PowerState is whether the machine runs on battery and where that came from.
type PowerState struct {
	Known     bool   `json:"known"`
	OnBattery bool   `json:"onBattery"`
	Source    string `json:"source"`
}

// PowerTracker decides whether the machine runs on battery. Sources, best
// first: a fresh report from the supervisor (it runs outside the daemon's
// sandbox, where the OS can always be asked), then the daemon's own OS
// check. Unknown power state counts as on battery, so seeding waits.
type PowerTracker struct {
	osPower func() (onBattery, known bool)
	now     func() time.Time

	mu         sync.Mutex
	reported   bool
	reportedAt time.Time
}

// NewPowerTracker returns a tracker using the OS check.
func NewPowerTracker() *PowerTracker {
	return &PowerTracker{osPower: powerFor, now: time.Now}
}

// Report records the supervisor's reading.
func (t *PowerTracker) Report(onBattery bool) {
	t.mu.Lock()
	t.reported, t.reportedAt = onBattery, t.now()
	t.mu.Unlock()
}

// State returns the current power state.
func (t *PowerTracker) State() PowerState {
	now := t.now()
	t.mu.Lock()
	reported, at := t.reported, t.reportedAt
	t.mu.Unlock()
	if !at.IsZero() {
		if age := now.Sub(at); age >= 0 && age <= PowerReportTTL {
			return PowerState{Known: true, OnBattery: reported, Source: PowerSourceReport}
		}
	}
	if b, ok := t.osPower(); ok {
		return PowerState{Known: true, OnBattery: b, Source: PowerSourceOS}
	}
	return PowerState{Known: false, OnBattery: true, Source: PowerSourceUnknown}
}

// OnBattery reports whether seeding must wait for mains power.
func (t *PowerTracker) OnBattery() bool { return t.State().OnBattery }

// OnBattery checks the OS only (no supervisor reports); unknown power
// state counts as on battery.
func OnBattery() bool {
	b, known := powerFor()
	return b || !known
}
