package tracker

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
)

func nodeID(key ed25519.PrivateKey) string {
	return identity.NodeID(key.Public().(ed25519.PublicKey))
}

// newLineTest is a chain test whose requests name their client address in
// X-Forwarded-For.
func newLineTest(t *testing.T) *chainTest {
	t.Helper()
	c := newChainTest(t)
	c.tr.SetTrustProxy(true)
	return c
}

// from sends one request as the client at addr. It is safe to call from any
// goroutine.
func (c *chainTest) from(addr, method, path string, body any) (int, []byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(method, c.srv.URL+path, strings.NewReader(string(raw)))
	if err != nil {
		return 0, nil, err
	}
	if addr != "" {
		req.Header.Set("X-Forwarded-For", addr)
	}
	resp, err := c.srv.Client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	return resp.StatusCode, out, err
}

func chainPath(ticket string, exclude ...string) string {
	return "/v0/chain?man=" + testMan() + "&ticket=" + url.QueryEscape(ticket) + "&exclude=" + url.QueryEscape(strings.Join(exclude, ","))
}

func (c *chainTest) tryAsk(addr, ticket string, exclude ...string) (ChainResponse, error) {
	var resp ChainResponse
	code, raw, err := c.from(addr, http.MethodGet, chainPath(ticket, exclude...), nil)
	if err != nil {
		return resp, err
	}
	if code != http.StatusOK {
		return resp, fmt.Errorf("status %d: %s", code, raw)
	}
	return resp, json.Unmarshal(raw, &resp)
}

func (c *chainTest) ask(addr, ticket string, exclude ...string) ChainResponse {
	c.t.Helper()
	resp, err := c.tryAsk(addr, ticket, exclude...)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp
}

// askRoute asks and needs a route.
func (c *chainTest) askRoute(addr, ticket string, exclude ...string) ChainResponse {
	c.t.Helper()
	resp := c.ask(addr, ticket, exclude...)
	if len(resp.Stages) == 0 || resp.Ticket == "" || resp.Position != 0 || resp.RetrySeconds != 0 || resp.Reason != "" || resp.Needed != 0 {
		c.t.Fatalf("no route: %+v", resp)
	}
	return resp
}

// askPlace asks and needs the given place in line.
func (c *chainTest) askPlace(position int, addr, ticket string, exclude ...string) ChainResponse {
	c.t.Helper()
	resp := c.ask(addr, ticket, exclude...)
	if resp.Position != position || resp.RetrySeconds != 5 || len(resp.Ticket) != 32 || resp.Stages != nil || resp.Reason != "" || resp.Needed != 0 {
		c.t.Fatalf("got %+v, want place %d", resp, position)
	}
	return resp
}

func (c *chainTest) askFull(addr, ticket string, exclude ...string) {
	c.t.Helper()
	if resp := c.ask(addr, ticket, exclude...); resp.Reason != "full" || resp.Stages != nil || resp.Ticket != "" || resp.Position != 0 {
		c.t.Fatalf("got %+v, want full", resp)
	}
}

func (c *chainTest) leave(ticket string) {
	c.t.Helper()
	code, raw, err := c.from("10.9.9.9", http.MethodDelete, chainPath(ticket), nil)
	if err != nil || code != http.StatusOK {
		c.t.Fatalf("leave: %d %s %v", code, raw, err)
	}
}

func stageIDs(resp ChainResponse) []string {
	var ids []string
	for _, s := range resp.Stages {
		ids = append(ids, s.Announce.Hint.DonorID)
	}
	return ids
}

// route lists two donors that hold the model together.
func (c *chainTest) route() [2]ed25519.PrivateKey {
	c.t.Helper()
	keys := [2]ed25519.PrivateKey{testKey(c.t), testKey(c.t)}
	c.relist(keys)
	return keys
}

func (c *chainTest) relist(keys [2]ed25519.PrivateKey) {
	c.t.Helper()
	c.list(keys[0], 0, 18)
	c.list(keys[1], 18, 36)
}

// busyRoute is a route whose donors both serve a reply.
func (c *chainTest) busyRoute() [2]ed25519.PrivateKey {
	c.t.Helper()
	keys := c.route()
	c.withdraw(keys[0], true)
	c.withdraw(keys[1], true)
	return keys
}

func TestChainReturnsSignedStages(t *testing.T) {
	c := newChainTest(t)
	c.list(testKey(t), 0, 20)
	c.list(testKey(t), 10, 30)
	c.list(testKey(t), 25, 36)
	resp, err := c.cli.Chain(context.Background(), testMan(), "", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var at uint32
	for _, s := range resp.Stages {
		h := s.Announce.Hint
		if err := VerifyRouteAnnounce(s.Announce, c.now); err != nil {
			t.Fatal(err)
		}
		if s.LayerStart != at || s.LayerEnd <= s.LayerStart || h.LayerStart > s.LayerStart || h.LayerEnd < s.LayerEnd {
			t.Fatalf("stage [%d,%d) of a donor of [%d,%d) starts after %d", s.LayerStart, s.LayerEnd, h.LayerStart, h.LayerEnd, at)
		}
		at = s.LayerEnd
	}
	if at != 36 || len(resp.Stages) != 3 || len(resp.Ticket) != 32 {
		t.Fatalf("chain = %+v", resp)
	}
}

func TestChainLeavesOutDonorsWithTooLittleContext(t *testing.T) {
	c := newLineTest(t)
	announce := func(key ed25519.PrivateKey, start, end uint32, contextMax uint32) {
		h := c.hint(start, end)
		h.ContextMax = contextMax
		if err := c.announce(key, h); err != nil {
			t.Fatal(err)
		}
	}
	first, second := testKey(t), testKey(t)
	announce(first, 0, 18, 8192)
	announce(second, 18, 36, 4096)
	if resp := c.ask("10.0.0.1", ""); len(resp.Stages) != 2 {
		t.Fatalf("with no context need a route was not made: %+v", resp)
	} else {
		c.leave(resp.Ticket)
	}
	path := chainPath("") + "&context=8192"
	var resp ChainResponse
	code, raw, err := c.from("10.0.0.2", http.MethodGet, path, nil)
	if err != nil || code != http.StatusOK || json.Unmarshal(raw, &resp) != nil {
		t.Fatalf("ask with context: code=%d body=%s err=%v", code, raw, err)
	}
	if resp.Reason != "no_route" || resp.Needed < 1 || len(resp.Stages) != 0 {
		t.Fatalf("short context donor was usable: %+v", resp)
	}
	announce(second, 18, 36, 8192)
	resp = ChainResponse{}
	code, raw, err = c.from("10.0.0.3", http.MethodGet, path, nil)
	if err != nil || code != http.StatusOK || json.Unmarshal(raw, &resp) != nil {
		t.Fatalf("ask after relist: code=%d body=%s err=%v", code, raw, err)
	}
	if resp.Reason != "" || len(resp.Stages) != 2 {
		t.Fatalf("route after both donors cover the context = %+v", resp)
	}
	code, _, err = c.from("10.0.0.4", http.MethodGet, chainPath("")+"&context=0", nil)
	if err != nil || code != http.StatusBadRequest {
		t.Fatalf("context=0: code=%d err=%v, want 400", code, err)
	}
}

func TestChosenDonorsAreHeld(t *testing.T) {
	c := newLineTest(t)
	keys := c.route()
	c.askRoute("10.0.0.1", "")
	second := c.askPlace(1, "10.0.0.2", "")
	if m := c.capacity().Models[0]; m.Free || m.Waiting != 1 || m.Covered != 36 {
		t.Fatalf("capacity while held = %+v", m)
	}
	c.now = c.now.Add(14 * time.Second)
	c.askPlace(1, "10.0.0.2", second.Ticket)
	c.now = c.now.Add(14 * time.Second)
	c.askPlace(1, "10.0.0.2", second.Ticket)
	c.relist(keys) // renewing does not end the hold
	c.now = c.now.Add(2*time.Second - time.Millisecond)
	c.askPlace(1, "10.0.0.2", second.Ticket)
	c.now = c.now.Add(time.Millisecond)
	if got := c.askRoute("10.0.0.2", second.Ticket); got.Ticket != second.Ticket {
		t.Fatalf("granted ticket %q, want %q", got.Ticket, second.Ticket)
	}
	if m := c.capacity().Models[0]; m.Waiting != 0 {
		t.Fatalf("capacity after the grant = %+v", m)
	}
}

func TestLineIsInOrder(t *testing.T) {
	c := newLineTest(t)
	keys := c.busyRoute()
	var tickets []string
	for i := range 3 {
		tickets = append(tickets, c.askPlace(i+1, fmt.Sprintf("10.0.0.%d", i), "").Ticket)
	}
	if got := c.capacity().Models[0].Waiting; got != 3 {
		t.Fatalf("waiting = %d", got)
	}
	c.relist(keys)
	c.askPlace(3, "10.0.0.2", tickets[2])
	c.askPlace(2, "10.0.0.1", tickets[1])
	c.askPlace(4, "10.0.0.4", "") // a newcomer does not overtake
	c.askRoute("10.0.0.0", tickets[0])
	c.askPlace(1, "10.0.0.1", tickets[1])
}

func TestAbandonedPlaceIsFreed(t *testing.T) {
	c := newLineTest(t)
	c.busyRoute()
	first := c.askPlace(1, "10.0.0.1", "")
	second := c.askPlace(2, "10.0.0.2", "")
	c.now = c.now.Add(15*time.Second - time.Millisecond)
	c.askPlace(2, "10.0.0.2", second.Ticket)
	c.now = c.now.Add(time.Millisecond)
	if got := c.capacity().Models[0].Waiting; got != 1 {
		t.Fatalf("waiting = %d", got)
	}
	c.askPlace(1, "10.0.0.2", second.Ticket)
	if again := c.askPlace(2, "10.0.0.1", first.Ticket); again.Ticket == first.Ticket {
		t.Fatal("a dropped ticket kept its value")
	}
}

func TestLeavingFreesThePlace(t *testing.T) {
	c := newLineTest(t)
	keys := c.busyRoute()
	first := c.askPlace(1, "10.0.0.1", "")
	second := c.askPlace(2, "10.0.0.2", "")
	if err := c.cli.LeaveChain(context.Background(), testMan(), first.Ticket); err != nil {
		t.Fatal(err)
	}
	c.askPlace(1, "10.0.0.2", second.Ticket)
	c.leave(first.Ticket) // unknown now
	c.leave("")
	c.askPlace(1, "10.0.0.2", second.Ticket)

	// Leaving also ends a hold, the second one of a ticket included.
	c.relist(keys)
	c.askRoute("10.0.0.2", second.Ticket)
	c.askRoute("10.0.0.2", second.Ticket)
	c.leave(second.Ticket)
	c.askRoute("10.0.0.3", "")
	if len(c.tr.tickets) != 1 || len(c.tr.holds) != 2 {
		t.Fatalf("%d tickets and %d holds left", len(c.tr.tickets), len(c.tr.holds))
	}
}

func TestLineLimits(t *testing.T) {
	c := newLineTest(t)
	c.busyRoute()
	c.askPlace(1, "10.0.0.0", "")
	c.askPlace(2, "10.0.0.0", "")
	c.askFull("10.0.0.0", "")
	for i := 3; i <= 20; i++ {
		c.askPlace(i, fmt.Sprintf("10.0.0.%d", i), "")
	}
	c.askFull("10.0.0.21", "")
	if got := c.capacity().Models[0].Waiting; got != 20 {
		t.Fatalf("waiting = %d", got)
	}
}

func TestNoCoverageHasNoLine(t *testing.T) {
	c := newLineTest(t)
	noRoute := func(ticket string, exclude ...string) {
		t.Helper()
		got := c.ask("10.0.0.1", ticket, exclude...)
		if got.Reason != "no_route" || got.Needed < 1 || got.Ticket != "" || got.Position != 0 || got.RetrySeconds != 0 {
			t.Fatalf("got %+v", got)
		}
	}
	noRoute("")
	c.list(testKey(t), 0, 18)
	noRoute("")

	// A waiting ticket loses its place when a donor leaves for good, or when
	// it excludes the only donor of some layers.
	half := testKey(t)
	c.list(half, 18, 36)
	c.withdraw(half, true)
	ticket := c.askPlace(1, "10.0.0.1", "").Ticket
	noRoute(ticket, nodeID(half))
	ticket = c.askPlace(1, "10.0.0.1", "").Ticket
	c.withdraw(half, false)
	noRoute(ticket)
	if len(c.tr.tickets) != 0 {
		t.Fatalf("%d tickets left", len(c.tr.tickets))
	}

	// Every layer is held, but on two relays.
	h := c.hint(18, 36)
	h.RelayURL = "https://other.example:443"
	if err := c.announce(half, h); err != nil {
		t.Fatal(err)
	}
	noRoute("")
}

func TestBusyDonorsStillCountAsCoverage(t *testing.T) {
	c := newLineTest(t)
	keys := c.busyRoute()
	ticket := c.askPlace(1, "10.0.0.1", "").Ticket
	// One listed and one busy donor share a relay.
	c.list(keys[0], 0, 18)
	c.askPlace(1, "10.0.0.1", ticket)
}

func TestExcludeLeavesDonorsOut(t *testing.T) {
	c := newLineTest(t)
	a, b := c.route(), c.route()
	got := stageIDs(c.askRoute("10.0.0.1", "", nodeID(a[0]), nodeID(b[1])))
	if len(got) != 2 || got[0] != nodeID(b[0]) || got[1] != nodeID(a[1]) {
		t.Fatalf("stages = %v", got)
	}
}

func TestChainRefusesBadRequests(t *testing.T) {
	c := newLineTest(t)
	c.route()
	id := nodeID(testKey(t))
	for name, query := range map[string]string{
		"no manifest":      "",
		"bad manifest":     "man=x",
		"unknown manifest": "man=man:" + strings.Repeat("b", 64),
		"bad donor":        "man=" + testMan() + "&exclude=x",
		"empty donor":      "man=" + testMan() + "&exclude=" + id + ",",
		"long donor":       "man=" + testMan() + "&exclude=" + id + strings.Repeat("%0A", 100),
		"17 donors":        "man=" + testMan() + "&exclude=" + id + strings.Repeat(","+id, 16),
		"two excludes":     "man=" + testMan() + "&exclude=" + id + "&exclude=" + id,
		"bad escape":       "man=" + testMan() + "&exclude=%zz",
	} {
		code, raw, err := c.from("10.0.0.1", http.MethodGet, "/v0/chain?"+query, nil)
		if err != nil || code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s %v", name, code, raw, err)
		}
	}
	c.askRoute("10.0.0.1", "", strings.Split(id+strings.Repeat(","+id, 15), ",")...)
	if code, _, err := c.from("10.0.0.1", http.MethodDelete, "/v0/chain?man=x", nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("leave: %d %v", code, err)
	}
}

func TestRetryReusesItsOwnHeldDonors(t *testing.T) {
	c := newLineTest(t)
	first, second, spare := testKey(t), testKey(t), testKey(t)
	c.list(first, 0, 18)
	c.list(second, 18, 36)
	grant := c.askRoute("10.0.0.1", "")
	c.list(spare, 18, 36)
	c.askPlace(1, "10.0.0.2", "")
	// The retry is not behind the people who came after its first route.
	again := c.askRoute("10.0.0.1", grant.Ticket, nodeID(second))
	if got := stageIDs(again); got[0] != nodeID(first) || got[1] != nodeID(spare) || again.Ticket != grant.Ticket {
		t.Fatalf("retry = %v with ticket %q", got, again.Ticket)
	}
	if c.tr.heldLocked(nodeID(second), c.now) {
		t.Fatal("the donor that failed is still held")
	}
}

func TestRetryWithoutARouteWaits(t *testing.T) {
	c := newLineTest(t)
	keys, busy := c.route(), testKey(t)
	c.list(busy, 18, 36)
	c.withdraw(busy, true)
	grant := c.askRoute("10.0.0.1", "")
	other := c.askPlace(1, "10.0.0.2", "")
	c.askPlace(2, "10.0.0.1", grant.Ticket, nodeID(keys[1]))
	c.askRoute("10.0.0.2", other.Ticket) // the retry released both donors
	c.leave(other.Ticket)
	c.list(busy, 18, 36)
	c.askRoute("10.0.0.1", grant.Ticket, nodeID(keys[1]))
	// That was its second route.
	if got := c.askRoute("10.0.0.1", grant.Ticket); got.Ticket == grant.Ticket {
		t.Fatal("a ticket was granted three routes")
	}
}

// A third ask ends the ticket and its hold, and is a new request.
func TestThirdGrantIsRefused(t *testing.T) {
	c := newLineTest(t)
	c.route()
	grant := c.askRoute("10.0.0.1", "")
	c.askRoute("10.0.0.1", grant.Ticket)
	third := c.askRoute("10.0.0.1", grant.Ticket)
	if third.Ticket == grant.Ticket {
		t.Fatal("a spent ticket was used again")
	}
	if len(c.tr.tickets) != 1 || len(c.tr.holds) != 2 {
		t.Fatalf("%d tickets and %d holds", len(c.tr.tickets), len(c.tr.holds))
	}

	// As a new request it goes behind the line.
	c.askRoute("10.0.0.1", third.Ticket)
	waiting := c.askPlace(1, "10.0.0.2", "")
	if again := c.askPlace(2, "10.0.0.1", third.Ticket); again.Ticket == third.Ticket {
		t.Fatal("a spent ticket went back in line")
	}
	c.askRoute("10.0.0.2", waiting.Ticket)
}

func TestTicketOfAnotherModelIsUnknown(t *testing.T) {
	c := newLineTest(t)
	other := testChainModel()
	other.Manifest = "man:" + strings.Repeat("b", 64)
	c.tr.SetChainModels(append(c.tr.enabledChainModels(), other))
	c.route()
	grant := c.askRoute("10.0.0.1", "")
	// Its hold is untouched by a request or a DELETE for the other model.
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		code, raw, err := c.from("10.0.0.1", method, "/v0/chain?man="+other.Manifest+"&ticket="+grant.Ticket, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("%s: %d %s %v", method, code, raw, err)
		}
	}
	c.askPlace(1, "10.0.0.2", "")
}

func TestHeldDonorIsHeldForEveryModel(t *testing.T) {
	c := newLineTest(t)
	other := testChainModel()
	other.Manifest = "man:" + strings.Repeat("b", 64)
	c.tr.SetChainModels(append(c.tr.enabledChainModels(), other))
	keys := c.route()
	for i, k := range keys {
		h := c.hint(uint32(18*i), uint32(18*i+18))
		h.Manifest = other.Manifest
		if err := c.announce(k, h); err != nil {
			t.Fatal(err)
		}
	}
	c.askRoute("10.0.0.1", "")
	resp, err := c.cli.Chain(context.Background(), other.Manifest, "", nil, nil, 0)
	if err != nil || resp.Position != 1 {
		t.Fatalf("other model = %+v err=%v", resp, err)
	}
}

func TestAnAddressHoldsTwoRoutes(t *testing.T) {
	c := newLineTest(t)
	c.route()
	c.route()
	c.route()
	c.askRoute("10.0.0.1", "")
	held := c.askRoute("10.0.0.1", "")
	// One route is free, but not for this address. Nobody waits for it.
	third := c.askPlace(1, "10.0.0.1", "")
	c.askPlace(1, "10.0.0.1", third.Ticket)
	fourth := c.askPlace(2, "10.0.0.1", "")
	c.askFull("10.0.0.1", "")
	other := c.askRoute("10.0.0.2", "")
	c.leave(other.Ticket)
	c.leave(held.Ticket)
	// Two routes are free, but the address may hold one more: the first in line
	// gets it.
	c.askPlace(2, "10.0.0.1", fourth.Ticket)
	c.askRoute("10.0.0.1", third.Ticket)
	c.askPlace(1, "10.0.0.1", fourth.Ticket) // at the limit again
}

func TestWaitEndsWhileTheAddressIsAtItsLimit(t *testing.T) {
	c := newLineTest(t)
	routes := [][2]ed25519.PrivateKey{c.busyRoute(), c.busyRoute(), c.busyRoute()}
	ticket := c.askPlace(1, "10.0.0.1", "").Ticket
	for range 59 {
		c.now = c.now.Add(5 * time.Second)
		c.askPlace(1, "10.0.0.1", ticket)
	}
	// Two routes the ticket excludes go to others behind the same address.
	c.askPlace(1, "10.0.0.1", ticket, nodeID(routes[0][0]), nodeID(routes[1][0]))
	c.relist(routes[0])
	c.relist(routes[1])
	c.askRoute("10.0.0.1", "")
	c.askRoute("10.0.0.1", "")
	c.relist(routes[2])
	c.askPlace(1, "10.0.0.1", ticket)
	c.now = c.now.Add(5 * time.Second)
	c.askFull("10.0.0.1", ticket)
}

func TestHeldRoutesDoNotUsePlaces(t *testing.T) {
	c := newLineTest(t)
	c.route()
	c.route()
	c.askRoute("10.0.0.1", "")
	c.askRoute("10.0.0.1", "")
	c.askPlace(1, "10.0.0.1", "")
	c.askPlace(2, "10.0.0.1", "")
	c.askFull("10.0.0.1", "")
}

func TestWithdrawalEndsTheHold(t *testing.T) {
	c := newLineTest(t)
	keys := c.route()
	c.askRoute("10.0.0.1", "")
	c.withdraw(keys[0], true)
	c.withdraw(keys[1], true)
	if len(c.tr.holds) != 0 {
		t.Fatalf("%d holds left", len(c.tr.holds))
	}
	// Done within the 30 seconds.
	c.relist(keys)
	c.askRoute("10.0.0.2", "")
}

func TestWaitEndsAfterFiveMinutes(t *testing.T) {
	c := newLineTest(t)
	keys := c.busyRoute()
	first := c.askPlace(1, "10.0.0.1", "")
	c.now = c.now.Add(5 * time.Second)
	second := c.askPlace(2, "10.0.0.2", "")
	for range 58 {
		c.now = c.now.Add(5 * time.Second)
		c.askPlace(1, "10.0.0.1", first.Ticket)
		c.askPlace(2, "10.0.0.2", second.Ticket)
	}
	c.now = c.now.Add(5 * time.Second)
	c.relist(keys)
	// The first ticket is over, so nothing is set aside for it.
	c.askRoute("10.0.0.2", second.Ticket)
	c.askFull("10.0.0.1", first.Ticket)
	if again := c.askPlace(1, "10.0.0.1", first.Ticket); again.Ticket == first.Ticket {
		t.Fatal("the ticket outlived its five minutes")
	}
}

func TestTwoRoutesServeTheFirstTwoInLine(t *testing.T) {
	for _, order := range [][3]int{{0, 1, 2}, {1, 0, 2}, {2, 1, 0}, {1, 2, 0}} {
		c := newLineTest(t)
		a, b := c.busyRoute(), c.busyRoute()
		var tickets [3]string
		for i := range tickets {
			tickets[i] = c.askPlace(i+1, fmt.Sprintf("10.0.0.%d", i), "").Ticket
		}
		c.relist(a)
		c.relist(b)
		for _, i := range order {
			resp := c.ask(fmt.Sprintf("10.0.0.%d", i), tickets[i])
			if (len(resp.Stages) > 0) != (i < 2) {
				t.Fatalf("order %v: ticket %d got %+v", order, i, resp)
			}
		}
	}
}

func TestTicketThatCannotBeServedBlocksNobody(t *testing.T) {
	c := newLineTest(t)
	keys, busy := c.route(), testKey(t)
	c.list(busy, 0, 18)
	c.withdraw(busy, true)
	front := c.askPlace(1, "10.0.0.1", "", nodeID(keys[0]))
	// Waiting behind it, then a newcomer.
	c.askRoute("10.0.0.2", "")
	c.askPlace(1, "10.0.0.1", front.Ticket, nodeID(keys[0]))
}

func TestConcurrentCallersNeverShareADonor(t *testing.T) {
	c := newLineTest(t)
	const routes, callers = 3, 16
	for range routes {
		c.route()
	}
	leaving := testKey(t)
	c.list(leaving, 0, 18)
	withdrawal := c.signWithdraw(leaving, false)
	var wg sync.WaitGroup
	got := make([]ChainResponse, callers)
	errs := make([]error, callers+1)
	for i := range callers {
		wg.Go(func() { got[i], errs[i] = c.tryAsk(fmt.Sprintf("10.0.0.%d", i), "") })
	}
	wg.Go(func() { _, errs[callers] = c.cli.WithdrawRoute(context.Background(), withdrawal) })
	wg.Wait()
	seen, granted := map[string]bool{}, 0
	for i, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
		if i == callers || len(got[i].Stages) == 0 {
			continue
		}
		granted++
		for _, id := range stageIDs(got[i]) {
			if seen[id] {
				t.Fatalf("donor %s is in two routes", id)
			}
			seen[id] = true
		}
	}
	if granted != routes {
		t.Fatalf("%d routes granted", granted)
	}
}

func TestForwardedAddressNeedsTheFlag(t *testing.T) {
	for _, trust := range []bool{false, true} {
		c := newChainTest(t)
		c.tr.SetTrustProxy(trust)
		c.busyRoute()
		c.askPlace(1, "10.0.0.1", "")
		c.askPlace(2, "10.0.0.2", "")
		if trust {
			c.askPlace(3, "10.0.0.3", "")
		} else {
			c.askFull("10.0.0.3", "")
		}
	}
}

func TestIPv6IsCountedPerSubnet(t *testing.T) {
	c := newLineTest(t)
	c.busyRoute()
	c.askPlace(1, "2001:db8:0:1::1", "")
	c.askPlace(2, "2001:db8:0:ff::2", "")
	c.askFull("2001:db8:0:1::3", "")
	c.askPlace(3, "2001:db8:0:100::1", "")
}

func (c *chainTest) signAssign(key ed25519.PrivateKey) AssignRequest {
	c.t.Helper()
	return signAssignUnchecked(c.t, testAssignRequest(), key, c.now)
}

func (c *chainTest) wantFrom(addr, path string, body any, want int) {
	c.t.Helper()
	code, raw, err := c.from(addr, http.MethodPost, path, body)
	if err != nil || code != want {
		c.t.Fatalf("%s from %s: %d %s %v, want %d", path, addr, code, raw, err, want)
	}
}

func TestNewDonorsPerAddress(t *testing.T) {
	const assign, announce, withdraw = "/v0/assign", "/v0/routes/announce", "/v0/routes/withdraw"
	c := newLineTest(t)
	known := testKey(t)
	c.wantFrom("10.0.0.1", assign, c.signAssign(known), http.StatusOK)
	for i := range 15 {
		switch i % 3 {
		case 0:
			c.wantFrom("10.0.0.1", assign, c.signAssign(testKey(t)), http.StatusOK)
		case 1:
			c.wantFrom("10.0.0.1", announce, c.signAnnounce(testKey(t), c.hint(0, 18)), http.StatusOK)
		case 2:
			c.wantFrom("10.0.0.1", withdraw, c.signWithdraw(testKey(t), false), http.StatusOK)
		}
	}
	refused := func() {
		t.Helper()
		c.wantFrom("10.0.0.1", assign, c.signAssign(testKey(t)), http.StatusTooManyRequests)
		c.wantFrom("10.0.0.1", announce, c.signAnnounce(testKey(t), c.hint(0, 18)), http.StatusTooManyRequests)
		c.wantFrom("10.0.0.1", withdraw, c.signWithdraw(testKey(t), false), http.StatusTooManyRequests)
		if len(c.tr.donors) > 18 {
			t.Fatalf("%d records", len(c.tr.donors))
		}
	}
	refused()
	// A known donor and other addresses are not limited.
	c.wantFrom("10.0.0.1", assign, c.signAssign(known), http.StatusOK)
	c.wantFrom("10.0.0.1", announce, c.signAnnounce(known, c.hint(0, 18)), http.StatusOK)
	c.wantFrom("10.0.0.1", withdraw, c.signWithdraw(known, true), http.StatusOK)
	c.wantFrom("10.0.0.2", assign, c.signAssign(testKey(t)), http.StatusOK)
	// One more after a minute.
	c.now = c.now.Add(time.Minute)
	c.wantFrom("10.0.0.1", assign, c.signAssign(testKey(t)), http.StatusOK)
	refused()
	// Loopback is exempt.
	for range 20 {
		c.wantFrom("127.0.0.1", assign, c.signAssign(testKey(t)), http.StatusOK)
	}
}

func TestLastRecordsAreForMaintainers(t *testing.T) {
	c := newChainTest(t)
	signer, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := rolecert.NewRouteVerifier([]rolecert.Root{{Name: "project", Project: true, Keys: signer.Keys()}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.tr.maxDonors != 10000 || c.tr.reservedDonors != 100 {
		t.Fatalf("%d records, %d reserved", c.tr.maxDonors, c.tr.reservedDonors)
	}
	c.tr.maxDonors, c.tr.reservedDonors = 3, 2
	c.assignRun(testKey(t), testAssignRequest())
	unverified := testKey(t)
	c.wantStatus("/v0/routes/announce", c.signAnnounce(unverified, c.maintainerHint(stranger, unverified, 0, 18)), http.StatusTooManyRequests)
	c.tr.SetOperatorVerifier(verifier)
	c.wantStatus("/v0/assign", c.signAssign(testKey(t)), http.StatusTooManyRequests)
	c.wantStatus("/v0/routes/announce", c.signAnnounce(testKey(t), c.hint(0, 18)), http.StatusTooManyRequests)
	c.wantStatus("/v0/routes/withdraw", c.signWithdraw(testKey(t), false), http.StatusTooManyRequests)
	for i := range uint32(3) {
		key, want := testKey(t), http.StatusOK
		if i == 2 {
			want = http.StatusTooManyRequests
		}
		c.wantStatus("/v0/routes/announce", c.signAnnounce(key, c.maintainerHint(signer, key, i, 18)), want)
	}
}

func TestWithdrawalBeforeAnAnnouncementIsRemembered(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	announced := c.signAnnounce(key, c.hint(0, 18))
	c.wantStatus("/v0/routes/withdraw", c.signWithdraw(key, false), http.StatusOK)
	c.wantStatus("/v0/routes/announce", announced, http.StatusConflict)
}

func TestChainNeedsOneSpellingOfADonorID(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	req := RouteAnnounceRequest{Hint: c.hint(0, 18), TS: c.now.Unix()}
	req.Hint.DonorID = nodeID(key) + "\n"
	raw, err := routeAnnounceSigningBytes(req)
	if err != nil {
		t.Fatal(err)
	}
	req.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, raw))
	if err := VerifyRouteAnnounce(req, c.now); err != nil {
		t.Fatal(err)
	}
	c.wantStatus("/v0/routes/announce", req, http.StatusBadRequest)
}

func TestChainRequestsPerAddress(t *testing.T) {
	c := newLineTest(t)
	c.busyRoute()
	var tickets [2]string
	for i := range tickets {
		tickets[i] = c.askPlace(i+1, "10.0.0.1", "").Ticket
	}
	// Two tickets for almost five minutes, each request sent twice.
	for range 59 {
		c.now = c.now.Add(5 * time.Second)
		for i, ticket := range tickets {
			c.askPlace(i+1, "10.0.0.1", ticket)
			c.askPlace(i+1, "10.0.0.1", ticket)
		}
	}
	refused := false
	for range chainRequestBurst + 1 {
		code, _, err := c.from("10.0.0.1", http.MethodGet, chainPath(tickets[0]), nil)
		if err != nil {
			t.Fatal(err)
		}
		refused = refused || code == http.StatusTooManyRequests
	}
	if !refused {
		t.Fatal("no limit on /v0/chain")
	}
	c.askPlace(3, "10.0.0.2", "")
}

func TestAllowanceForgetsAddresses(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	a := newAllowance(1.0/60, 2)
	a.max = 3
	if !a.allow("a", now) || !a.allow("a", now) || a.allow("a", now) {
		t.Fatal("burst is not 2")
	}
	for i, e := range []string{"b", "c"} {
		a.allow(e, now.Add(time.Duration(i+1)*time.Second))
	}
	// A full table forgets the address idle longest and serves the new one.
	if a.allow("a", now.Add(3*time.Second)) {
		t.Fatal("a was forgotten early")
	}
	if !a.allow("d", now.Add(4*time.Second)) || len(a.entries) != 3 || a.idle.Len() != 3 {
		t.Fatalf("%d entries", len(a.entries))
	}
	if a.allow("a", now.Add(5*time.Second)) {
		t.Fatal("the busiest address was forgotten")
	}
	if _, ok := a.entries[a.digest("b")]; ok {
		t.Fatal("b is still remembered")
	}
	a.dropIdle(now.Add(20*time.Minute + 4*time.Second))
	if len(a.entries) != 1 {
		t.Fatalf("%d entries after d went idle", len(a.entries))
	}
	a.dropIdle(now.Add(20*time.Minute + 5*time.Second))
	if len(a.entries) != 0 || a.idle.Len() != 0 {
		t.Fatalf("%d entries left", len(a.entries))
	}
	if a.digest("a") == newAllowance(1, 1).digest("a") {
		t.Fatal("two tables share a key")
	}
}

func TestDropExpiredForgetsRequesters(t *testing.T) {
	c := newLineTest(t)
	c.route()
	c.askRoute("10.0.0.1", "")
	c.askPlace(1, "10.0.0.2", "")
	c.wantFrom("10.0.0.3", "/v0/assign", c.signAssign(testKey(t)), http.StatusOK)
	c.now = c.now.Add(30 * time.Second)
	c.tr.DropExpired()
	if len(c.tr.tickets) != 0 || len(c.tr.holds) != 0 || len(c.tr.lines) != 0 {
		t.Fatalf("left %d tickets, %d holds, %d lines", len(c.tr.tickets), len(c.tr.holds), len(c.tr.lines))
	}
	if len(c.tr.chainRequests.entries) != 2 || len(c.tr.newDonors.entries) != 1 {
		t.Fatal("allowances were forgotten early")
	}
	c.now = c.now.Add(20 * time.Minute)
	c.tr.DropExpired()
	if len(c.tr.chainRequests.entries) != 0 || len(c.tr.newDonors.entries) != 0 {
		t.Fatal("allowances outlived 20 idle minutes")
	}
}

func TestChainAnswersNameNoOtherDonor(t *testing.T) {
	c := newLineTest(t)
	c.route()
	idle := testKey(t)
	c.list(idle, 0, 5)
	granted := c.askRoute("198.51.100.7", "")
	for _, addr := range []string{"198.51.100.8", "198.51.100.9"} {
		_, raw, err := c.from(addr, http.MethodGet, chainPath(""), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range append(stageIDs(granted), nodeID(idle), granted.Ticket, "198.51.100", "ed25519") {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("answer names %q: %s", secret, raw)
			}
		}
	}
}

// lockCheckWriter reports whether chainMu was free while the answer was sent.
type lockCheckWriter struct {
	*httptest.ResponseRecorder
	tr   *Tracker
	free bool
}

func (w *lockCheckWriter) Write(p []byte) (int, error) {
	if w.free = w.tr.chainMu.TryLock(); w.free {
		w.tr.chainMu.Unlock()
	}
	return w.ResponseRecorder.Write(p)
}

func TestSlowReaderDoesNotBlockTheLine(t *testing.T) {
	c := newChainTest(t)
	c.route()
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		w := &lockCheckWriter{ResponseRecorder: httptest.NewRecorder(), tr: c.tr}
		c.tr.Handler().ServeHTTP(w, httptest.NewRequest(method, chainPath(""), nil))
		if w.Code != http.StatusOK || !w.free {
			t.Fatalf("%s: status %d, line free %v", method, w.Code, w.free)
		}
	}
}

func TestRequesterThatLeftGetsNothing(t *testing.T) {
	c := newChainTest(t)
	c.route()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.tr.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, chainPath(""), nil).WithContext(ctx))
	if len(c.tr.tickets) != 0 || len(c.tr.holds) != 0 {
		t.Fatalf("%d tickets and %d holds", len(c.tr.tickets), len(c.tr.holds))
	}
}

func TestClockStepBackAfterAnOverdueTicket(t *testing.T) {
	c := newLineTest(t)
	c.busyRoute()
	ticket := c.askPlace(1, "10.0.0.1", "").Ticket
	for range 59 {
		c.now = c.now.Add(5 * time.Second)
		c.askPlace(1, "10.0.0.1", ticket)
	}
	c.now = c.now.Add(5 * time.Second)
	c.tr.DropExpired()
	c.now = c.now.Add(-time.Second)
	c.askFull("10.0.0.1", ticket)
	c.askPlace(1, "10.0.0.1", "")
}

func TestClockStepBackDelaysNothing(t *testing.T) {
	c := newLineTest(t)
	c.route()
	c.askRoute("10.0.0.1", "")
	left := c.askPlace(1, "10.0.0.2", "")
	waiting := c.askPlace(2, "10.0.0.3", "")
	c.now = c.now.Add(-10 * time.Minute)
	c.tr.DropExpired()
	if len(c.tr.tickets) != 3 || len(c.tr.holds) != 2 || len(c.tr.chainRequests.entries) != 3 {
		t.Fatalf("the step dropped something: %d tickets, %d holds", len(c.tr.tickets), len(c.tr.holds))
	}
	c.now = c.now.Add(10 * time.Second)
	c.askPlace(2, "10.0.0.3", waiting.Ticket)
	c.now = c.now.Add(5 * time.Second)
	c.askPlace(1, "10.0.0.3", waiting.Ticket)
	if c.tr.tickets[left.Ticket] != nil {
		t.Fatal("an abandoned place outlived 15 seconds")
	}
	c.now = c.now.Add(10 * time.Second)
	c.askPlace(1, "10.0.0.3", waiting.Ticket)
	c.now = c.now.Add(5 * time.Second)
	c.askRoute("10.0.0.3", waiting.Ticket)
	c.now = c.now.Add(20 * time.Minute)
	c.tr.DropExpired()
	if n := len(c.tr.chainRequests.entries); n != 0 {
		t.Fatalf("%d addresses remembered after 20 idle minutes", n)
	}
}

// A panic in a handler, which net/http recovers, leaves no lock held. The
// clock panics at each of its readings in turn.
func TestPanicLeavesNoLockHeld(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	for name, request := range map[string]func() (method, path string, body any){
		"assign": func() (string, string, any) { return http.MethodPost, "/v0/assign", c.signAssign(key) },
		"announce": func() (string, string, any) {
			return http.MethodPost, "/v0/routes/announce", c.signAnnounce(key, c.hint(0, 18))
		},
		"withdraw": func() (string, string, any) { return http.MethodPost, "/v0/routes/withdraw", c.signWithdraw(key, true) },
		"capacity": func() (string, string, any) { return http.MethodGet, "/v0/capacity", nil },
		"chain":    func() (string, string, any) { return http.MethodGet, chainPath(""), nil },
		"leave":    func() (string, string, any) { return http.MethodDelete, chainPath(""), nil },
	} {
		t.Run(name, func(t *testing.T) {
			for at, panicked := 1, true; panicked; at++ {
				c.restart()
				c.route()
				method, path, body := request()
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				reads := 0
				c.tr.now = func() time.Time {
					if reads++; reads == at {
						panic("clock")
					}
					return c.now
				}
				func() {
					defer func() { panicked = recover() != nil }()
					c.tr.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, path, strings.NewReader(string(raw))))
				}()
				for lock, mu := range map[string]*sync.Mutex{
					"mu": &c.tr.mu, "chainMu": &c.tr.chainMu, "assignMu": &c.tr.assignMu, "capacityMu": &c.tr.capacityMu,
				} {
					if !mu.TryLock() {
						t.Fatalf("%s is held after a panic at clock reading %d", lock, at)
					}
					mu.Unlock()
				}
			}
		})
	}
}

func TestOtherStagesDoNotCrowdOutChainDonors(t *testing.T) {
	c := newChainTest(t)
	c.tr.maxRouteHintsPerManifest = 2
	other := func(man string) RouteAnnounceRequest {
		h := c.hint(0, 0)
		h.Manifest, h.Stage = man, "stage-0"
		return c.signAnnounce(testKey(t), h)
	}
	for _, want := range []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests} {
		c.wantStatus("/v0/routes/announce", other(testMan()), want)
	}
	c.route()
	c.route()
	c.tr.maxRouteHintsPerManifest = 3 // chain donors use none of it either
	c.wantStatus("/v0/routes/announce", other(testMan()), http.StatusOK)
	c.wantStatus("/v0/routes/announce", other(testMan()), http.StatusTooManyRequests)

	// Nor do hints for other manifests.
	c.restart()
	c.tr.maxManifests = 2
	for i, want := range []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests} {
		c.wantStatus("/v0/routes/announce", other("man:"+strings.Repeat(fmt.Sprint(i), 64)), want)
	}
	c.route()
}

func TestChainListingsAreCapped(t *testing.T) {
	c := newChainTest(t)
	signer, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := rolecert.NewRouteVerifier([]rolecert.Root{{Name: "project", Project: true, Keys: signer.Keys()}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.tr.SetOperatorVerifier(verifier)
	if c.tr.maxChainHints != 1024 || c.tr.reservedChainHints != 24 {
		t.Fatalf("%d chain hints, %d reserved", c.tr.maxChainHints, c.tr.reservedChainHints)
	}
	c.tr.maxChainHints, c.tr.reservedChainHints = 3, 1
	keys := c.route()
	c.wantStatus("/v0/routes/announce", c.signAnnounce(testKey(t), c.hint(0, 18)), http.StatusTooManyRequests)
	for i, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
		key := testKey(t)
		c.wantStatus("/v0/routes/announce", c.signAnnounce(key, c.maintainerHint(signer, key, uint32(i), 18)), want)
	}
	c.relist(keys) // renewing needs no room
}

func TestChainPrefersNearDonors(t *testing.T) {
	c := newLineTest(t)
	list := func(rtt uint64, start, end uint32) string {
		key := testKey(t)
		h := c.hint(start, end)
		h.RTTMs = rtt
		if err := c.announce(key, h); err != nil {
			t.Fatal(err)
		}
		return nodeID(key)
	}
	// Whatever the donor IDs, the far pair comes second.
	far := []string{list(160, 0, 18), list(160, 18, 36)}
	near := []string{list(20, 0, 18), list(20, 18, 36)}
	first := c.askRoute("10.0.0.1", "")
	if got := stageIDs(first); !slices.Equal(got, near) {
		t.Fatalf("first route = %v, want %v", got, near)
	}
	if got := stageIDs(c.askRoute("10.0.0.2", "")); !slices.Equal(got, far) {
		t.Fatalf("second route = %v, want %v", got, far)
	}
	// A donor the requester leaves out is not used for its speed.
	c.leave(first.Ticket)
	if got := c.ask("10.0.0.3", "", near[0]); len(got.Stages) != 0 {
		t.Fatalf("got %v", stageIDs(got))
	}
}

func TestChainGivesAChatItsDonorsAgain(t *testing.T) {
	c := newChainTest(t)
	first, second := c.route(), c.route()
	ids := func(keys [2]ed25519.PrivateKey) []string {
		return []string{identity.NodeID(keys[0].Public().(ed25519.PublicKey)), identity.NodeID(keys[1].Public().(ed25519.PublicKey))}
	}
	ask := func(want, exclude []string) []string {
		t.Helper()
		again := []chainplan.Stage{{DonorID: want[0], Start: 0, End: 18}, {DonorID: want[1], Start: 18, End: 36}}
		resp, err := c.cli.Chain(context.Background(), testMan(), "", exclude, again, 0)
		if err != nil || len(resp.Stages) != 2 {
			t.Fatalf("%+v, %v", resp, err)
		}
		if err := c.cli.LeaveChain(context.Background(), testMan(), resp.Ticket); err != nil {
			t.Fatal(err)
		}
		return stageIDs(resp)
	}
	for _, want := range [][]string{ids(first), ids(second)} {
		if got := ask(want, nil); !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	if got := ask(ids(first), ids(first)[:1]); slices.Contains(got, ids(first)[0]) {
		t.Errorf("an excluded donor was used again: %v", got)
	}
	c.withdraw(first[0], true)
	if got := ask(ids(first), nil); slices.Contains(got, ids(first)[0]) {
		t.Errorf("a busy donor was given out: %v", got)
	}
}

func TestEarlierRoutesAreChecked(t *testing.T) {
	id := identity.NodeID(testKey(t).Public().(ed25519.PublicKey))
	stages := []chainplan.Stage{{DonorID: id, Start: 0, End: 4}, {DonorID: id, Start: 4, End: 8}}
	if got, err := parseStages(formatStages(stages)); err != nil || !slices.Equal(got, stages) {
		t.Errorf("%v, %v", got, err)
	}
	for _, bad := range []string{id, id + ":4", id + ":a-4", id + ":0--4", id + ":0-70000", "x:0-4", ":0-4", ",",
		strings.Repeat(","+id+":0-4", chainplan.MaxStages+1)[1:]} {
		if got, err := parseStages(bad); err == nil {
			t.Errorf("%q gave %v", bad, got)
		}
	}
}
