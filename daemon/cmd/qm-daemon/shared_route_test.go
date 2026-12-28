package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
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

// trackerMessage is one signed announcement or withdrawal a test tracker
// received, with its answer.
type trackerMessage struct {
	announce bool
	serving  bool
	ts       int64
	hint     tracker.RouteHint
	status   int
	raw      string
}

// routeTracker is a real tracker that records what donors send it.
type routeTracker struct {
	srv *httptest.Server
	cli *tracker.Client

	mu       sync.Mutex
	handler  http.Handler
	messages []trackerMessage
	lookups  int
	// answer, if set, replaces the answer to GET /v0/routes.
	answer http.HandlerFunc
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func newRouteTracker(t *testing.T) *routeTracker {
	t.Helper()
	rt := &routeTracker{}
	rt.restart()
	rt.srv = httptest.NewServer(http.HandlerFunc(rt.serve))
	t.Cleanup(rt.srv.Close)
	rt.cli = tracker.NewClient(rt.srv.URL, rt.srv.Client())
	return rt
}

// restart replaces the tracker with one that remembers nothing.
func (rt *routeTracker) restart() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.handler = tracker.New(time.Hour, 1800).Handler()
}

func (rt *routeTracker) serve(w http.ResponseWriter, r *http.Request) {
	rt.mu.Lock()
	handler, answer := rt.handler, rt.answer
	// Only the donor asks with its stage; tests ask for every stage.
	lookup := r.Method == http.MethodGet && r.URL.Query().Get("stage") != ""
	if lookup {
		rt.lookups++
	}
	rt.mu.Unlock()
	if r.Method == http.MethodGet {
		if lookup && answer != nil {
			answer(w, r)
			return
		}
		handler.ServeHTTP(w, r)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(raw))
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	handler.ServeHTTP(rec, r)
	var body struct {
		Hint    tracker.RouteHint `json:"hint"`
		TS      int64             `json:"ts"`
		Serving bool              `json:"serving"`
	}
	_ = json.Unmarshal(raw, &body)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.messages = append(rt.messages, trackerMessage{
		announce: strings.HasSuffix(r.URL.Path, "/announce"), serving: body.Serving,
		ts: body.TS, hint: body.Hint, status: rec.status, raw: string(raw),
	})
}

func (rt *routeTracker) setAnswer(h http.HandlerFunc) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.answer = h
}

func (rt *routeTracker) sent() []trackerMessage {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]trackerMessage(nil), rt.messages...)
}

func (rt *routeTracker) lookupCount() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.lookups
}

// withdrawals returns the serving flag of each withdrawal so far.
func (rt *routeTracker) withdrawals() []bool {
	var out []bool
	for _, m := range rt.sent() {
		if !m.announce {
			out = append(out, m.serving)
		}
	}
	return out
}

// checkOrder fails unless every message was accepted and strictly newer than
// the one before.
func (rt *routeTracker) checkOrder(t *testing.T) {
	t.Helper()
	last := int64(0)
	for i, m := range rt.sent() {
		if m.status != http.StatusOK || m.ts <= last {
			t.Errorf("message %d: status %d, timestamp %d after %d", i, m.status, m.ts, last)
		}
		last = m.ts
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

// testClock is a clock that tests move by hand.
type testClock struct{ ns atomic.Int64 }

func newTestClock(at time.Time) *testClock {
	c := &testClock{}
	c.ns.Store(at.UnixNano())
	return c
}

func (c *testClock) now() time.Time          { return time.Unix(0, c.ns.Load()).UTC() }
func (c *testClock) advance(d time.Duration) { c.ns.Add(int64(d)) }

func activeGuards() governor.GuardState {
	return governor.GuardState{IdleKnown: true, IdleFor: time.Hour, PowerKnown: true, MeteredKnown: true}
}

// chainEnvelope lets a chain donor run on the CPU.
func chainEnvelope() governor.Envelope {
	env := governor.DefaultEnvelope()
	env.SharedMode, env.SharePct, env.LeaseMs = true, 50, 5000
	env.Resources.CPU.Enabled, env.Resources.RAM.Enabled = true, true
	env.Resources.RAM.MaxBytes = 4 << 30
	return env
}

func newTestGovernor(t *testing.T, env governor.Envelope) *governor.Governor {
	t.Helper()
	gov, err := governor.New(env, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return gov
}

// listedChainPlan holds layers 4..12 of a 16-layer model.
func listedChainPlan() *sharedDonorPlan {
	plan := testChainPlan()
	plan.Manifest = "man:" + strings.Repeat("a", 64)
	plan.RelayURL, plan.RelayTicket = "https://relay.example:443", "relay-ticket-0123456789"
	plan.SessionID = "session-donor-0001"
	plan.ActivationPeakBytes, plan.RuntimeOverheadBytes = 1<<20, 1<<20
	plan.Chain.HeldStart, plan.Chain.HeldEnd = 4, 12
	return plan
}

func newDonorKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func chainAnnouncer(t *testing.T, rt *routeTracker, plan *sharedDonorPlan, clock *testClock) *sharedRouteAnnouncer {
	t.Helper()
	return &sharedRouteAnnouncer{
		plan: plan, gov: newTestGovernor(t, chainEnvelope()), guards: activeGuards, nodeKey: newDonorKey(t),
		trackerURLs: []string{rt.srv.URL}, httpClient: rt.srv.Client(), now: clock.now, tick: 5 * time.Millisecond,
	}
}

// start runs the announcer and returns a function that stops it.
func (a *sharedRouteAnnouncer) start(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.run(ctx) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func TestSeenNeedsTheTrackersOwnList(t *testing.T) {
	rt := newRouteTracker(t)
	clock := newTestClock(time.Now())
	a := chainAnnouncer(t, rt, listedChainPlan(), clock)
	a.plan.Chain.state.set(phaseReady)
	rt.setAnswer(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"routes":[]}`)) })
	a.start(t)
	waitUntil(t, "the donor looks itself up", func() bool { return rt.lookupCount() == 1 })
	if msgs := rt.sent(); len(msgs) != 1 || msgs[0].status != http.StatusOK {
		t.Fatalf("messages = %+v", msgs)
	}
	time.Sleep(30 * time.Millisecond)
	if seen := a.lastSeen(); !seen.IsZero() {
		t.Fatalf("seen at %v by a tracker that does not list the donor", seen)
	}

	// Another session of the same donor is not its current hint.
	rt.setAnswer(func(w http.ResponseWriter, _ *http.Request) {
		req := tracker.RouteAnnounceRequest{Hint: rt.sent()[0].hint}
		req.Hint.SessionID = "session-donor-0002"
		_ = json.NewEncoder(w).Encode(tracker.RouteResponse{Routes: []tracker.RouteAnnounceRequest{req}})
	})
	clock.advance(time.Minute)
	waitUntil(t, "the donor looks again", func() bool { return rt.lookupCount() == 2 })
	time.Sleep(30 * time.Millisecond)
	if seen := a.lastSeen(); !seen.IsZero() {
		t.Fatalf("seen at %v by another session's listing", seen)
	}

	rt.setAnswer(nil)
	clock.advance(time.Minute)
	at := clock.now()
	waitUntil(t, "the donor is seen", func() bool { return a.lastSeen().Equal(at) })

	// A failed lookup, or one that does not find the donor, keeps the time.
	for i, answer := range []http.HandlerFunc{
		func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusBadGateway) },
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"routes":[]}`)) },
	} {
		rt.setAnswer(answer)
		clock.advance(time.Minute)
		waitUntil(t, "the donor looks again", func() bool { return rt.lookupCount() == 4+i })
		time.Sleep(30 * time.Millisecond)
		if seen := a.lastSeen(); !seen.Equal(at) {
			t.Fatalf("seen at %v, want %v", seen, at)
		}
	}
}

func TestSeenIsLookedUpAtMostOnceAMinute(t *testing.T) {
	rt := newRouteTracker(t)
	clock := newTestClock(time.Now())
	a := chainAnnouncer(t, rt, listedChainPlan(), clock)
	a.plan.Chain.state.set(phaseReady)
	stop := a.start(t)
	waitUntil(t, "the donor is seen", func() bool { return !a.lastSeen().IsZero() })
	for i := 2; i <= 4; i++ {
		clock.advance(sharedRouteRefresh)
		waitUntil(t, "the listing is renewed", func() bool { return len(rt.sent()) == i })
	}
	// The next session's announcer shares the limit and the time.
	stop()
	next := *a
	next.start(t)
	waitUntil(t, "the next session is listed", func() bool { return len(rt.sent()) == 6 })
	time.Sleep(30 * time.Millisecond)
	if n := rt.lookupCount(); n != 1 {
		t.Fatalf("%d lookups in 45 s", n)
	}
	if next.lastSeen().IsZero() {
		t.Fatal("a new session forgot when the donor was seen")
	}
}

func TestDonorIsListedAgainAfterATrackerRestart(t *testing.T) {
	rt := newRouteTracker(t)
	clock := newTestClock(time.Now())
	a := chainAnnouncer(t, rt, listedChainPlan(), clock)
	a.plan.Chain.state.set(phaseReady)
	a.start(t)
	waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 1)
	rt.restart()
	waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 0)
	clock.advance(sharedRouteRefresh)
	waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 1)
}

func TestRouteStampsAlwaysIncrease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "route-stamp")
	clock := newTestClock(time.Unix(1_800_000_000, 0))
	stamps := &routeStamps{path: path}
	last := int64(0)
	next := func(what string) int64 {
		t.Helper()
		ts := stamps.next(clock.now()).Unix()
		if ts <= last {
			t.Fatalf("%s: %d after %d", what, ts, last)
		}
		last = ts
		return ts
	}
	if ts := next("first"); ts != clock.now().Unix() {
		t.Fatalf("first timestamp = %d, want the clock", ts)
	}
	next("same second")
	clock.advance(-5 * time.Minute)
	next("clock stepped back")
	stamps = &routeStamps{path: path}
	next("restart")
	clock.advance(20 * time.Minute)
	if ts := next("clock ahead again"); ts != clock.now().Unix() {
		t.Fatalf("timestamp = %d, want the clock at %d", ts, clock.now().Unix())
	}
}

func TestRouteStampsReserveAMinute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "route-stamp")
	start := time.Unix(1_800_000_000, 0)
	clock := newTestClock(start)
	stamps := &routeStamps{path: path}
	stored := func() int64 {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	for range 5 {
		stamps.next(clock.now())
		if got := stored(); got != start.Unix()+60 {
			t.Fatalf("stored %d at %v, want %d", got, clock.now(), start.Unix()+60)
		}
		clock.advance(15 * time.Second)
	}
	clock.advance(-14 * time.Second) // 61 s after the start
	if ts := stamps.next(clock.now()).Unix(); stored() != ts+60 {
		t.Fatalf("stored %d after signing %d", stored(), ts)
	}
}

func TestRouteStampsIgnoreABadStoredValue(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for name, c := range map[string]struct {
		content string
		want    int64
	}{
		"15 minutes ahead":   {strconv.FormatInt(now.Unix()+900, 10), now.Unix() + 901},
		"further ahead":      {strconv.FormatInt(now.Unix()+901, 10), now.Unix()},
		"behind":             {strconv.FormatInt(now.Unix()-10, 10), now.Unix()},
		"not a number":       {"later", now.Unix()},
		"empty":              {"", now.Unix()},
		"beyond an integer":  {"99999999999999999999999", now.Unix()},
		"the largest number": {"9223372036854775807", now.Unix()},
	} {
		path := filepath.Join(t.TempDir(), "route-stamp")
		if err := os.WriteFile(path, []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if ts := (&routeStamps{path: path}).next(now).Unix(); ts != c.want {
			t.Errorf("%s: timestamp %d, want %d", name, ts, c.want)
		}
	}
	// A file that cannot be read or written does not stop the donor.
	stamps := &routeStamps{path: t.TempDir()}
	if a, b := stamps.next(now), stamps.next(now); a.Unix() != now.Unix() || b.Unix() != now.Unix()+1 {
		t.Errorf("timestamps %d and %d without a usable file", a.Unix(), b.Unix())
	}
}

// A graceful chain session rotation must not clear the tracker's busy record
// before the next session announces, or a waiting requester can see a
// transient no-route error during the gap.
func TestChainAnnouncerKeepsBusyAcrossSessionRotation(t *testing.T) {
	rt := newRouteTracker(t)
	clock := newTestClock(time.Now())
	plan := listedChainPlan()
	plan.Chain.state.set(phaseReady)
	a := chainAnnouncer(t, rt, plan, clock)
	stop := a.start(t)
	waitTrackerRoutes(t, rt.cli, plan.Manifest, "", 1)
	plan.Chain.state.set(phaseServing)
	waitTrackerRoutes(t, rt.cli, plan.Manifest, "", 0)
	a.keepBusy = new(atomic.Bool)
	a.keepBusy.Store(true)
	stop()
	if got := rt.withdrawals(); !slices.Equal(got, []bool{true}) {
		t.Fatalf("withdrawals during graceful rotation = %v, want [true]", got)
	}
}

// The tracker refuses a chain message that is not newer than the last one.
func TestChainDonorMessagesStayNewerAcrossARestart(t *testing.T) {
	rt := newRouteTracker(t)
	clock := newTestClock(time.Now())
	path := filepath.Join(t.TempDir(), "route-stamp")
	plan := listedChainPlan()
	plan.Chain.stamps.path = path
	a := chainAnnouncer(t, rt, plan, clock)
	plan.Chain.state.set(phaseReady)
	stop := a.start(t)
	waitTrackerRoutes(t, rt.cli, plan.Manifest, "", 1)
	// Within the same second.
	plan.Chain.state.set(phaseServing)
	waitTrackerRoutes(t, rt.cli, plan.Manifest, "", 0)
	plan.Chain.state.set(phaseReady)
	waitTrackerRoutes(t, rt.cli, plan.Manifest, "", 1)
	// The listing is renewed though the clock went back.
	clock.advance(-5 * time.Minute)
	waitUntil(t, "the listing is renewed", func() bool { return len(rt.sent()) == 4 })
	stop()

	again := listedChainPlan()
	again.Chain.stamps.path = path
	again.Chain.state.set(phaseReady)
	next := *a
	next.plan = again
	next.start(t)
	waitTrackerRoutes(t, rt.cli, plan.Manifest, "", 1)
	rt.checkOrder(t)
}

func TestChainHintNamesItsRun(t *testing.T) {
	a := chainAnnouncer(t, newRouteTracker(t), listedChainPlan(), newTestClock(time.Now()))
	hint, ok := a.routeHint(chainEnvelope(), a.clock())
	if !ok || hint.Stage != tracker.ChainStageID || hint.LayerStart != 4 || hint.LayerEnd != 12 {
		t.Fatalf("hint = %+v ok=%v", hint, ok)
	}
	// Without a range there is no run to list.
	a.plan.Chain.HeldStart, a.plan.Chain.HeldEnd = 0, 0
	if _, ok := a.routeHint(chainEnvelope(), a.clock()); ok {
		t.Fatal("listed a chain donor that holds no range")
	}
}

// The proof that a maintainer holds its certified key covers the layers.
func TestMaintainerChainDonorIsListedWithItsCertificate(t *testing.T) {
	rt := newRouteTracker(t)
	a := chainAnnouncer(t, rt, listedChainPlan(), newTestClock(time.Now()))
	signer, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := rolecert.SignCertificate(signer, &rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleBoost, NodeKey: rolecert.FormatNodeKey(a.nodeKey.Public().(ed25519.PublicKey)),
		PrivacyClass: rolecert.PrivacyOperatorReadable, Capabilities: []string{"inference"},
		IssuedAt: a.clock().Add(-time.Minute), ExpiresAt: a.clock().Add(time.Hour),
		Serial: "route-chain-1", RevocationRef: "https://example.invalid/revocations",
	})
	if err != nil {
		t.Fatal(err)
	}
	a.operator, err = rolecert.NewRouteVerifier([]rolecert.Root{{Name: "project", Project: true, Keys: signer.Keys()}}, cert, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.plan.Chain.state.set(phaseReady)
	a.start(t)
	if h := waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 1).Routes[0].Hint; h.OperatorCert == "" || h.LayerEnd != 12 {
		t.Fatalf("hint = %+v", h)
	}
}

// hungTracker takes requests and never answers them.
type hungTracker struct {
	srv *httptest.Server

	mu   sync.Mutex
	sent []string
}

func newHungTracker(t *testing.T) *hungTracker {
	t.Helper()
	h := &hungTracker{}
	release := make(chan struct{})
	h.srv = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.sent = append(h.sent, string(raw))
		h.mu.Unlock()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); h.srv.Close() })
	return h
}

func (h *hungTracker) bodies() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.sent...)
}

func TestHungTrackerDoesNotDelayTheOthers(t *testing.T) {
	hung, rt := newHungTracker(t), newRouteTracker(t)
	a := chainAnnouncer(t, rt, listedChainPlan(), newTestClock(time.Now()))
	a.trackerURLs = []string{hung.srv.URL, rt.srv.URL}
	state := &a.plan.Chain.state
	within := func(what string, ok func() bool) {
		t.Helper()
		start := time.Now()
		waitUntil(t, what, ok)
		if took := time.Since(start); took > time.Second {
			t.Errorf("%s only after %v", what, took)
		}
	}
	messages := func(n int) func() bool { return func() bool { return len(rt.sent()) == n && len(hung.bodies()) == n } }
	state.set(phaseReady)
	stop := a.start(t)
	within("the donor is listed", messages(1))
	within("the donor is seen", func() bool { return !a.lastSeen().IsZero() })
	state.set(phaseServing)
	within("the donor leaves to serve", messages(2))
	state.set(phaseReady)
	within("the donor is listed again", messages(3))
	state.set(phaseFetching)
	within("the donor withdraws", messages(4))
	state.set(phaseReady)
	within("the donor is listed again", messages(5))
	// A stop reaches every tracker, and waits for the hung one no longer than
	// one call may take.
	start := time.Now()
	stop()
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("stopping took %v", took)
	}
	if !messages(6)() {
		t.Fatalf("%d and %d messages", len(rt.sent()), len(hung.bodies()))
	}
	if w := rt.withdrawals(); !slices.Equal(w, []bool{true, false, false}) {
		t.Errorf("serving flags of the withdrawals = %v", w)
	}
	rt.checkOrder(t)
	for i, m := range rt.sent() {
		if raw := hung.bodies()[i]; raw != m.raw {
			t.Errorf("message %d differs between trackers:\n%s\n%s", i, raw, m.raw)
		}
	}
}

// A chain donor states its round trip to the relay in steps.
func TestChainDonorStatesItsRoundTrip(t *testing.T) {
	relay := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		time.Sleep(50 * time.Millisecond)
	}))
	t.Cleanup(relay.Close)
	rt := newRouteTracker(t)
	plan := listedChainPlan()
	plan.RelayURL = relay.URL
	plan.Chain.state.set(phaseReady)
	a := chainAnnouncer(t, rt, plan, newTestClock(time.Now()))
	a.httpClient = relay.Client()
	a.refresh = 20 * time.Millisecond
	a.now = time.Now
	a.start(t)
	waitUntil(t, "the round trip is stated", func() bool {
		got, err := rt.cli.Routes(context.Background(), plan.Manifest, "")
		return err == nil && len(got.Routes) == 1 && got.Routes[0].Hint.RTTMs == 80
	})
}

func TestDonorKeepsItsStatedRoundTrip(t *testing.T) {
	var s donorState
	for _, c := range []struct {
		measured time.Duration
		want     uint64
	}{{0, 0}, {35 * time.Millisecond, 40}, {45 * time.Millisecond, 40}, {0, 40}, {90 * time.Millisecond, 160}} {
		if got := s.relayRTT(c.measured); got != c.want {
			t.Fatalf("after %v: %d, want %d", c.measured, got, c.want)
		}
	}
}
