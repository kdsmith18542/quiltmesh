package sharednet

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
)

// Two requesters on one session would take each other's frames, so the relay
// serves only the one that claimed it.
func TestRelaySessionClaim(t *testing.T) {
	relay := NewRelay(RelayConfig{MaxWait: 20 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	open := func(role relaywire.Role, session string, exclusive bool) *Endpoint {
		t.Helper()
		claim := ""
		if exclusive {
			claim = NewClaim()
		}
		e, err := NewEndpoint(EndpointConfig{
			RelayURL: ts.URL, RelayTicket: "relay-ticket-claim-0001", SessionID: session,
			Role: role, HTTP: ts.Client(), Claim: claim,
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	ctx := context.Background()
	first := open(relaywire.RoleRequester, "session-claim-1", true)
	if err := first.Send(ctx, []byte("offer")); err != nil {
		t.Fatal(err)
	}
	donor := open(relaywire.RoleDonor, "session-claim-1", false)
	if err := donor.Send(ctx, []byte("reply")); err != nil {
		t.Fatalf("the other side is not affected: %v", err)
	}
	for _, exclusive := range []bool{true, false} {
		second := open(relaywire.RoleRequester, "session-claim-1", exclusive)
		if err := second.Send(ctx, []byte("intruder")); err == nil {
			t.Fatalf("second requester (exclusive=%v) could send", exclusive)
		}
		if frame, err := second.TryRecv(ctx); err == nil || frame != nil {
			t.Fatalf("second requester (exclusive=%v) got %q, %v", exclusive, frame, err)
		}
	}
	if frame, err := first.TryRecv(ctx); err != nil || string(frame) != "reply" {
		t.Fatalf("first requester got %q, %v", frame, err)
	}
	// Clients that claim nothing keep sharing a side, as before.
	for range 2 {
		if err := open(relaywire.RoleRequester, "session-claim-2", false).Send(ctx, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
}
