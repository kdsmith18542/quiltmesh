package sharednet

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func waitRelayRTT(t *testing.T, client *http.Client, url string) time.Duration {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if rtt := RelayRTT(client, url); rtt > 0 {
			return rtt
		}
	}
	t.Fatal("no round trip was measured")
	return 0
}

func TestRelayRTTLeavesOutTheFirstRequest(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if n.Add(1) == 1 {
			time.Sleep(400 * time.Millisecond)
		} else {
			time.Sleep(30 * time.Millisecond)
		}
	}))
	defer srv.Close()
	if rtt := RelayRTT(srv.Client(), srv.URL); rtt != 0 {
		t.Fatalf("first call = %v, want 0 at once", rtt)
	}
	if rtt := waitRelayRTT(t, srv.Client(), srv.URL); rtt < 30*time.Millisecond || rtt > 300*time.Millisecond {
		t.Fatalf("round trip = %v", rtt)
	}
	for range 10 {
		RelayRTT(srv.Client(), srv.URL)
	}
	time.Sleep(50 * time.Millisecond)
	if got := n.Load(); got != relayRTTProbes {
		t.Fatalf("%d requests, want %d: a measurement is kept", got, relayRTTProbes)
	}
}

func TestRelayRTTOfARelayThatIsGone(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	for range 5 {
		if rtt := RelayRTT(srv.Client(), srv.URL); rtt != 0 {
			t.Fatalf("round trip = %v", rtt)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
