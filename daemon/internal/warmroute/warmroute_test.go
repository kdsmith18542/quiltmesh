package warmroute

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

const (
	wMan    = "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wTicket = "relay-ticket-0123456789"
)

func donorID(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return identity.NodeID(pub)
}

func route(now time.Time, donor, stage string, loaded bool, mem uint64, rtt uint64, bw float64) RouteEntry {
	return RouteEntry{
		Manifest: wMan, DonorID: donor, RelayURL: "https://relay.example:443", RelayTicket: wTicket,
		Stage: stage, Loaded: loaded, MemoryBytes: mem, ContextMax: 8192, MaxBatch: 8,
		RTTMs: rtt, BandwidthMbps: bw, LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(time.Minute),
	}
}

func TestWholeRouteSelectionRelayOnlyAndFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	d1, d2, d3, d4 := donorID(t), donorID(t), donorID(t), donorID(t)
	req := PlanRequest{Manifest: wMan, Mode: ModeWhole, Stages: []StageRequirement{{ID: "model", MemoryBytes: 1000, ContextLen: 4096, Batch: 4}}}
	good := route(now, d1, "model", false, 2000, 40, 20)
	loaded := route(now, d2, "model", true, 2000, 80, 10)
	tooSmall := route(now, d3, "model", true, 500, 5, 100)
	direct := route(now, d4, "model", true, 4000, 1, 100)
	direct.Direct = true
	expiredLease := route(now, d1, "model", true, 4000, 1, 100)
	expiredLease.LeaseExpires = now
	missingTicket := route(now, d1, "model", true, 4000, 1, 100)
	missingTicket.RelayTicket = ""
	plan, err := Build(req, []RouteEntry{good, loaded, tooSmall, direct, expiredLease, missingTicket}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Routes) != 1 || plan.Routes[0].Entry.DonorID != d2 || plan.Routes[0].Entry.Direct {
		t.Fatalf("plan chose %+v, want loaded donor %s", plan.Routes, d2)
	}
	if err := plan.Recheck(now); err != nil {
		t.Fatalf("plan recheck: %v", err)
	}
	// Direct-only/missing-relay/too-small candidates fail closed (no route).
	noRouteReq := req
	noRouteReq.Stages[0].MemoryBytes = 999999
	if _, err := Build(noRouteReq, []RouteEntry{good}, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("no route error = %v", err)
	}
	if _, err := Build(req, []RouteEntry{direct}, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("direct-only error = %v", err)
	}
	if _, err := Build(req, []RouteEntry{missingTicket}, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("missing-ticket error = %v", err)
	}
	// Invalid manifests/stages/modes fail closed without echoing values.
	for name, bad := range map[string]PlanRequest{
		"bad man":   {Manifest: "bad", Mode: ModeWhole, Stages: req.Stages},
		"bad mode":  {Manifest: wMan, Mode: "direct", Stages: req.Stages},
		"no stages": {Manifest: wMan, Mode: ModeWhole},
		"bad stage": {Manifest: wMan, Mode: ModeWhole, Stages: []StageRequirement{{ID: "bad stage"}}},
		"whole two": {Manifest: wMan, Mode: ModeWhole, Stages: []StageRequirement{{ID: "a"}, {ID: "b"}}},
		"edge bad":  {Manifest: wMan, Mode: ModePipeline, Stages: []StageRequirement{{ID: "a"}, {ID: "b"}}, Edges: [][2]string{{"a", "missing"}}},
	} {
		if _, err := Build(bad, []RouteEntry{good}, now); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s error = %v", name, err)
		}
	}
}

func TestPipelinePlacementDistinctAndAdjacentConstraints(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	d1, d2, d3 := donorID(t), donorID(t), donorID(t)
	req := PlanRequest{
		Manifest: wMan, Mode: ModePipeline,
		Stages: []StageRequirement{
			{ID: "embed", MemoryBytes: 100, ContextLen: 1024, Batch: 2},
			{ID: "layer-0", MemoryBytes: 100, ContextLen: 1024, Batch: 2},
			{ID: "layer-1", MemoryBytes: 100, ContextLen: 1024, Batch: 2},
		},
		Edges: [][2]string{{"embed", "layer-0"}, {"layer-0", "layer-1"}},
	}
	// Only two donors can serve embed+layer0 (both cheap), third for layer1;
	// adjacency forbids reusing layer0 donor for layer1.
	entries := []RouteEntry{
		route(now, d1, "embed", true, 500, 10, 20),
		route(now, d2, "embed", true, 500, 10, 20),
		route(now, d1, "layer-0", true, 500, 10, 20),
		route(now, d2, "layer-0", true, 500, 10, 20),
		route(now, d1, "layer-1", false, 500, 5, 20),
		route(now, d2, "layer-1", false, 500, 5, 20),
		route(now, d3, "layer-1", false, 500, 15, 20),
	}
	plan, err := Build(req, entries, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Routes) != 3 {
		t.Fatalf("pipeline routes = %+v", plan.Routes)
	}
	seen := map[string]bool{}
	for _, r := range plan.Routes {
		if seen[r.Entry.DonorID] {
			t.Fatalf("pipeline reused donor %s: %+v", r.Entry.DonorID, plan.Routes)
		}
		seen[r.Entry.DonorID] = true
	}
	byStage := map[string]string{}
	for _, r := range plan.Routes {
		byStage[r.Stage] = r.Entry.DonorID
	}
	if byStage["embed"] == byStage["layer-0"] || byStage["layer-0"] == byStage["layer-1"] {
		t.Fatalf("adjacent stages share donor: %v", byStage)
	}
	// Removing third donor makes distinct 3-stage placement impossible.
	trimmed := entries[:6]
	if _, err := Build(req, trimmed, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("insufficient donors error = %v", err)
	}
}

func TestWarmRouteCacheTTLRecheckAndDrop(t *testing.T) {
	nowTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return nowTime }
	d1 := donorID(t)
	req := PlanRequest{Manifest: wMan, Mode: ModeWhole, Stages: []StageRequirement{{ID: "model", MemoryBytes: 10, ContextLen: 128, Batch: 1}}}
	entries := []RouteEntry{route(nowTime, d1, "model", true, 64, 10, 20)}
	plan, err := Build(req, entries, nowTime)
	if err != nil {
		t.Fatal(err)
	}
	cache := NewCache(CacheConfig{Now: clock})
	if err := cache.Put(plan); err != nil {
		t.Fatal(err)
	}
	got, err := cache.Get(wMan, ModeWhole)
	if err != nil || len(got.Routes) != 1 || got.Routes[0].Entry.DonorID != d1 {
		t.Fatalf("cache get = %+v err=%v", got, err)
	}
	// Recheck detects expired plan/TTL and Get drops it.
	nowTime = nowTime.Add(2 * time.Minute)
	if err := got.Recheck(nowTime); !errors.Is(err, ErrPlanExpired) && !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("expired recheck error = %v", err)
	}
	if _, err := cache.Get(wMan, ModeWhole); !errors.Is(err, ErrPlanExpired) {
		t.Fatalf("expired cache get error = %v", err)
	}
	if cache.Len() != 0 {
		t.Fatalf("expired plan not dropped: len=%d", cache.Len())
	}
	// DropOnError and capacity bounds.
	nowTime = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	if err := cache.Put(plan); err != nil {
		t.Fatal(err)
	}
	if !cache.DropOnError(wMan, ModeWhole) || cache.DropOnError(wMan, ModeWhole) {
		t.Fatal("drop-on-error mismatch")
	}
	small := NewCache(CacheConfig{Now: clock, Max: 1})
	if err := small.Put(plan); err != nil {
		t.Fatal(err)
	}
	other := plan
	other.Manifest = "man:" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for i := range other.Routes {
		other.Routes[i].Entry.Manifest = other.Manifest
	}
	if err := small.Put(other); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("cache capacity error = %v", err)
	}
	if small.Sweep() != 1 {
		t.Fatalf("sweep count = %d", small.Sweep())
	}
}

func TestReplanChurnExcludesFailedDonorStageAndDropsStaleCache(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	d1, d2, d3 := donorID(t), donorID(t), donorID(t)
	req := PlanRequest{
		Manifest: wMan, Mode: ModePipeline,
		Stages: []StageRequirement{
			{ID: "a", MemoryBytes: 100, ContextLen: 128, Batch: 1},
			{ID: "b", MemoryBytes: 100, ContextLen: 128, Batch: 1},
		},
	}
	entries := []RouteEntry{
		route(now, d1, "a", true, 500, 1, 20),
		route(now, d1, "b", true, 500, 1, 20),
		route(now, d2, "a", false, 500, 5, 20),
		route(now, d2, "b", false, 500, 5, 20),
		route(now, d3, "a", false, 500, 9, 20),
		route(now, d3, "b", false, 500, 9, 20),
	}
	initial, err := Build(req, entries, now)
	if err != nil {
		t.Fatal(err)
	}
	firstDonor := map[string]string{}
	for _, r := range initial.Routes {
		firstDonor[r.Stage] = r.Entry.DonorID
	}
	// Replanning the failed stage excludes the donor previously assigned to it.
	replanned, err := Replan(&initial, req, entries, []string{"b"}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	byStage := map[string]string{}
	for _, r := range replanned.Routes {
		byStage[r.Stage] = r.Entry.DonorID
	}
	if byStage["b"] == firstDonor["b"] {
		t.Fatalf("failed stage reused previous donor %s", byStage["b"])
	}
	if byStage["a"] == byStage["b"] {
		t.Fatalf("replanned pipeline reused donor across stages: %v", byStage)
	}
	// Failed donors are excluded globally.
	global, err := Replan(nil, req, entries, nil, []string{d1}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range global.Routes {
		if r.Entry.DonorID == d1 {
			t.Fatalf("replan reused explicitly failed donor: %+v", global.Routes)
		}
	}
	// Insufficient alternates fail closed and cached stale plans are dropped.
	cache := NewCache(CacheConfig{Now: func() time.Time { return now }})
	if err := cache.Put(initial); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Replan(req, entries, nil, []string{d1, d2}); err == nil {
		t.Fatal("replan with only one donor succeeded for two stages")
	}
	if _, err := cache.Get(wMan, ModePipeline); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale plan survived failed replan: %v", err)
	}
	// Cache replan stores the replacement and uses previous stage mapping.
	if err := cache.Put(initial); err != nil {
		t.Fatal(err)
	}
	got, err := cache.Replan(req, entries, []string{"a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := cache.Get(wMan, ModePipeline)
	if err != nil || len(cached.Routes) != 2 || cached.Routes[0].Entry.DonorID != got.Routes[0].Entry.DonorID {
		t.Fatalf("cached replan = %+v err=%v", cached, err)
	}
	// Invalid stage/donor/mismatched previous plan fail closed.
	if _, err := Replan(&initial, req, entries, []string{"missing!"}, nil, now); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad failed stage error = %v", err)
	}
	if _, err := Replan(&initial, req, entries, nil, []string{"bad donor"}, now); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad failed donor error = %v", err)
	}
	other := initial
	other.Manifest = "man:" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := Replan(&other, req, entries, nil, nil, now); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("mismatched previous error = %v", err)
	}
}

func TestRouteEntrySessionIDValidation(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	req := PlanRequest{Manifest: wMan, Mode: ModeWhole, Stages: []StageRequirement{{ID: "model", MemoryBytes: 1, ContextLen: 1, Batch: 1}}}
	d := donorID(t)
	good := route(now, d, "model", true, 10, 10, 10)
	good.SessionID = "session-01234567"
	if _, err := Build(req, []RouteEntry{good}, now); err != nil {
		t.Fatalf("valid route session id rejected: %v", err)
	}
	for _, bad := range []string{"short", "has space", "bad/slash", "x" + strings.Repeat("a", 128)} {
		entry := good
		entry.SessionID = bad
		if _, err := Build(req, []RouteEntry{entry}, now); !errors.Is(err, ErrNoRoute) {
			t.Fatalf("bad session id %q error = %v, want ErrNoRoute", bad, err)
		}
	}
	good.CapsClass = "cpu-small"
	if _, err := Build(req, []RouteEntry{good}, now); err != nil {
		t.Fatalf("valid caps class rejected: %v", err)
	}
	good.CapsClass = "Bad Caps"
	if _, err := Build(req, []RouteEntry{good}, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("bad caps class error = %v, want ErrNoRoute", err)
	}
	good.CapsClass = "cpu-small"
	good.OperatorCert = base64.StdEncoding.EncodeToString([]byte(`{"payloadType":"cert"}`))
	good.OperatorPossession = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
	if _, err := Build(req, []RouteEntry{good}, now); err != nil {
		t.Fatalf("valid operator credential fields rejected: %v", err)
	}
	unpaired := good
	unpaired.OperatorPossession = ""
	if _, err := Build(req, []RouteEntry{unpaired}, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("unpaired operator credentials error = %v, want ErrNoRoute", err)
	}
	badSig := good
	badSig.OperatorPossession = base64.StdEncoding.EncodeToString(make([]byte, 8))
	if _, err := Build(req, []RouteEntry{badSig}, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("bad operator possession length error = %v, want ErrNoRoute", err)
	}
}
