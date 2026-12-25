package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

func spotRoute(relayURL, ticket, sessionID, donorID, manifest string, now time.Time) warmroute.RouteEntry {
	return warmroute.RouteEntry{
		Manifest: manifest, DonorID: donorID, Stage: "model",
		RelayURL: relayURL, RelayTicket: ticket, SessionID: sessionID,
		Loaded: true, MemoryBytes: 2048, ContextMax: 4096, MaxBatch: 8,
		RTTMs: 20, BandwidthMbps: 50,
		LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(2 * time.Minute),
	}
}

func startSpotWholeDonor(t *testing.T, relayURL string, client *http.Client, sessionID, ticket, manifest, templateHash string,
	donorKey ed25519.PrivateKey, tokens []uint64, topk []sharedproto.TopKEntry) <-chan error {
	t.Helper()
	ch := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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
		_, err = sharednode.ServeWholeDonor(ctx, peer, sharednode.WholeDonor{
			Manifest: manifest, TemplateHash: templateHash,
			Execute: sharednode.TokenLogprobExecutorFunc(func(ctx context.Context, lease string, input []uint64, maxTokens uint64) (sharednode.TokenLogprobOutput, error) {
				return sharednode.TokenLogprobOutput{
					Tokens: append([]uint64(nil), tokens...),
					TopK:   topk,
				}, nil
			}),
			MaxBatchTokens: 2,
			TopKWidth:      8,
			DonorKey:       donorKey,
		})
		ch <- err
	}()
	return ch
}

func spotTestTopK(tokens []uint64, delta int64) []sharedproto.TopKEntry {
	out := make([]sharedproto.TopKEntry, len(tokens))
	for i, tok := range tokens {
		out[i] = sharedproto.TopKEntry{
			Step: uint64(i), Tokens: []uint64{tok, tok + 1000},
			Logprobs: []int64{-1000 - int64(i)*100 + delta, -2000 - int64(i)*100 + delta},
		}
	}
	return out
}

func waitSpotResult(t *testing.T, ch <-chan audit.SpotResult) audit.SpotResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for spot-check result")
		return audit.SpotResult{}
	}
}

func TestRequestSharedSchedulesAndReplaysSpotCheckPass(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now()
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	donorAKey, donorBKey := testKey(20), testKey(30)
	donorA, donorB := testNodeID(donorAKey), testNodeID(donorBKey)
	tokens := []uint64{11, 22, 33}
	topk := spotTestTopK(tokens, 0)
	const (
		ticketA  = "relay-ticket-spot-a-0001"
		ticketB  = "relay-ticket-spot-b-0002"
		sessionA = "session-spot-aaaa0001"
		sessionB = "session-spot-bbbb0002"
	)
	routeA := spotRoute(ts.URL, ticketA, sessionA, donorA, manifest, now)
	routeB := spotRoute(ts.URL, ticketB, sessionB, donorB, manifest, now)
	donorACh := startSpotWholeDonor(t, ts.URL, ts.Client(), sessionA, ticketA, manifest, templateHash, donorAKey, tokens, topk)
	donorBCh := startSpotWholeDonor(t, ts.URL, ts.Client(), sessionB, ticketB, manifest, templateHash, donorBKey, tokens, topk)

	svc := testService(t)
	svc.HTTP = ts.Client()
	svc.Now = func() time.Time { return now }
	activityLog, err := activity.Open(filepath.Join(t.TempDir(), "activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc.Activity = activityLog
	results := make(chan audit.SpotResult, 1)
	runtime, err := audit.NewSpotRuntime(audit.SpotRuntimeConfig{
		Policy:      audit.DefaultSpotPolicy(),
		Replay:      svc.ReplaySpot,
		OnResult:    func(res audit.SpotResult) { results <- res },
		QueueSize:   4,
		MaxAttempts: 1,
		Timeout:     5 * time.Second,
		Tolerance:   audit.DefaultSpotLogprobDelta,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	svc.Spot = runtime
	svc.SpotRoutes = func(ctx context.Context, manifest, stage, excludeDonor string, now time.Time) ([]warmroute.RouteEntry, error) {
		return []warmroute.RouteEntry{routeA, routeB}, nil
	}
	promptTokens := []uint64{0xCAFEBABE, 0xFEEDFACE, 7}
	resp, err := svc.RequestShared(context.Background(), Request{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: promptTokens,
		MaxTokens: 32, MaxContext: 1024, DeadlineMs: 10000, Stage: "model",
		Sampling: Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7},
		Routes:   []warmroute.RouteEntry{routeA},
	})
	if err != nil {
		t.Fatalf("RequestShared: %v", err)
	}
	if resp.DonorID != donorA || len(resp.OutputTokens) != 3 || len(resp.TopK) != 3 ||
		resp.Receipt == nil || resp.Receipt.Credited <= 0 {
		t.Fatalf("response = %+v", resp)
	}
	result := waitSpotResult(t, results)
	if result.Outcome != "passed" || result.Reason != "" || result.Donor != donorA ||
		result.Lease != resp.LeaseID || result.ReplayDonor != donorB || !result.FullLease || !result.NewDonor ||
		result.CheckedSteps != 3 || result.Attempts != 1 {
		t.Fatalf("spot result = %+v", result)
	}
	if derr := <-donorACh; derr != nil {
		t.Fatalf("donor A: %v", derr)
	}
	if derr := <-donorBCh; derr != nil {
		t.Fatalf("donor B: %v", derr)
	}
	// Replay used a fresh conversation key but its receipt was not applied to
	// the local ledger (no double-counted credit); only the original donor is a
	// ledger peer.
	peers := svc.Ledger.Peers(now)
	if len(peers) != 1 || peers[0].NodeID != donorA {
		t.Fatalf("ledger peers after spot replay = %+v", peers)
	}
	stats := runtime.Stats()
	if stats.Scheduled != 1 || stats.Passed != 1 || stats.Failed != 0 || stats.Errors != 0 || stats.Queued != 0 || stats.Active != 0 {
		t.Fatalf("spot stats = %+v", stats)
	}
	rawResult, _ := json.Marshal(result)
	rawActivity, err := os.ReadFile(activityLog.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"3405691582", "4277009102", "cafebabe", "feedface"} {
		if strings.Contains(strings.ToLower(string(rawResult)), needle) || strings.Contains(strings.ToLower(string(rawActivity)), needle) {
			t.Fatalf("spot metadata leaked prompt data %q", needle)
		}
	}
}

func TestRequestSharedSpotCheckFailureVoidsLease(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now()
	manifest := "man:" + strings.Repeat("c", 64)
	templateHash := "sha256:" + strings.Repeat("d", 64)
	donorAKey, donorBKey := testKey(40), testKey(50)
	donorA, donorB := testNodeID(donorAKey), testNodeID(donorBKey)
	tokens := []uint64{11, 22, 33}
	topkA := spotTestTopK(tokens, 0)
	// Donor B returns a different top token on every step.
	topkB := spotTestTopK([]uint64{99, 98, 97}, 0)
	const (
		ticketA  = "relay-ticket-spot-a-0003"
		ticketB  = "relay-ticket-spot-b-0004"
		sessionA = "session-spot-cccc0003"
		sessionB = "session-spot-dddd0004"
	)
	routeA := spotRoute(ts.URL, ticketA, sessionA, donorA, manifest, now)
	routeB := spotRoute(ts.URL, ticketB, sessionB, donorB, manifest, now)
	donorACh := startSpotWholeDonor(t, ts.URL, ts.Client(), sessionA, ticketA, manifest, templateHash, donorAKey, tokens, topkA)
	donorBCh := startSpotWholeDonor(t, ts.URL, ts.Client(), sessionB, ticketB, manifest, templateHash, donorBKey, tokens, topkB)

	svc := testService(t)
	svc.HTTP = ts.Client()
	svc.Now = func() time.Time { return now }
	results := make(chan audit.SpotResult, 1)
	runtime, err := audit.NewSpotRuntime(audit.SpotRuntimeConfig{
		Policy: audit.DefaultSpotPolicy(), Replay: svc.ReplaySpot,
		OnResult: func(res audit.SpotResult) {
			if res.Outcome == "failed" {
				_ = svc.Ledger.VoidLease(res.Lease)
			}
			results <- res
		},
		QueueSize: 4, MaxAttempts: 1, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	svc.Spot = runtime
	svc.SpotRoutes = func(ctx context.Context, manifest, stage, excludeDonor string, now time.Time) ([]warmroute.RouteEntry, error) {
		return []warmroute.RouteEntry{routeA, routeB}, nil
	}
	resp, err := svc.RequestShared(context.Background(), Request{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{1, 2, 3},
		MaxTokens: 32, MaxContext: 1024, DeadlineMs: 10000, Stage: "model",
		Routes: []warmroute.RouteEntry{routeA},
	})
	if err != nil {
		t.Fatalf("RequestShared: %v", err)
	}
	if resp.DonorID != donorA {
		t.Fatalf("request donor = %s", resp.DonorID)
	}
	result := waitSpotResult(t, results)
	if result.Outcome != "failed" || result.Reason != "top_token_mismatch" ||
		result.Donor != donorA || result.ReplayDonor != donorB || result.Lease != resp.LeaseID {
		t.Fatalf("failed spot result = %+v", result)
	}
	if !svc.Ledger.LeaseVoided(resp.LeaseID) || svc.Ledger.VoidedLeaseCount() != 1 {
		t.Fatalf("lease %s not voided after spot failure (voided=%d)", resp.LeaseID, svc.Ledger.VoidedLeaseCount())
	}
	if derr := <-donorACh; derr != nil {
		t.Fatalf("donor A: %v", derr)
	}
	if derr := <-donorBCh; derr != nil {
		t.Fatalf("donor B: %v", derr)
	}
}

func TestRequestSharedSpotCheckUsesAlternateDonorAndNoTopKIsSkipped(t *testing.T) {
	// No TopK from the original donor means no spot job is scheduled.
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now()
	manifest := "man:" + strings.Repeat("e", 64)
	templateHash := "sha256:" + strings.Repeat("f", 64)
	donorAKey := testKey(60)
	donorA := testNodeID(donorAKey)
	const (
		ticketA  = "relay-ticket-spot-a-0005"
		sessionA = "session-spot-eeee0005"
	)
	routeA := spotRoute(ts.URL, ticketA, sessionA, donorA, manifest, now)
	donorACh := startSpotWholeDonor(t, ts.URL, ts.Client(), sessionA, ticketA, manifest, templateHash, donorAKey, []uint64{11, 22}, nil)
	svc := testService(t)
	svc.HTTP = ts.Client()
	svc.Now = func() time.Time { return now }
	results := make(chan audit.SpotResult, 1)
	runtime, err := audit.NewSpotRuntime(audit.SpotRuntimeConfig{
		Policy: audit.DefaultSpotPolicy(), Replay: svc.ReplaySpot,
		OnResult:  func(res audit.SpotResult) { results <- res },
		QueueSize: 4, MaxAttempts: 1, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	svc.Spot = runtime
	svc.SpotRoutes = func(ctx context.Context, manifest, stage, excludeDonor string, now time.Time) ([]warmroute.RouteEntry, error) {
		return nil, ErrNoRoute
	}
	resp, err := svc.RequestShared(context.Background(), Request{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{1, 2},
		MaxTokens: 32, MaxContext: 1024, DeadlineMs: 10000, Stage: "model",
		Routes: []warmroute.RouteEntry{routeA},
	})
	if err != nil || resp == nil || len(resp.OutputTokens) != 2 {
		t.Fatalf("request response = %+v err=%v", resp, err)
	}
	if stats := runtime.Stats(); stats.Scheduled != 0 || stats.Passed != 0 || stats.Failed != 0 {
		t.Fatalf("no-topk request scheduled spot check: %+v", stats)
	}
	if derr := <-donorACh; derr != nil {
		t.Fatalf("donor A: %v", derr)
	}

	// With TopK but no alternate donor, replay is unavailable and does not
	// count as a failure/lease void.
	relay2 := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts2 := httptest.NewTLSServer(relay2.Handler())
	defer ts2.Close()
	defer relay2.Close()
	routeA2 := spotRoute(ts2.URL, "relay-ticket-spot-a-0006", "session-spot-ffff0006", donorA, manifest, now)
	topk := spotTestTopK([]uint64{11, 22}, 0)
	donorA2Ch := startSpotWholeDonor(t, ts2.URL, ts2.Client(), "session-spot-ffff0006", "relay-ticket-spot-a-0006", manifest, templateHash, donorAKey, []uint64{11, 22}, topk)
	svc2 := testService(t)
	svc2.HTTP = ts2.Client()
	svc2.Now = func() time.Time { return now }
	runtime2, err := audit.NewSpotRuntime(audit.SpotRuntimeConfig{
		Policy: audit.DefaultSpotPolicy(), Replay: svc2.ReplaySpot,
		OnResult:  func(res audit.SpotResult) { results <- res },
		QueueSize: 4, MaxAttempts: 1, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime2.Close()
	svc2.Spot = runtime2
	svc2.SpotRoutes = func(ctx context.Context, manifest, stage, excludeDonor string, now time.Time) ([]warmroute.RouteEntry, error) {
		return []warmroute.RouteEntry{routeA2}, nil
	}
	resp2, err := svc2.RequestShared(context.Background(), Request{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{1, 2},
		MaxTokens: 32, MaxContext: 1024, DeadlineMs: 10000, Stage: "model",
		Routes: []warmroute.RouteEntry{routeA2},
	})
	if err != nil || resp2 == nil {
		t.Fatalf("second request = %+v err=%v", resp2, err)
	}
	res := waitSpotResult(t, results)
	if res.Outcome != "error" || res.Reason != "replay_unavailable" || res.Donor != donorA || res.ReplayDonor != "" {
		t.Fatalf("unavailable replay result = %+v", res)
	}
	if svc2.Ledger.LeaseVoided(resp2.LeaseID) {
		t.Fatal("replay_unavailable error must not void the original lease")
	}
	if derr := <-donorA2Ch; derr != nil {
		t.Fatalf("donor A2: %v", derr)
	}
}
