package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	relayCheckTimeout = 5 * time.Second
	// relayReturnEvery is how often a donor waiting on a backup relay checks
	// the first one, and relayReturnAfter how many answers in a row bring it
	// back. All stages of a chain need the same relay, so donors must not take
	// long to gather on the first one again.
	relayReturnEvery = 15 * time.Second
	relayReturnAfter = 2
)

// donorRelays are the relays a donor may wait on, the preferred one first.
type donorRelays struct {
	urls        []string
	returnEvery time.Duration
}

func newDonorRelays(first string, backups []string) donorRelays {
	return donorRelays{urls: append([]string{first}, backups...), returnEvery: relayReturnEvery}
}

// pick returns the first relay that answers. When none does, or there is only
// one, it returns the preferred one.
func (r donorRelays) pick(ctx context.Context, client *http.Client) string {
	if len(r.urls) < 2 {
		return r.urls[0]
	}
	for _, u := range r.urls {
		// One lost request must not move a donor away from the others.
		if relayAnswers(ctx, client, u) || (sleepCtx(ctx, time.Second) && relayAnswers(ctx, client, u)) {
			return u
		}
	}
	return r.urls[0]
}

// waitForFirst returns true once the preferred relay is back, and false when
// ctx ends. It is for a donor waiting on the relay current.
func (r donorRelays) waitForFirst(ctx context.Context, client *http.Client, current string) bool {
	if len(r.urls) < 2 || current == r.urls[0] {
		<-ctx.Done()
		return false
	}
	for answers := 0; answers < relayReturnAfter; {
		if !sleepCtx(ctx, r.returnEvery) {
			return false
		}
		if relayAnswers(ctx, client, r.urls[0]) {
			answers++
		} else {
			answers = 0
		}
	}
	return true
}

// relayAnswers reports whether the relay itself answers. It refuses a request
// without a session, while a proxy in front of a stopped relay gives a 5xx.
func relayAnswers(ctx context.Context, client *http.Client, relayURL string) bool {
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(ctx, relayCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(relayURL, "/")+"/v1/relay/frame", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode < http.StatusInternalServerError
}

// sleepCtx waits for d and reports whether ctx was still running then.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
