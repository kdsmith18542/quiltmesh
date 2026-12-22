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
	offset  time.Duration
	expires time.Time
}

var relayClocks = struct {
	sync.Mutex
	m map[string]relayClockEntry
}{m: map[string]relayClockEntry{}}

// relayClockOffset returns how far to move now() to agree with the relay's
// HTTP Date header: zero when they agree within relayClockTolerance or the
// relay sends no usable Date, ErrClockSkew beyond maxRelayClockCorrection.
// Results are cached per relay URL for relayClockTTL.
func relayClockOffset(ctx context.Context, client *http.Client, relayURL string, now func() time.Time) (time.Duration, error) {
	relayClocks.Lock()
	e, ok := relayClocks.m[relayURL]
	relayClocks.Unlock()
	if !ok || time.Now().After(e.expires) {
		off, measured := measureRelayClock(ctx, client, relayURL, now)
		if !measured {
			return 0, nil
		}
		e = relayClockEntry{offset: off, expires: time.Now().Add(relayClockTTL)}
		relayClocks.Lock()
		relayClocks.m[relayURL] = e
		relayClocks.Unlock()
	}
	return applyRelayClockBounds(e.offset)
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

// measureRelayClock makes one HEAD request to the relay and compares its Date
// header with the local clock at the request's midpoint.
func measureRelayClock(ctx context.Context, client *http.Client, relayURL string, now func() time.Time) (time.Duration, bool) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, relayURL, nil)
	if err != nil {
		return 0, false
	}
	sent := now()
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	at, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return 0, false
	}
	mid := sent.Add(time.Since(start) / 2)
	return at.Sub(mid), true
}
