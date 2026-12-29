package sharednet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// ErrClockSkew reports a local clock too far from the relay's to open a
// session: relaywire rejects introduces more than MaxClockSkew old or ahead.
var ErrClockSkew = errors.New("sharednet: local clock is too far from the relay's")

const (
	// relayClockTolerance is the disagreement left uncorrected: well inside
	// relaywire.MaxClockSkew, and far above the Date header's 1 s resolution.
	relayClockTolerance = time.Minute
	// maxRelayClockCorrection bounds how far a relay can move the handshake
	// clock. A relay that lies could at most make an introduce up to this old
	// look fresh; it holds neither side's private key, so a replayed
	// introduce yields a session it cannot read, which is no more than the
	// denial of service any relay can cause by dropping frames.
	maxRelayClockCorrection = time.Hour
	relayClockTTL           = 10 * time.Minute
)

type relayClockEntry struct {
	// relayAt is the relay's clock when wallAt was read. The correction is
	// computed per caller from this pair against the caller's own Now, so a
	// process whose callers do not share one clock (tests with a shifted Now)
	// is not corrected with another caller's measurement.
	relayAt time.Time
	wallAt  time.Time     // without a monotonic reading
	monoAt  time.Duration // hostMono at the same moment
}

var hostStart = time.Now()

// hostMono is the host's monotonic clock. It ignores clock changes, and on
// Linux and macOS it stands still while the computer sleeps.
func hostMono() time.Duration { return time.Since(hostStart) }

// stale reports a measurement that is too old, or one the host slept or had
// its clock set since: the two clocks then disagree on the time passed, and
// neither alone says what the relay's clock shows now.
func (e relayClockEntry) stale(wall time.Time, mono time.Duration) bool {
	passed := mono - e.monoAt
	jump := wall.Sub(e.wallAt) - passed
	return passed > relayClockTTL || jump.Abs() > relayClockTolerance
}

var relayClocks = struct {
	sync.Mutex
	m map[string]relayClockEntry
}{m: map[string]relayClockEntry{}}

// relayClockOffset returns how far to move now() to agree with the relay's
// HTTP Date header: zero when they agree within relayClockTolerance or the
// relay sends no usable Date, ErrClockSkew beyond maxRelayClockCorrection.
// The measurement is cached per relay URL for relayClockTTL and resolved
// against the caller's now, so the cache holds relay-vs-host facts rather
// than one caller's correction.
func relayClockOffset(ctx context.Context, client *http.Client, relayURL string, now func() time.Time) (time.Duration, error) {
	relayClocks.Lock()
	e, ok := relayClocks.m[relayURL]
	relayClocks.Unlock()
	if !ok || e.stale(time.Now().Round(0), hostMono()) {
		var measured bool
		if e, measured = measureRelayClock(ctx, client, relayURL); !measured {
			return 0, nil
		}
		relayClocks.Lock()
		relayClocks.m[relayURL] = e
		relayClocks.Unlock()
	}
	return applyRelayClockBounds(e.relayAt.Add(hostMono() - e.monoAt).Sub(now()))
}

// RelayNow returns now moved to agree with the relay's clock, for building
// introduces on a host whose own clock is wrong.
func RelayNow(ctx context.Context, client *http.Client, relayURL string, now func() time.Time) (func() time.Time, error) {
	off, err := relayClockOffset(ctx, client, relayURL, now)
	if err != nil || off == 0 {
		return now, err
	}
	return func() time.Time { return now().Add(off) }, nil
}

func applyRelayClockBounds(off time.Duration) (time.Duration, error) {
	abs := off
	if abs < 0 {
		abs = -abs
	}
	switch {
	case abs <= relayClockTolerance:
		return 0, nil
	case abs > maxRelayClockCorrection:
		return 0, fmt.Errorf("%w: off by %s; set the system clock", ErrClockSkew, off.Round(time.Second))
	default:
		return off, nil
	}
}

// measureRelayClock makes one HEAD request to the relay and returns its Date
// header together with the host's own clocks at the request's midpoint.
func measureRelayClock(ctx context.Context, client *http.Client, relayURL string) (relayClockEntry, bool) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, relayURL, nil)
	if err != nil {
		return relayClockEntry{}, false
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return relayClockEntry{}, false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	at, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return relayClockEntry{}, false
	}
	mid := start.Add(time.Since(start) / 2)
	return relayClockEntry{relayAt: at, wallAt: mid.Round(0), monoAt: mid.Sub(hostStart)}, true
}
