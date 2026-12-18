package tracker

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func ticket(s string) json.RawMessage {
	return json.RawMessage(`{"id":"` + s + `","addrs":[]}`)
}

func testMan() string { return "man:" + strings.Repeat("a", 64) }

func TestAnnounceAndPeers(t *testing.T) {
	tr := New(time.Hour, 1800)
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	ctx := context.Background()
	man := testMan()

	// First announce returns no peers and registers the seeder.
	r1, err := cli.Announce(ctx, AnnounceRequest{Man: man, NodeID: "node-a", Have: "all", Ticket: ticket("a")})
	if err != nil {
		t.Fatal(err)
	}
	if len(r1.Peers) != 0 || r1.Interval != 1800 {
		t.Fatalf("first announce = %+v", r1)
	}
	// Second announce sees the first peer.
	r2, err := cli.Announce(ctx, AnnounceRequest{Man: man, NodeID: "node-b", Have: "all", Ticket: ticket("b")})
	if err != nil {
		t.Fatal(err)
	}
	if len(r2.Peers) != 1 || r2.Peers[0].NodeID != "node-a" || string(r2.Peers[0].Ticket) != string(ticket("a")) {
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
	if _, err := cli.Announce(ctx, AnnounceRequest{Man: "bad", Ticket: ticket("a")}); err == nil {
		t.Fatal("accepted bad manifest id")
	}
	if _, err := cli.Announce(ctx, AnnounceRequest{Man: testMan()}); err == nil {
		t.Fatal("accepted missing ticket")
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
	if _, err := cli.Announce(ctx, AnnounceRequest{Man: man, NodeID: "a", Ticket: ticket("a")}); err != nil {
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
