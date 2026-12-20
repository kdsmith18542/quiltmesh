package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func waitTrackerRoutes(t *testing.T, cli *tracker.Client, manifest string, want int) tracker.RouteResponse {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last tracker.RouteResponse
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		got, err := cli.Routes(ctx, manifest, "model")
		cancel()
		if err == nil {
			last = got
			if len(got.Routes) == want {
				return got
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("tracker routes = %+v err=%v, want %d", last, lastErr, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSharedRouteAnnouncerPublishesAndWithdraws(t *testing.T) {
	now := time.Now().UTC()
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.CPU.Enabled = true
	env.Resources.RAM.Enabled = true
	env.Resources.RAM.MaxBytes = 4 << 30
	env.LeaseMs = 5000
	gov, err := governor.New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	manifest := "man:" + strings.Repeat("a", 64)
	plan := &sharedDonorPlan{
		Manifest: manifest, ModelID: "m", RelayURL: "https://relay.example:443",
		RelayTicket: "relay-ticket-0123456789", SessionID: "session-donor-0001",
		Resource: governor.ResourceCPU, MaxContextTokens: 1024, MaxBatchTokens: 64,
		MaxBatchOutputTokens: 16,
	}
	tr := tracker.New(time.Hour, 1800)
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := tracker.NewClient(srv.URL, srv.Client())
	a := &sharedRouteAnnouncer{
		plan: plan, gov: gov, nodeKey: key, trackerURLs: []string{srv.URL},
		httpClient: srv.Client(), now: func() time.Time { return now },
		tick: 5 * time.Millisecond, ttl: time.Minute, refresh: time.Hour,
	}
	// Route hints are also directly gated by resource enablement.
	if _, ok := a.routeHint(env, now); !ok {
		t.Fatal("routeHint inactive despite enabled Shared CPU/RAM")
	}
	disabled := env
	disabled.Resources.CPU.Enabled = false
	if _, ok := a.routeHint(disabled, now); ok {
		t.Fatal("routeHint active with CPU disabled")
	}
	gpuPlan := *plan
	gpuPlan.Resource = governor.ResourceGPU
	gpuEnv := env
	gpuEnv.Resources.GPU.Enabled = true
	gpuEnv.Resources.GPU.VRAMBytes = 12345678
	gpuAnn := *a
	gpuAnn.plan = &gpuPlan
	hint, ok := gpuAnn.routeHint(gpuEnv, now)
	if !ok || hint.CapsClass != "gpu-small" || hint.MemoryBytes != 12345678 {
		t.Fatalf("gpu route hint = %+v ok=%v", hint, ok)
	}
	stagePlan := *plan
	stagePlan.Stage = "embed"
	stageAnn := *a
	stageAnn.plan = &stagePlan
	if hint, ok := stageAnn.routeHint(env, now); !ok || hint.Stage != "embed" {
		t.Fatalf("stage route hint = %+v ok=%v", hint, ok)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.run(ctx)
	got := waitTrackerRoutes(t, cli, manifest, 1)
	donorID := identity.NodeID(key.Public().(ed25519.PublicKey))
	signed := got.Routes[0]
	if err := tracker.VerifyRouteAnnounce(signed, now); err != nil {
		t.Fatalf("verify announced route: %v", err)
	}
	h := signed.Hint
	if h.DonorID != donorID || h.SessionID != plan.SessionID || h.CapsClass != "cpu-small" ||
		h.MemoryBytes != env.Resources.RAM.MaxBytes || h.ContextMax != 1024 || h.MaxBatch != 64 {
		t.Fatalf("announced hint = %+v", h)
	}

	// Leaving Shared mode withdraws the route hint promptly.
	off := env
	off.SharedMode = false
	if _, err := gov.ApplyUIUpdate(off, now); err != nil {
		t.Fatalf("disable Shared: %v", err)
	}
	waitTrackerRoutes(t, cli, manifest, 0)
	cancel()
	time.Sleep(20 * time.Millisecond)
}
