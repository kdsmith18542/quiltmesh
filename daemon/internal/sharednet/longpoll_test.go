package sharednet

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
)

func TestDefaultLongPollFitsTheResendWindow(t *testing.T) {
	if got := tryTime + 2*defaultWait; got >= resendFor {
		t.Fatalf("default long poll %v with try time %v leaves no retry inside %v (first try ends at %v)",
			defaultWait, tryTime, resendFor, got)
	}
	if maxWait < defaultWait {
		t.Fatalf("max wait %v is below default %v", maxWait, defaultWait)
	}
	var waits []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		waits = append(waits, r.Header.Get(HeaderWaitMs))
		return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})}
	ep, err := NewEndpoint(EndpointConfig{
		RelayURL: "https://relay.example", RelayTicket: netTicket, SessionID: netSession,
		Role: relaywire.RoleDonor, HTTP: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ep.wait != defaultWait {
		t.Fatalf("default endpoint wait = %v, want %v", ep.wait, defaultWait)
	}
	raw, err := ep.recvOnce(context.Background(), ep.wait)
	if err != nil || raw != nil {
		t.Fatalf("empty fetch = %x, %v; want nil, nil", raw, err)
	}
	if len(waits) != 1 || waits[0] != strconv.FormatInt(defaultWait.Milliseconds(), 10) {
		t.Fatalf("wait headers = %v, want [%d]", waits, defaultWait.Milliseconds())
	}
}
