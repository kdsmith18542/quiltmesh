package sharednet

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	relayRTTProbes  = 4
	relayRTTTimeout = 10 * time.Second
	relayRTTTTL     = 10 * time.Minute
	relayRTTRetry   = time.Minute // after a failed measurement
)

type relayRTTEntry struct {
	rtt     time.Duration // 0 until measured
	due     time.Time     // of the next measurement
	running bool
}

var relayRTTs = struct {
	sync.Mutex
	m map[string]relayRTTEntry
}{m: map[string]relayRTTEntry{}}

// RelayRTT returns this PC's last measured round trip to a relay, or 0 while
// there is none. It never waits: a measurement that is due runs in the
// background, and its result is there for a later call.
func RelayRTT(client *http.Client, relayURL string) time.Duration {
	relayRTTs.Lock()
	defer relayRTTs.Unlock()
	e := relayRTTs.m[relayURL]
	if !e.running && !time.Now().Before(e.due) {
		e.running = true
		relayRTTs.m[relayURL] = e
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), relayRTTTimeout)
			defer cancel()
			rtt := measureRelayRTT(ctx, client, relayURL)
			relayRTTs.Lock()
			defer relayRTTs.Unlock()
			next := relayRTTEntry{rtt: rtt, due: time.Now().Add(relayRTTTTL)}
			if rtt == 0 {
				next = relayRTTEntry{rtt: e.rtt, due: time.Now().Add(relayRTTRetry)}
			}
			relayRTTs.m[relayURL] = next
		}()
	}
	return e.rtt
}

// measureRelayRTT times small requests to the relay and returns the shortest,
// or 0 if one fails. The first may open the connection and does not count.
func measureRelayRTT(ctx context.Context, client *http.Client, relayURL string) time.Duration {
	if client == nil {
		client = http.DefaultClient
	}
	var best time.Duration
	for i := range relayRTTProbes {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, relayURL, nil)
		if err != nil {
			return 0
		}
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return 0
		}
		took := max(time.Since(start), 1)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if i > 0 && (best == 0 || took < best) {
			best = took
		}
	}
	return best
}
