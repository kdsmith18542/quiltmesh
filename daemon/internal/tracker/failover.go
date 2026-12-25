package tracker

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// askTimeout is what one tracker gets to answer before the next is asked.
	askTimeout = 5 * time.Second
	// downFor is how long a tracker that failed is asked after the others.
	downFor = time.Minute
)

// Failover remembers which of several trackers failed lately, so that only one
// request a minute waits for one that is down. The zero value is ready to use.
type Failover struct {
	mu     sync.Mutex
	failed map[string]time.Time
	now    func() time.Time // nil means time.Now
}

func (f *Failover) clock() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

// Order returns the trackers to ask: as given, but those that are down last.
func (f *Failover) Order(urls []string) []string {
	var up, down []string
	for _, raw := range urls {
		u := strings.TrimRight(strings.TrimSpace(raw), "/")
		switch {
		case u == "" || slices.Contains(up, u) || slices.Contains(down, u):
		case f.Down(u):
			down = append(down, u)
		default:
			up = append(up, u)
		}
	}
	return append(up, down...)
}

// Down reports whether the tracker failed within the last minute.
func (f *Failover) Down(url string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok := f.failed[strings.TrimRight(url, "/")]
	return ok && f.clock().Sub(at) < downFor
}

// Ask makes one call to a tracker within a few seconds and notes whether it
// worked. A call ended by ctx says nothing about the tracker.
func (f *Failover) Ask(ctx context.Context, url string, hc *http.Client, call func(context.Context, *Client) error) error {
	url = strings.TrimRight(url, "/")
	callCtx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	err := call(callCtx, NewClient(url, hc))
	if err != nil && ctx.Err() != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.failed, url)
		return nil
	}
	if f.failed == nil {
		f.failed = map[string]time.Time{}
	}
	f.failed[url] = f.clock()
	return err
}
