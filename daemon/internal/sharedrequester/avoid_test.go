package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func TestSlowAnswer(t *testing.T) {
	const ms = time.Millisecond
	for _, c := range []struct {
		stated    uint64
		took, own time.Duration
		want      bool
	}{
		{20, 60 * ms, 20 * ms, false},   // honest
		{20, 200 * ms, 20 * ms, true},   // about 180 away
		{160, 200 * ms, 20 * ms, false}, // says so
		{20, 350 * ms, 170 * ms, false}, // this PC is the slow one
	} {
		if got := slowAnswer(c.stated, c.took, c.own); got != c.want {
			t.Errorf("slowAnswer(%d, %v, %v) = %v", c.stated, c.took, c.own, got)
		}
	}
}

func TestAvoidListIsShortAndForgets(t *testing.T) {
	var a avoidList
	now := time.Now()
	for i := range 20 {
		a.add(fmt.Sprintf("d%02d", i), now, time.Duration(i+1)*time.Minute)
	}
	if got := a.list(now); len(got) != maxAvoided || got[0] != "d12" {
		t.Fatalf("list = %v", got)
	}
	if got := a.list(now.Add(19*time.Minute + time.Second)); !slices.Equal(got, []string{"d19"}) {
		t.Fatalf("later: %v", got)
	}
	if got := a.list(now.Add(time.Hour)); len(got) != 0 {
		t.Fatalf("after an hour: %v", got)
	}
}

// Donor 1 says it is 20 ms from the relay but is 200 ms away.
func TestDonorThatUnderstatesItsRoundTripIsAvoided(t *testing.T) {
	var slow string
	h := newPlannedHarness(t, 2, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(sharednet.HeaderSession) == slow && r.Header.Get(sharednet.HeaderRole) == string(relaywire.RoleDonor) {
				time.Sleep(100 * time.Millisecond)
			}
			next.ServeHTTP(w, r)
		})
	})
	slow = h.routes[1].SessionID
	now := time.Now().UTC()
	ann := []tracker.RouteAnnounceRequest{h.hint(0, 0, 4, now), h.hint(1, 4, 8, now)}
	for i := range ann {
		ann[i].Hint.RTTMs = 20
		var err error
		if ann[i], err = tracker.SignRouteAnnounce(ann[i].Hint, h.keys[i], now); err != nil {
			t.Fatal(err)
		}
	}
	for end := time.Now().Add(5 * time.Second); sharednet.RelayRTT(h.client, h.relayURL) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no round trip was measured")
		}
	}
	tr := newPlannedTracker(t)
	tr.responses = []tracker.ChainResponse{{Stages: chainStages(ann, [][2]int{{0, 4}, {4, 8}}), Ticket: "44444444444444444444444444444444"}}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	req := PlannedRequest{Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{7, 8}, MaxTokens: 8, DeadlineMs: 10000}
	if _, err := h.svc.RequestPlannedChain(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	h.wait()
	liar := identity.NodeID(h.keys[1].Public().(ed25519.PublicKey))
	if got := h.svc.avoid.list(time.Now()); !slices.Equal(got, []string{liar}) {
		t.Fatalf("avoided %v, want only %s", got, liar)
	}
	// The next chat leaves it out, and asks again when there is no other route.
	if _, err := h.svc.RequestPlannedChain(context.Background(), req); err == nil {
		t.Fatal("got a route from an empty tracker")
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.chainCalls) != 3 || !slices.Equal(tr.chainCalls[1].Exclude, []string{liar}) || len(tr.chainCalls[2].Exclude) != 0 {
		t.Fatalf("calls = %+v", tr.chainCalls)
	}
}

// A retry leaves out the chain that failed and the donors avoided before. When
// that leaves no route, the ones avoided before come back first.
func TestRetryTakesBackAvoidedDonorsBeforeAFailedChain(t *testing.T) {
	const ticket = "44444444444444444444444444444444"
	h := newPlannedHarness(t, 4, nil, 0, 2)
	h.model.Layers = 8
	h.model.LayerBytes = make([]uint64, 8)
	now := time.Now().UTC()
	route := func(first, last int) tracker.ChainResponse {
		return tracker.ChainResponse{
			Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(first, 0, 4, now), h.hint(last, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}}),
			Ticket: ticket,
		}
	}
	id := func(i int) string { return identity.NodeID(h.keys[i].Public().(ed25519.PublicKey)) }
	h.svc.avoid.add(id(3), now, time.Minute)
	h.receiptWait = 10 * time.Second
	h.onInput = func() { h.workers[1].Drop.Store(true) }
	tr := newPlannedTracker(t)
	tr.responses = []tracker.ChainResponse{route(0, 1), {Reason: "full"}, route(2, 3)}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{7, 8}, MaxTokens: 8, DeadlineMs: 10000,
	})
	if err != nil || !slices.Equal(resp.OutputTokens, []uint64{7, 8}) {
		t.Fatalf("%+v, %v", resp, err)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	want := [][]string{{id(3)}, {id(0), id(1), id(3)}, {id(0), id(1)}}
	if len(tr.chainCalls) != len(want) {
		t.Fatalf("calls = %+v", tr.chainCalls)
	}
	for i, call := range tr.chainCalls {
		if !slices.Equal(call.Exclude, want[i]) {
			t.Errorf("call %d left out %v, want %v", i+1, call.Exclude, want[i])
		}
	}
	h.cancel()
}
