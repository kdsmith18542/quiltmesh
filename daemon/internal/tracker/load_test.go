package tracker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
)

// A thousand requesters from five hundred addresses descend on one route at
// once: only one gets the held route, at most twenty wait in line, everyone
// else is told the line is full, and the tracker stays bounded.
func TestThousandRequestersOneRoute(t *testing.T) {
	c := newLineTest(t)
	c.route()
	handler := c.tr.Handler()
	const requesters = 1000
	const addresses = 500

	type result struct {
		code     int
		stages   int
		position int
		ticket   string
		reason   string
		err      error
	}
	results := make([]result, requesters)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range requesters {
		addrIdx := i % addresses
		addr := fmt.Sprintf("10.0.%d.%d", addrIdx/200, addrIdx%200+1)
		wg.Add(1)
		go func(i int, addr string) {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodGet, chainPath(""), nil)
			req.Header.Set("X-Forwarded-For", addr)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			res := result{code: rec.Code}
			if rec.Code == http.StatusOK {
				var resp ChainResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					res.err = err
				} else {
					res.stages = len(resp.Stages)
					res.position = resp.Position
					res.ticket = resp.Ticket
					res.reason = resp.Reason
				}
			} else {
				res.err = fmt.Errorf("status %d: %s", rec.Code, rec.Body.String())
			}
			results[i] = res
		}(i, addr)
	}
	close(start)
	wg.Wait()

	holders, places, full := 0, 0, 0
	lineTickets := map[string]bool{}
	for _, r := range results {
		if r.err != nil {
			t.Fatal(r.err)
		}
		switch {
		case r.stages > 0:
			holders++
		case r.position > 0:
			places++
			if r.ticket == "" || r.position > maxLine {
				t.Fatalf("bad line response = %+v", r)
			}
			lineTickets[r.ticket] = true
		case r.reason == "full":
			full++
		default:
			t.Fatalf("unexpected response = %+v", r)
		}
	}
	if holders != 1 {
		t.Fatalf("holders = %d, want 1", holders)
	}
	if places != maxLine || len(lineTickets) > maxLine {
		t.Fatalf("places = %d, distinct line tickets = %d, line max = %d", places, len(lineTickets), maxLine)
	}
	if holders+places+full != requesters {
		t.Fatalf("holders=%d places=%d full=%d total=%d", holders, places, full, holders+places+full)
	}

	c.tr.mu.Lock()
	waiting := c.tr.waitingLocked(testMan(), c.tr.steadyLocked())
	totalTickets := len(c.tr.tickets)
	c.tr.mu.Unlock()
	if waiting != maxLine || totalTickets > maxLine+1 {
		// At most twenty waiting tickets plus the one held-route ticket.
		t.Fatalf("waiting=%d total tickets=%d", waiting, totalTickets)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if growth := int64(after.HeapAlloc) - int64(before.HeapAlloc); growth >= 64<<20 {
		t.Fatalf("heap grew by %d MiB under the load", growth>>20)
	}
}
