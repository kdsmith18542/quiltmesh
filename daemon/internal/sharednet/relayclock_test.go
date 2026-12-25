package sharednet

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
)

func TestRelayClockBounds(t *testing.T) {
	for _, c := range []struct {
		off, want time.Duration
		skew      bool
	}{
		{30 * time.Second, 0, false},
		{-50 * time.Second, 0, false},
		{12 * time.Minute, 12 * time.Minute, false},
		{-12 * time.Minute, -12 * time.Minute, false},
		{2 * time.Hour, 0, true},
		{-2 * time.Hour, 0, true},
	} {
		got, err := applyRelayClockBounds(c.off)
		if c.skew != errors.Is(err, ErrClockSkew) || got != c.want {
			t.Errorf("bounds(%s) = %s, %v; want %s, skew=%v", c.off, got, err, c.want, c.skew)
		}
	}
}

// openPeersWithClocks opens a requester whose clock runs slow by lag and a
// donor with the real clock, both asking for the relay's clock or not.
func openPeersWithClocks(t *testing.T, lag time.Duration, relayClock bool, session string) error {
	t.Helper()
	relay := NewRelay(RelayConfig{MaxWait: 2 * time.Second})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	errs := make(chan error, 2)
	for _, role := range []relaywire.Role{relaywire.RoleRequester, relaywire.RoleDonor} {
		go func(role relaywire.Role) {
			now := time.Now
			if role == relaywire.RoleRequester {
				now = func() time.Time { return time.Now().Add(-lag) }
			}
			p, err := OpenPeer(ctx, PeerConfig{
				RelayURL: ts.URL, RelayTicket: netTicket, SessionID: session,
				Role: role, Mode: sharedflow.ModeWhole, HTTP: ts.Client(),
				IdentityKey: donorSide(role), PeerID: requesterSide(role),
				Wait: 50 * time.Millisecond, Now: now, RelayClock: relayClock,
			})
			if p != nil {
				p.Close()
			}
			errs <- err
		}(role)
	}
	var first error
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil && first == nil {
			first = err
			cancel() // the other side would otherwise wait for its peer
		}
	}
	return first
}

func TestRelayClockLetsSlowClockHandshake(t *testing.T) {
	if err := openPeersWithClocks(t, 12*time.Minute, false, "clock-local-only-1"); !errors.Is(err, ErrPeerRejected) {
		t.Fatalf("12 min slow without relay clock: err = %v, want ErrPeerRejected", err)
	}
	if err := openPeersWithClocks(t, 12*time.Minute, true, "clock-relay-time-1"); err != nil {
		t.Fatalf("12 min slow with relay clock: %v", err)
	}
	if err := openPeersWithClocks(t, 3*time.Hour, true, "clock-relay-time-2"); !errors.Is(err, ErrClockSkew) {
		t.Fatalf("3 h slow with relay clock: err = %v, want ErrClockSkew", err)
	}
}
