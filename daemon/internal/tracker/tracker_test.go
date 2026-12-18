package tracker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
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

func TestAnnounceRateLimitPerNode(t *testing.T) {
	tr := New(time.Hour, 1800)
	tr.announceBurst = 2
	tr.announceRate = 0.5
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return now }
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	ctx := context.Background()
	keyA := testKey(t)
	keyB := testKey(t)
	man := testMan()
	for i := 0; i < 2; i++ {
		if _, err := announce(ctx, t, cli, keyA, AnnounceRequest{Man: man, Ticket: ticket("a")}, now); err != nil {
			t.Fatalf("announce %d: %v", i, err)
		}
	}
	if _, err := announce(ctx, t, cli, keyA, AnnounceRequest{Man: man, Ticket: ticket("a")}, now); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("third announce error = %v, want rate limit", err)
	}
	// Another signed node has its own bucket.
	if _, err := announce(ctx, t, cli, keyB, AnnounceRequest{Man: man, Ticket: ticket("b")}, now); err != nil {
		t.Fatalf("other node rate limited: %v", err)
	}
	// Refill after time passes.
	now = now.Add(4 * time.Second)
	if _, err := announce(ctx, t, cli, keyA, AnnounceRequest{Man: man, Ticket: ticket("a")}, now); err != nil {
		t.Fatalf("refilled announce: %v", err)
	}
}

func TestTrackerCapacityLimits(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	tr := New(time.Hour, 1800)
	tr.maxPeersPerManifest = 2
	tr.maxManifests = 1
	tr.now = func() time.Time { return now }
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	ctx := context.Background()
	man := testMan()
	keyA, keyB, keyC, keyD := testKey(t), testKey(t), testKey(t), testKey(t)
	for i, k := range []ed25519.PrivateKey{keyA, keyB} {
		if _, err := announce(ctx, t, cli, k, AnnounceRequest{Man: man, Ticket: ticket(string(rune('a' + i)))}, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := announce(ctx, t, cli, keyC, AnnounceRequest{Man: man, Ticket: ticket("c")}, now); err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("overflow peer error = %v, want capacity error", err)
	}
	// Existing peer may update its ticket despite the manifest being full.
	if _, err := announce(ctx, t, cli, keyA, AnnounceRequest{Man: man, Ticket: ticket("a2")}, now); err != nil {
		t.Fatalf("existing peer update rejected: %v", err)
	}
	// A second manifest is rejected at maxManifests=1.
	otherMan := "man:" + strings.Repeat("b", 64)
	if _, err := announce(ctx, t, cli, keyD, AnnounceRequest{Man: otherMan, Ticket: ticket("d")}, now); err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("overflow manifest error = %v, want capacity error", err)
	}
}

func TestHealthAndStats(t *testing.T) {
	tr := New(time.Hour, 1800)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return now }
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
		t.Fatalf("healthz = %d %q", resp.StatusCode, body)
	}

	cli := NewClient(srv.URL, srv.Client())
	key := testKey(t)
	if _, err := announce(context.Background(), t, cli, key, AnnounceRequest{Man: testMan(), Ticket: ticket("a")}, now); err != nil {
		t.Fatal(err)
	}
	statsResp, err := srv.Client().Get(srv.URL + "/v0/stats")
	if err != nil {
		t.Fatal(err)
	}
	var st Stats
	if err := json.NewDecoder(statsResp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	statsResp.Body.Close()
	if st.Manifests != 1 || st.Peers != 1 || st.Nodes != 1 || st.Interval != 1800 || st.MaxPeersPerManifest != 1024 || st.MaxManifests != 10000 {
		t.Fatalf("stats = %+v", st)
	}
	if st.RateLimit.Burst != 10 || st.RateLimit.PerMinute != 12 {
		t.Fatalf("rate limit stats = %+v", st.RateLimit)
	}

	now = now.Add(2 * time.Hour)
	statsResp, err = srv.Client().Get(srv.URL + "/v0/stats")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewDecoder(statsResp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	statsResp.Body.Close()
	if st.Manifests != 0 || st.Peers != 0 || st.Nodes != 0 {
		t.Fatalf("expired stats = %+v", st)
	}
}
