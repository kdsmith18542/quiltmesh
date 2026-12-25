package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

func startEmbedDonor(t *testing.T, relayURL string, client *http.Client, sessionID, ticket, manifest, templateHash string,
	donorKey ed25519.PrivateKey, vec []float32) <-chan error {
	t.Helper()
	ch := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
			RelayURL: relayURL, RelayTicket: ticket, SessionID: sessionID,
			Role: relaywire.RoleDonor, Mode: sharedflow.ModeWhole, HTTP: client, Wait: 50 * time.Millisecond,
			IdentityKey: donorKey,
		})
		if err != nil {
			ch <- err
			return
		}
		defer peer.Close()
		_, err = sharednode.ServeEmbedDonor(ctx, peer, sharednode.EmbedDonor{
			Manifest: manifest, TemplateHash: templateHash,
			OutputDim: len(vec),
			Execute: sharednode.EmbedExecutorFunc(func(_ context.Context, _ string, tokens []uint64) ([]float32, error) {
				if len(tokens) == 0 {
					t.Error("empty input tokens")
				}
				return append([]float32(nil), vec...), nil
			}),
			DonorKey: donorKey,
		})
		ch <- err
	}()
	return ch
}

func TestRequestEmbedSharedAlternateDonorSpotCheck(t *testing.T) {
	cases := []struct {
		name        string
		alt         []float32
		wantOutcome string
		wantReason  string
	}{
		{
			name:        "q8 tolerance passes",
			alt:         []float32{0.9995, 0.0005, 0.01, -0.01},
			wantOutcome: "passed",
		},
		{
			name:        "divergence fails",
			alt:         []float32{0, 0, 1, 0},
			wantOutcome: "failed",
			wantReason:  "embedding_divergence",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
			ts := httptest.NewTLSServer(relay.Handler())
			defer ts.Close()
			defer relay.Close()
			now := time.Now().UTC().Truncate(time.Second)
			manifest := "man:" + strings.Repeat("a", 64)
			templateHash := "sha256:" + strings.Repeat("b", 64)
			_, keyA, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			_, keyB, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			donorA := testNodeID(keyA)
			donorB := testNodeID(keyB)
			const (
				ticketA  = "relay-ticket-embedspot-a"
				ticketB  = "relay-ticket-embedspot-b"
				sessionA = "session-embedspot-aaa"
				sessionB = "session-embedspot-bbb"
			)
			want := []float32{1, 0, 0.01, -0.01}
			routeA := spotRoute(ts.URL, ticketA, sessionA, donorA, manifest, now)
			routeB := spotRoute(ts.URL, ticketB, sessionB, donorB, manifest, now)
			donorACh := startEmbedDonor(t, ts.URL, ts.Client(), sessionA, ticketA, manifest, templateHash, keyA, want)
			donorBCh := startEmbedDonor(t, ts.URL, ts.Client(), sessionB, ticketB, manifest, templateHash, keyB, tc.alt)

			svc := testService(t)
			svc.HTTP = ts.Client()
			svc.Now = func() time.Time { return now }
			ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "embed-spot-ledger.json"), testNodeID(testKey(1)), reciprocity.Config{
				HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
				DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 8,
				Weights: map[string]float64{reciprocity.KindGenSteps: 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			svc.Ledger = ledger
			svc.SpotRoutes = func(_ context.Context, _, _, excludeDonor string, _ time.Time) ([]warmroute.RouteEntry, error) {
				return []warmroute.RouteEntry{routeA, routeB}, nil
			}
			results := make(chan audit.EmbedSpotResult, 2)
			rt, err := audit.NewEmbedSpotRuntime(audit.EmbedSpotRuntimeConfig{
				Replay:         svc.ReplayEmbedSpot,
				NewDonorLeases: 1,
				LeasePct:       100,
				Timeout:        5 * time.Second,
				MaxAttempts:    1,
				Now:            func() time.Time { return now },
				OnResult:       func(res audit.EmbedSpotResult) { results <- res },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			svc.EmbedSpot = rt

			resp, err := svc.RequestEmbedShared(context.Background(), EmbedRequest{
				Manifest: manifest, TemplateHash: templateHash,
				Input: []uint64{11, 22, 33}, MaxContext: 1024, DeadlineMs: 10000,
				OutputDim: 4, Routes: []warmroute.RouteEntry{routeA},
			})
			if err != nil {
				t.Fatalf("RequestEmbedShared: %v", err)
			}
			if resp.DonorID != donorA || resp.Dim != 4 || resp.Receipt == nil {
				t.Fatalf("response = %+v", resp)
			}
			select {
			case res := <-results:
				if res.Outcome != tc.wantOutcome || res.Reason != tc.wantReason ||
					res.Donor != donorA || res.ReplayDonor != donorB || res.Dim != 4 {
					t.Fatalf("spot result = %+v want %s/%s", res, tc.wantOutcome, tc.wantReason)
				}
				if tc.wantOutcome == "passed" && res.Cosine < 0.999 {
					t.Fatalf("cosine %v below gate", res.Cosine)
				}
				// Receipts never carry the vector.
				raw, _ := json.Marshal(res)
				if strings.Contains(string(raw), "0.01") || strings.Contains(string(raw), "Vector") {
					t.Fatalf("spot result leaked vector: %s", raw)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("embed spot result timed out")
			}
			if derr := <-donorACh; derr != nil {
				t.Fatalf("donor A: %v", derr)
			}
			if derr := <-donorBCh; derr != nil {
				t.Fatalf("donor B: %v", derr)
			}
			// Replay receipts are not applied; only the original donor is a peer.
			peers := svc.Ledger.Peers(now)
			if len(peers) != 1 || peers[0].NodeID != donorA {
				t.Fatalf("ledger peers after embed spot = %+v", peers)
			}
		})
	}
}
