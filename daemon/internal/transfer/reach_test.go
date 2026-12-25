package transfer

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTicketReachAndExternalAddr(t *testing.T) {
	home := json.RawMessage(`{"id":"abc","addrs":[{"Ip":"127.0.0.1:4000"},{"Ip":"192.168.1.9:4000"},{"Ip":"[fe80::1]:4000"}]}`)
	if got := ticketReach(home, true); got != SeedReachHome {
		t.Fatalf("home ticket reach = %q", got)
	}
	ext := netip.MustParseAddrPort("8.8.4.4:5000")
	out := withExternalAddr(home, &ext)
	if ticketReach(out, false) != SeedReachPublic || !strings.Contains(string(out), `{"Ip":"8.8.4.4:5000"}`) || !strings.Contains(string(out), `"id":"abc"`) {
		t.Fatalf("ticket with external address = %s", out)
	}
	if again := withExternalAddr(out, &ext); string(again) != string(out) {
		t.Fatalf("address added twice: %s", again)
	}
	if got := withExternalAddr(home, nil); string(got) != string(home) {
		t.Fatalf("ticket changed without an external address: %s", got)
	}
	for ticket, want := range map[string]string{
		`{"addrs":[{"Ip":"[2606:4700::1]:4000"}]}`:       SeedReachPublic,
		`{"addrs":[{"Relay":"https://relay.example/"}]}`: SeedReachPublic,
		`{"addrs":[{"Ip":"100.64.1.2:4000"}]}`:           SeedReachHome,
		`{"addrs":[]}`:                                   SeedReachHome,
		`not json`:                                       "",
	} {
		if got := ticketReach(json.RawMessage(ticket), true); got != want {
			t.Errorf("reach of %s = %q, want %q", ticket, got, want)
		}
	}
}

// The router opens a port after the first announce; the tracker must then get
// the public address, without waiting for the next interval.
func TestRouterPortIsAnnounced(t *testing.T) {
	var mu sync.Mutex
	var tickets []string
	svc, st := newSeedStatusService(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Ticket json.RawMessage `json:"ticket"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		tickets = append(tickets, string(req.Ticket))
		mu.Unlock()
		okTracker(w, r)
	}, true)
	enableSeeding(svc, st)
	got := waitSeedStatus(t, svc, func(s SeedStatus) bool { return s.LastAnnounce != nil && s.Seeding == 1 })
	if got.Reach != SeedReachHome {
		t.Fatalf("reach before the router answers = %q", got.Reach)
	}
	svc.sidecar.setExternal("10.0.0.5:7000") // a router behind another router
	if got := svc.SeedStatus().Reach; got != SeedReachBlocked {
		t.Fatalf("reach with a private external address = %q", got)
	}
	svc.sidecar.setExternal("8.8.4.4:7000")
	waitSeedStatus(t, svc, func(s SeedStatus) bool { return s.Reach == SeedReachPublic })
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc.reannounceDue()
		mu.Lock()
		last := tickets[len(tickets)-1]
		mu.Unlock()
		if strings.Contains(last, "8.8.4.4:7000") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("public address never announced: %v", tickets)
		}
		time.Sleep(20 * time.Millisecond)
	}
	svc.sidecar.setExternal("")
	waitSeedStatus(t, svc, func(s SeedStatus) bool { return s.Reach == SeedReachHome })
}

// A relay in the ticket counts only while it is connected.
func TestTicketReachNeedsConnectedRelay(t *testing.T) {
	ticket := json.RawMessage(`{"addrs":[{"Relay":"https://relay.example/"},{"Ip":"192.168.1.9:4000"}]}`)
	if got := ticketReach(ticket, false); got != SeedReachHome {
		t.Fatalf("reach with the relay down = %q", got)
	}
	if got := ticketReach(ticket, true); got != SeedReachPublic {
		t.Fatalf("reach with the relay up = %q", got)
	}
}

func TestSidecarReportsExternalAddr(t *testing.T) {
	var ev sidecarEvent
	if err := json.Unmarshal([]byte(`{"ev":"external_addr","addr":"8.8.4.4:7000"}`), &ev); err != nil || ev.Addr != "8.8.4.4:7000" {
		t.Fatalf("event = %+v, %v", ev, err)
	}
}
