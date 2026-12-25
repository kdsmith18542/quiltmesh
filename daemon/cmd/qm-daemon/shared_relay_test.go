package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// switchedRelay is a relay whose proxy answers 502 while down is set.
func switchedRelay(t *testing.T) (srv *httptest.Server, down *atomic.Bool) {
	t.Helper()
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 200 * time.Millisecond})
	h := relay.Handler()
	down = new(atomic.Bool)
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { relay.Close(); srv.Close() })
	return srv, down
}

func TestPickRelay(t *testing.T) {
	a, aDown := switchedRelay(t)
	b, bDown := switchedRelay(t)
	// Test servers share one certificate, so one client reaches both.
	pick := func() string {
		return newDonorRelays(a.URL, []string{b.URL}).pick(context.Background(), a.Client())
	}
	if got := pick(); got != a.URL {
		t.Fatalf("picked %s with both up", got)
	}
	aDown.Store(true)
	if got := pick(); got != b.URL {
		t.Fatalf("picked %s with the first down", got)
	}
	bDown.Store(true)
	if got := pick(); got != a.URL {
		t.Fatalf("picked %s with both down", got)
	}
	if got := newDonorRelays(a.URL, nil).pick(context.Background(), a.Client()); got != a.URL {
		t.Fatalf("picked %s of one", got)
	}
}

func TestChainDonorMovesToTheBackupRelayAndBack(t *testing.T) {
	first, down := switchedRelay(t)
	plan := listedChainPlan()
	down.Store(true)
	l := startChainLoopOn(t, plan, func(backup string) donorRelays {
		return donorRelays{urls: []string{first.URL, backup}, returnEvery: 100 * time.Millisecond}
	})
	h := l.listed("")
	if h.RelayURL != l.relay.URL {
		t.Fatalf("listed on %s with the first relay down", h.RelayURL)
	}
	// A session that has a requester stays when the first relay is back.
	peer, answer := l.join(h, 12)
	if answer.Type != sharedproto.TypeStageAccept {
		t.Fatalf("answer = %+v", answer)
	}
	down.Store(false)
	time.Sleep(500 * time.Millisecond)
	if p := plan.Chain.state.get(); p != phaseServing {
		t.Fatalf("phase = %d while serving on the backup", p)
	}
	if err := peer.SendMessage(context.Background(), &sharedproto.Message{
		Type: sharedproto.TypeStageCancel, Lease: answer.Lease, Reason: "relay_lost",
	}); err != nil {
		t.Fatal(err)
	}
	back := l.listed(h.SessionID)
	if back.RelayURL != first.URL {
		t.Fatalf("listed on %s with the first relay back", back.RelayURL)
	}
}

func TestWaitingDonorReturnsToTheFirstRelay(t *testing.T) {
	first, down := switchedRelay(t)
	down.Store(true)
	l := startChainLoopOn(t, listedChainPlan(), func(backup string) donorRelays {
		return donorRelays{urls: []string{first.URL, backup}, returnEvery: 100 * time.Millisecond}
	})
	h := l.listed("")
	down.Store(false)
	if back := l.listed(h.SessionID); back.RelayURL != first.URL {
		t.Fatalf("listed on %s with the first relay back", back.RelayURL)
	}
}

func TestWaitingDonorLeavesADeadRelay(t *testing.T) {
	first, down := switchedRelay(t)
	l := startChainLoopOn(t, listedChainPlan(), func(backup string) donorRelays {
		return newDonorRelays(first.URL, []string{backup})
	})
	h := l.listed("")
	if h.RelayURL != first.URL {
		t.Fatalf("listed on %s with both relays up", h.RelayURL)
	}
	down.Store(true)
	start := time.Now()
	deadline := start.Add(40 * time.Second)
	for {
		got, err := l.rt.cli.Routes(context.Background(), l.plan.Manifest, "")
		if err == nil && len(got.Routes) == 1 && got.Routes[0].Hint.RelayURL == l.relay.URL {
			t.Logf("moved after %v", time.Since(start).Round(100*time.Millisecond))
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("still not on the backup relay")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
