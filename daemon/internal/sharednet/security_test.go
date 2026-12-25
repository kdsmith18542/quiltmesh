package sharednet

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
)

// Session IDs and tickets are listed publicly, so anyone can answer on a
// donor's session. The requester must notice before it sends anything.
func TestRequesterRefusesAnyoneButItsDonor(t *testing.T) {
	_, strangerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	intro := func(session string, sign ed25519.PrivateKey) *relaywire.Introduce {
		kp, err := relaywire.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		in, err := relaywire.NewIntroduce(session, netTicket, kp, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if sign != nil {
			if err := in.Sign(sign); err != nil {
				t.Fatal(err)
			}
		}
		return in
	}
	swapped := intro("session-imposter-3", peerKey)
	swapped.PublicKey = intro("session-imposter-3", nil).PublicKey
	for i, c := range []struct {
		name  string
		intro *relaywire.Introduce
		ok    bool
	}{
		{"unsigned", intro("session-imposter-0", nil), false},
		{"signed by someone else", intro("session-imposter-1", strangerKey), false},
		{"signed for another session", intro("session-imposter-9", peerKey), false},
		{"the donor's signature on another key", swapped, false},
		{"the donor", intro("session-imposter-4", peerKey), true},
	} {
		relay := NewRelay(RelayConfig{MaxWait: 20 * time.Millisecond})
		ts := httptest.NewTLSServer(relay.Handler())
		session := "session-imposter-" + strconv.Itoa(i)
		other, err := NewEndpoint(EndpointConfig{RelayURL: ts.URL, RelayTicket: netTicket, SessionID: session,
			Role: relaywire.RoleDonor, HTTP: ts.Client()})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := relaywire.EncodeIntroduce(c.intro)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := other.Send(ctx, raw); err != nil {
			t.Fatal(err)
		}
		peer, err := OpenPeer(ctx, PeerConfig{RelayURL: ts.URL, RelayTicket: netTicket, SessionID: session,
			Role: relaywire.RoleRequester, Mode: sharedflow.ModeWhole, HTTP: ts.Client(),
			PeerID: requesterSide(relaywire.RoleRequester)})
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrPeerRejected)) {
			t.Errorf("%s: %v", c.name, err)
		}
		if peer != nil {
			peer.Close()
		}
		cancel()
		ts.Close()
		relay.Close()
	}
}

func TestPeersMustProveOrCheckTheDonor(t *testing.T) {
	for _, role := range []relaywire.Role{relaywire.RoleRequester, relaywire.RoleDonor} {
		_, err := OpenPeer(context.Background(), PeerConfig{RelayURL: "https://relay.example", RelayTicket: netTicket,
			SessionID: "session-unproven", Role: role, Mode: sharedflow.ModeWhole})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: %v", role, err)
		}
	}
}
