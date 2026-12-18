package tracker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

func ticket(s string) json.RawMessage {
	return json.RawMessage(`{"id":"` + s + `","addrs":[]}`)
}

func testMan() string { return "man:" + strings.Repeat("a", 64) }

func testKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func announce(ctx context.Context, t *testing.T, cli *Client, priv ed25519.PrivateKey, req AnnounceRequest, now time.Time) (Response, error) {
	t.Helper()
	signed, err := SignAnnounce(req, priv, now)
	if err != nil {
		t.Fatal(err)
	}
	return cli.Announce(ctx, signed)
}

func TestAnnounceAndPeers(t *testing.T) {
	tr := New(time.Hour, 1800)
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	ctx := context.Background()
	man := testMan()

	keyA, keyB := testKey(t), testKey(t)
	nodeA := identity.NodeID(keyA.Public().(ed25519.PublicKey))
	// First announce returns no peers and registers the seeder.
	r1, err := announce(ctx, t, cli, keyA, AnnounceRequest{Man: man, Have: "all", Ticket: ticket("a")}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(r1.Peers) != 0 || r1.Interval != 1800 {
		t.Fatalf("first announce = %+v", r1)
	}
	// Second announce sees the first peer.
	r2, err := announce(ctx, t, cli, keyB, AnnounceRequest{Man: man, Have: "all", Ticket: ticket("b")}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(r2.Peers) != 1 || r2.Peers[0].NodeID != nodeA || string(r2.Peers[0].Ticket) != string(ticket("a")) {
		t.Fatalf("second announce peers = %+v", r2.Peers)
	}
	// GET lookup returns both.
	p, err := cli.Peers(ctx, man)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Peers) != 2 {
		t.Fatalf("peers = %+v", p.Peers)
	}
	// Manifest keys are isolated.
	other := "man:" + strings.Repeat("b", 64)
	p2, err := cli.Peers(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if len(p2.Peers) != 0 {
		t.Fatalf("other manifest peers = %+v", p2.Peers)
	}
}

func TestRejectsBadRequests(t *testing.T) {
	tr := New(time.Hour, 1800)
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	ctx := context.Background()
	key := testKey(t)
	now := time.Now()
	if _, err := announce(ctx, t, cli, key, AnnounceRequest{Man: "bad", Ticket: ticket("a")}, now); err == nil {
		t.Fatal("accepted bad manifest id")
	}
	if _, err := announce(ctx, t, cli, key, AnnounceRequest{Man: testMan()}, now); err == nil {
		t.Fatal("accepted missing ticket")
	}
	if _, err := cli.Announce(ctx, AnnounceRequest{Man: testMan(), NodeID: "node-a", Ticket: ticket("a")}); err == nil {
		t.Fatal("accepted unsigned announce")
	}
	signed, err := SignAnnounce(AnnounceRequest{Man: testMan(), Ticket: ticket("a")}, key, now)
	if err != nil {
		t.Fatal(err)
	}
	tampered := signed
	tampered.Ticket = ticket("evil")
	if _, err := cli.Announce(ctx, tampered); err == nil {
		t.Fatal("accepted tampered announce ticket")
	}
	other := testKey(t)
	wrongNode := signed
	wrongNode.NodeID = identity.NodeID(other.Public().(ed25519.PublicKey))
	if _, err := cli.Announce(ctx, wrongNode); err == nil {
		t.Fatal("accepted announce with swapped node id")
	}
	stale, err := SignAnnounce(AnnounceRequest{Man: testMan(), Ticket: ticket("a")}, key, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Announce(ctx, stale); err == nil {
		t.Fatal("accepted stale announce")
	}
	if _, err := cli.Peers(ctx, "bad"); err == nil {
		t.Fatal("accepted bad manifest lookup")
	}
}

func TestExpiry(t *testing.T) {
	tr := New(time.Minute, 1800)
	now := time.Now()
	tr.now = func() time.Time { return now }
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	ctx := context.Background()
	man := testMan()
	key := testKey(t)
	if _, err := announce(ctx, t, cli, key, AnnounceRequest{Man: man, Ticket: ticket("a")}, now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	p, err := cli.Peers(ctx, man)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Peers) != 0 {
		t.Fatalf("expired peer still listed: %+v", p.Peers)
	}
}
