package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/linkspeed"
)

func TestLinkMeterPrefersTheSpeedsItIsGiven(t *testing.T) {
	l := newLinkMeter("", t.TempDir(), 0, 300)
	if l.uplink() != linkspeed.Assumed || l.downlink() != 300 {
		t.Fatalf("up %v, down %v", l.uplink(), l.downlink())
	}
}

// Nothing is sent until the PC may share, and a failure is not retried at once.
func TestKeepMeasuredWaitsUntilItMay(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	l := newLinkMeter(srv.URL, t.TempDir(), 0, 0)
	var may atomic.Bool
	go l.keepMeasured(t.Context(), 10*time.Millisecond, may.Load)
	time.Sleep(100 * time.Millisecond)
	if n := asked.Load(); n != 0 {
		t.Fatalf("asked %d times while sharing was off", n)
	}
	may.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for !l.Status().Failed && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	first := asked.Load()
	time.Sleep(100 * time.Millisecond)
	if n := asked.Load(); first == 0 || n != first {
		t.Fatalf("asked %d times, then %d", first, n)
	}
}
