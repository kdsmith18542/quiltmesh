package chain

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagelink"
)

type end struct {
	ep   *sharednet.Endpoint
	sess *relaywire.Session
	err  error
}

func testRelay(t *testing.T) func(session string, role relaywire.Role) sharednet.EndpointConfig {
	t.Helper()
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: time.Second})
	ts := httptest.NewTLSServer(relay.Handler())
	t.Cleanup(func() { relay.Close(); ts.Close() })
	return func(session string, role relaywire.Role) sharednet.EndpointConfig {
		return sharednet.EndpointConfig{
			RelayURL: ts.URL, RelayTicket: "chain-ticket", SessionID: session,
			Role: role, HTTP: ts.Client(), Wait: 50 * time.Millisecond,
		}
	}
}

func key(t *testing.T) *relaywire.KeyPair {
	t.Helper()
	k, err := relaywire.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// openBoth opens the two ends of a link; each side expects the given peer key.
func openBoth(t *testing.T, cfg func(string, relaywire.Role) sharednet.EndpointConfig, session string,
	ak, bk *relaywire.KeyPair, aExpects, bExpects []byte) (a, b end) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	done := make(chan end, 1)
	go func() {
		ep, s, err := OpenLink(ctx, cfg(session, relaywire.RoleDonor), bk, bExpects)
		done <- end{ep, s, err}
	}()
	a.ep, a.sess, a.err = OpenLink(ctx, cfg(session, relaywire.RoleRequester), ak, aExpects)
	return a, <-done
}

func TestOpenLinkRejectsSubstitutedKey(t *testing.T) {
	cfg := testRelay(t)
	ak, bk, mallory := key(t), key(t), key(t)
	// b's signed key is bk, but the key that arrives through the relay is mallory's.
	a, _ := openBoth(t, cfg, "chain-swap-1", ak, mallory, bk.PublicKey(), ak.PublicKey())
	if !errors.Is(a.err, sharednet.ErrPeerRejected) {
		t.Fatalf("err = %v, want ErrPeerRejected", a.err)
	}
}

func TestOpenLinkRequiresAPeerKey(t *testing.T) {
	cfg := testRelay(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, _, err := OpenLink(ctx, cfg("chain-nokey-1", relaywire.RoleDonor), key(t), nil); !errors.Is(err, sharednet.ErrInvalidConfig) {
		t.Fatalf("err = %v, want ErrInvalidConfig", err)
	}
}

func TestOpenLinkCarriesBytes(t *testing.T) {
	cfg := testRelay(t)
	ak, bk := key(t), key(t)
	a, b := openBoth(t, cfg, "chain-bytes-1", ak, bk, bk.PublicKey(), ak.PublicKey())
	if a.err != nil || b.err != nil {
		t.Fatalf("open: %v / %v", a.err, b.err)
	}
	aApp, aLink := net.Pipe()
	bApp, bLink := net.Pipe()
	defer aApp.Close()
	defer bApp.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = stagelink.Pump(ctx, aLink, a.ep, a.sess, stagelink.Options{}) }()
	go func() { _ = stagelink.Pump(ctx, bLink, b.ep, b.sess, stagelink.Options{}) }()
	go func() { _, _ = aApp.Write([]byte("activations")) }()
	got := make([]byte, len("activations"))
	_ = bApp.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(bApp, got); err != nil || string(got) != "activations" {
		t.Fatalf("got %q, %v", got, err)
	}
}
