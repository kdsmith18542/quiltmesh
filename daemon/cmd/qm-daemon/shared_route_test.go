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

func waitTrackerRoutes(t *testing.T, cli *tracker.Client, manifest, stage string, want int) tracker.RouteResponse {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last tracker.RouteResponse
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		got, err := cli.Routes(ctx, manifest, stage)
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
	env.SharePct = 10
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
		MaxBatchOutputTokens: 16, MaxOutputTokens: 16, Stage: "layers-0",
		WeightsBytes: 4 << 20, KV: governor.KVConfig{Layers: 2, KVHeads: 2, HeadDim: 32, Dtype: "f16"},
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
	if hint, ok := a.routeHint(env, now); !ok || hint.Stage != "layers-0" {
		t.Fatalf("stage route hint = %+v ok=%v", hint, ok)
	}

	// The advertised memory is never more than 10% of the machine (64 GiB in
	// tests), whatever the envelope says.
	bigEnv := env
	bigEnv.Resources.RAM.MaxBytes = 32 << 30
	if hint, ok := a.routeHint(bigEnv, now); !ok || hint.MemoryBytes != uint64(64<<30)/10 {
		t.Fatalf("route hint memory above 10%% of machine: %+v ok=%v", hint, ok)
	}
	// A slice that does not fit inside the allowance is not advertised.
	hugePlan := *plan
	hugePlan.WeightsBytes = 8 << 30
	hugeAnn := *a
	hugeAnn.plan = &hugePlan
	if _, ok := hugeAnn.routeHint(env, now); ok {
		t.Fatal("route hint advertised for a slice above the memory allowance")
	}

	// Whole-model donating is maintainer-only and CPU-only.
	wholePlan := *plan
	wholePlan.Stage = ""
	wholeAnn := *a
	wholeAnn.plan = &wholePlan
	if _, ok := wholeAnn.routeHint(env, now); ok {
		t.Fatal("volunteer advertised a whole-model route")
	}
	maintEnv := env
	maintEnv.Operator = true
	if hint, ok := wholeAnn.routeHint(maintEnv, now); !ok || hint.Stage != "model" {
		t.Fatalf("maintainer whole-model route hint = %+v ok=%v", hint, ok)
	}
	maintGPU := wholePlan
	maintGPU.Resource = governor.ResourceGPU
	maintGPUAnn := *a
	maintGPUAnn.plan = &maintGPU
	maintGPUEnv := gpuEnv
	maintGPUEnv.Operator = true
	if _, ok := maintGPUAnn.routeHint(maintGPUEnv, now); ok {
		t.Fatal("maintainer advertised a GPU route")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.run(ctx)
	got := waitTrackerRoutes(t, cli, manifest, "layers-0", 1)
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
	waitTrackerRoutes(t, cli, manifest, "layers-0", 0)
	cancel()
	time.Sleep(20 * time.Millisecond)
}
