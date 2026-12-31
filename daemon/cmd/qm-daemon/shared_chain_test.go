package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func testChainPlan() *sharedDonorPlan {
	return &sharedDonorPlan{
		Mode: "chain", ModelID: "m", Resource: governor.ResourceCPU,
		MaxContextTokens: 2048, MaxBatchTokens: 64, MaxOutputTokens: 128,
		WeightsBytes: 100, KV: governor.KVConfig{Layers: 16, KVHeads: 8, HeadDim: 64, Dtype: "f16"},
		Chain: &chainPlan{TotalWeights: 1600},
	}
}

// Admission counts the offered layers, not the whole model.
func TestChainRequestScalesToTheOfferedRange(t *testing.T) {
	offer := &sharedproto.Message{LayerStart: 4, LayerEnd: 12, ContextLen: 512, MaxSteps: 16}
	req, code := testChainPlan().chainRequest("lease-1", offer)
	if code != "" {
		t.Fatal(code)
	}
	if req.WeightsBytes != 800 || req.KV.Layers != 8 || req.ContextTokens != 512 || req.MaxOutputTokens != 16 ||
		req.BatchTokens != 64 || req.LeaseID != "lease-1" {
		t.Fatalf("%+v", req)
	}
}

// A looped model stores 24 blocks but executes 48 visits; the offer names
// stored layers while admission reserves KV for the core's extra passes.
func TestChainRequestCountsLoopedCoreVisits(t *testing.T) {
	plan := testChainPlan()
	plan.KV.Layers = 24
	plan.Chain.TotalWeights = 2400
	plan.Chain.loop = &chainplan.Loop{Start: 6, End: 18, Count: 3}
	for _, c := range []struct {
		start, end uint64
		visits     uint64
		code       sharedproto.ErrorCode
	}{
		{0, 6, 6, ""},
		{6, 18, 36, ""},
		{18, 24, 6, ""},
		{0, 12, 0, sharedproto.ErrCodeUnsupportedOp},
		{6, 17, 0, sharedproto.ErrCodeUnsupportedOp},
		{12, 24, 0, sharedproto.ErrCodeUnsupportedOp},
	} {
		offer := &sharedproto.Message{StageCount: 3, LayerStart: c.start, LayerEnd: c.end,
			ChainSplits: []uint64{6, 18}, ContextLen: 512, MaxSteps: 16}
		switch c.start {
		case 0:
		case 6:
			offer.StageIndex = 1
		default:
			offer.StageIndex = 2
		}
		req, code := plan.chainRequest("lease-1", offer)
		if code != c.code {
			t.Errorf("layers %d..%d: code %q, want %q", c.start, c.end, code, c.code)
			continue
		}
		if code == "" && (req.KV.Layers != c.visits || req.WeightsBytes != plan.Chain.TotalWeights/24*(c.end-c.start)) {
			t.Errorf("layers %d..%d: request %+v, want KV %d", c.start, c.end, req, c.visits)
		}
	}
}

func TestChainRequestRefusesWhatTheDonorDidNotOffer(t *testing.T) {
	good := sharedproto.Message{LayerStart: 0, LayerEnd: 8, ContextLen: 512, MaxSteps: 16}
	for name, c := range map[string]struct {
		change func(*sharedproto.Message)
		code   sharedproto.ErrorCode
	}{
		"long context":    {func(m *sharedproto.Message) { m.ContextLen = 4096 }, sharedproto.ErrCodeContextExceeded},
		"long reply":      {func(m *sharedproto.Message) { m.MaxSteps = 129 }, sharedproto.ErrCodeCap},
		"no reply":        {func(m *sharedproto.Message) { m.MaxSteps = 0 }, sharedproto.ErrCodeCap},
		"past the model":  {func(m *sharedproto.Message) { m.LayerEnd = 17 }, sharedproto.ErrCodeUnsupportedOp},
		"the whole model": {func(m *sharedproto.Message) { m.LayerEnd = 16 }, sharedproto.ErrCodeCap},
		"a kept chat":     {func(m *sharedproto.Message) { m.Keep = true }, sharedproto.ErrCodeUnsupportedOp},
	} {
		offer := good
		c.change(&offer)
		if _, code := testChainPlan().chainRequest("lease-1", &offer); code != c.code {
			t.Errorf("%s: code %q, want %q", name, code, c.code)
		}
	}
}

func TestChainRequestRefusesStagesThatDoNotCoverTheModel(t *testing.T) {
	for name, c := range map[string]struct {
		index, count, start, end uint64
		splits                   []uint64
		ok                       bool
	}{
		"first":              {0, 3, 0, 4, []uint64{4, 12}, true},
		"middle":             {1, 3, 4, 12, []uint64{4, 12}, true},
		"last":               {2, 3, 12, 16, []uint64{4, 12}, true},
		"last ends early":    {1, 2, 4, 12, []uint64{4}, false},
		"middle ends it":     {1, 3, 4, 16, []uint64{4, 16}, false},
		"split past the end": {1, 4, 4, 12, []uint64{4, 12, 20}, false},
	} {
		offer := &sharedproto.Message{StageIndex: c.index, StageCount: c.count, LayerStart: c.start, LayerEnd: c.end,
			ChainSplits: c.splits, ContextLen: 512, MaxSteps: 16}
		want := sharedproto.ErrCodeUnsupportedOp
		if c.ok {
			want = ""
		}
		if _, code := testChainPlan().chainRequest("lease-1", offer); code != want {
			t.Errorf("%s: code %q, want %q", name, code, want)
		}
	}
}

func TestOnlyADonorsOwnLoadFailuresCount(t *testing.T) {
	bad, gpu := errors.New("no"), fmt.Errorf("%w: driver", skippy.ErrGPU)
	for name, c := range map[string]struct {
		stage, context uint64
		err            error
		told           bool
	}{
		"later stage":               {1, 512, bad, true},
		"first stage":               {0, 512, bad, true},
		"tiny context, card failed": {1, 1, gpu, true},
		"tiny context":              {1, 1, bad, false},
		"loaded":                    {0, 512, nil, true},
	} {
		told := false
		plan := &chainPlan{loaded: func(err error) { told = err == c.err }}
		plan.loadReport(&sharedproto.Message{StageIndex: c.stage, ContextLen: c.context}, 1)(c.err)
		if told != c.told {
			t.Errorf("%s: told %v", name, told)
		}
	}
	(&chainPlan{}).loadReport(&sharedproto.Message{StageIndex: 1, ContextLen: 512}, 1)(bad)
}

func TestChainDonorNeedsNoMaintainerRole(t *testing.T) {
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.CPU.Enabled, env.Resources.RAM.Enabled = true, true
	env.Resources.RAM.MaxBytes = 1 << 34
	env.SharePct = 50
	plan := testChainPlan()
	plan.ActivationPeakBytes, plan.RuntimeOverheadBytes = 1<<20, 1<<20
	if _, ok := sharedDonorMemoryAllowance(env, plan.Resource); !ok {
		t.Skip("machine memory is unmeasured")
	}
	if !sharedDonorPlanAllowed(env, plan) {
		t.Fatal("a slice donor was refused like a whole-model donor")
	}
}

type staleGovernor struct {
	governor.Controller
	reports, stale atomic.Int32
}

func (g *staleGovernor) ReportGuards(governor.GuardState) error {
	g.reports.Add(1)
	return nil
}

func (g *staleGovernor) RenewLease(string, time.Time) (governor.Lease, error) {
	if g.reports.Swap(0) == 0 {
		g.stale.Add(1)
	}
	return governor.Lease{}, nil
}

func (g *staleGovernor) RevokeLease(string) {}

// The watchdog refuses to renew a lease once the guard reports go stale.
func TestStageRunIDIsStableAcrossChainIDsAndStages(t *testing.T) {
	base := &sharedproto.Message{
		Man:   "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Chain: "chain-1", StageIndex: 0, StageCount: 2, ChainSplits: []uint64{18},
		LayerStart: 0, LayerEnd: 18, ContextLen: 4096,
	}
	otherChain := *base
	otherChain.Chain, otherChain.StageIndex, otherChain.LayerStart, otherChain.LayerEnd =
		"chain-2", 1, 18, 36
	otherContext := *base
	otherContext.ContextLen = 2048
	otherSplit := *base
	otherSplit.ChainSplits = []uint64{12, 24}
	otherSplit.StageCount = 3

	if stageRunID(base) != stageRunID(&otherChain) {
		t.Fatalf("run ID changed with chain/stage: %s vs %s", stageRunID(base), stageRunID(&otherChain))
	}
	if stageRunID(base) == stageRunID(&otherContext) {
		t.Fatal("run ID ignored the context length")
	}
	if stageRunID(base) == stageRunID(&otherSplit) {
		t.Fatal("run ID ignored the layer splits")
	}
}

func TestChainLeaseReportsGuardsBeforeRenewing(t *testing.T) {
	gov := &staleGovernor{}
	lease := &chainLease{gov: gov, cancel: func() {}, guards: func() governor.GuardState { return governor.GuardState{} }}
	lease.hold("lease-1", governor.ResourceGPU)
	time.Sleep(time.Second)
	lease.release()
	if gov.stale.Load() != 0 {
		t.Fatalf("%d renewals without a fresh guard report", gov.stale.Load())
	}
}

func TestChainRequestRefusesLayersOutsideTheHeldRange(t *testing.T) {
	plan := testChainPlan()
	plan.Chain.HeldStart, plan.Chain.HeldEnd = 4, 12
	for _, c := range []struct {
		start, end uint64
		code       sharedproto.ErrorCode
	}{
		{4, 12, ""},
		{4, 8, ""},
		{2, 6, sharedproto.ErrCodeUnsupportedOp},
		{8, 16, sharedproto.ErrCodeUnsupportedOp},
	} {
		offer := &sharedproto.Message{LayerStart: c.start, LayerEnd: c.end, ContextLen: 512, MaxSteps: 16}
		if _, code := plan.chainRequest("lease-1", offer); code != c.code {
			t.Errorf("layers %d..%d: code %q, want %q", c.start, c.end, code, c.code)
		}
	}
}

// A share per layer undercounts the first and last stages, so any offer inside
// the held range is admitted for the whole range's tensors.
func TestChainRequestUsesRangeWeights(t *testing.T) {
	plan := testChainPlan()
	plan.Chain.HeldStart, plan.Chain.HeldEnd, plan.Chain.RangeWeights = 4, 12, 1000
	for _, end := range []uint64{12, 8} {
		offer := &sharedproto.Message{LayerStart: 4, LayerEnd: end, ContextLen: 512, MaxSteps: 16}
		req, code := plan.chainRequest("lease-1", offer)
		if code != "" || req.WeightsBytes != 1000 || req.KV.Layers != end-4 {
			t.Errorf("layers 4..%d: code %q, request %+v", end, code, req)
		}
	}
}

func TestChainDonorIsListedOnlyWhenReady(t *testing.T) {
	rt := newRouteTracker(t)
	a := chainAnnouncer(t, rt, listedChainPlan(), newTestClock(time.Now()))
	a.start(t)
	for _, phase := range []donorPhase{phaseWaiting, phaseFetching} {
		a.plan.Chain.state.set(phase)
		time.Sleep(50 * time.Millisecond)
		if msgs := rt.sent(); len(msgs) != 0 {
			t.Fatalf("phase %d sent %+v", phase, msgs)
		}
	}
	a.plan.Chain.state.set(phaseReady)
	h := waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 1).Routes[0].Hint
	if h.Stage != tracker.ChainStageID || h.LayerStart != 4 || h.LayerEnd != 12 || h.SessionID != a.plan.SessionID {
		t.Fatalf("hint = %+v", h)
	}
	a.plan.Chain.state.set(phaseFetching)
	waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 0)
	if w := rt.withdrawals(); !slices.Equal(w, []bool{false}) {
		t.Fatalf("serving flags of the withdrawals = %v", w)
	}
}

func TestChainDonorIsUnlistedWhileServing(t *testing.T) {
	rt := newRouteTracker(t)
	a := chainAnnouncer(t, rt, listedChainPlan(), newTestClock(time.Now()))
	state := &a.plan.Chain.state
	state.set(phaseReady)
	a.start(t)
	waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 1)
	state.set(phaseServing)
	waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 0)
	time.Sleep(30 * time.Millisecond)
	if w := rt.withdrawals(); !slices.Equal(w, []bool{true}) {
		t.Fatalf("serving flags of the withdrawals = %v", w)
	}
	state.set(phaseReady)
	waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 1)
	rt.checkOrder(t)
}

// The tracker counts a donor that left to serve as busy, so one that stops
// sharing meanwhile withdraws again, plainly.
func TestChainDonorWithdrawsPlainlyWhenItStops(t *testing.T) {
	for name, stop := range map[string]func(*sharedRouteAnnouncer, *atomic.Bool, func()){
		"Shared mode off": func(a *sharedRouteAnnouncer, _ *atomic.Bool, _ func()) {
			env := chainEnvelope()
			env.SharedMode = false
			_ = a.gov.SyncEnvelope(env, time.Now())
		},
		"share of 0": func(a *sharedRouteAnnouncer, _ *atomic.Bool, _ func()) {
			env := chainEnvelope()
			env.SharePct = 0
			_ = a.gov.SyncEnvelope(env, time.Now())
		},
		"in use":   func(_ *sharedRouteAnnouncer, inUse *atomic.Bool, _ func()) { inUse.Store(true) },
		"shutdown": func(_ *sharedRouteAnnouncer, _ *atomic.Bool, shutdown func()) { shutdown() },
	} {
		for _, phase := range []donorPhase{phaseReady, phaseServing} {
			rt := newRouteTracker(t)
			a := chainAnnouncer(t, rt, listedChainPlan(), newTestClock(time.Now()))
			env := chainEnvelope()
			env.Guards.IdleOnly, env.Guards.IdleThresholdSec = true, 60
			if err := a.gov.SyncEnvelope(env, time.Now()); err != nil {
				t.Fatal(err)
			}
			var inUse atomic.Bool
			a.guards = func() governor.GuardState {
				g := activeGuards()
				if inUse.Load() {
					g.IdleFor = 0
				}
				return g
			}
			a.plan.Chain.state.set(phaseReady)
			shutdown := a.start(t)
			waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 1)
			want := []bool{false}
			if phase == phaseServing {
				a.plan.Chain.state.set(phaseServing)
				waitTrackerRoutes(t, rt.cli, a.plan.Manifest, "", 0)
				want = []bool{true, false}
			}
			stop(a, &inUse, shutdown)
			waitUntil(t, name+": the donor withdraws", func() bool { return len(rt.withdrawals()) >= len(want) })
			if w := rt.withdrawals(); !slices.Equal(w, want) {
				t.Errorf("%s in phase %d: serving flags of the withdrawals = %v, want %v", name, phase, w, want)
			}
		}
	}
}

// chainLoop is the donor loop of listedChainPlan against a relay and a tracker.
type chainLoop struct {
	t     *testing.T
	rt    *routeTracker
	relay *httptest.Server
	plan  *sharedDonorPlan
}

// before are trackers configured ahead of the working one.
func startChainLoop(t *testing.T, plan *sharedDonorPlan, before ...string) *chainLoop {
	t.Helper()
	return startChainLoopOn(t, plan, func(relay string) donorRelays { return newDonorRelays(relay, nil) }, before...)
}

// relays names the donor's relays, given the URL of the loop's own.
func startChainLoopOn(t *testing.T, plan *sharedDonorPlan, relays func(relay string) donorRelays, before ...string) *chainLoop {
	t.Helper()
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 200 * time.Millisecond})
	srv := httptest.NewTLSServer(relay.Handler())
	t.Cleanup(func() { relay.Close(); srv.Close() })
	l := &chainLoop{t: t, rt: newRouteTracker(t), relay: srv, plan: plan}
	plan.Relays = relays(srv.URL)
	plan.RelayURL = plan.Relays.urls[0]
	plan.MaxFirstQuantum, plan.FirstQuantum = 50*time.Millisecond, 2*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	startSharedDonor(ctx, plan, nil, newTestGovernor(t, chainEnvelope()), activeGuards, newDonorKey(t), nil, nil,
		srv.Client(), append(before, l.rt.srv.URL), nil)
	return l
}

// listed waits for a listing of a session other than last.
func (l *chainLoop) listed(last string) tracker.RouteHint {
	l.t.Helper()
	var h tracker.RouteHint
	waitUntil(l.t, "a new session is listed", func() bool {
		got, err := l.rt.cli.Routes(context.Background(), l.plan.Manifest, "")
		if err != nil || len(got.Routes) != 1 {
			return false
		}
		h = got.Routes[0].Hint
		return h.SessionID != last
	})
	return h
}

// open joins the donor's session as a requester.
func (l *chainLoop) open(h tracker.RouteHint) *sharednet.Peer {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
		RelayURL: h.RelayURL, RelayTicket: h.RelayTicket, SessionID: h.SessionID,
		Role: relaywire.RoleRequester, Mode: sharedflow.ModePipeline, HTTP: l.relay.Client(), PeerID: h.DonorID,
	})
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { peer.Close() })
	return peer
}

// offer offers layers 4..end to the donor behind peer and returns its answer.
func (l *chainLoop) offer(peer *sharednet.Peer, h tracker.RouteHint, end uint64) *sharedproto.Message {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	digest := sharedproto.HashBytes([]byte("tokens"))
	if err := peer.SendMessage(ctx, &sharedproto.Message{
		Type: sharedproto.TypeStageOffer, Man: l.plan.Manifest, Stage: sharednode.ChainStage, Req: "request-0001",
		MaxSteps: 16, DeadlineMs: 30000, InputSpecDigest: digest, OutputSpecDigest: digest,
		ContextLen: 64, Batch: 1, Session: h.SessionID, RelayTicket: h.RelayTicket,
		Chain: "chain-0001", StageIndex: 1, StageCount: 3, LayerStart: 4, LayerEnd: end, ChainSplits: []uint64{4, end},
	}); err != nil {
		l.t.Fatal(err)
	}
	answer, err := peer.RecvMessage(ctx)
	if err != nil {
		l.t.Fatal(err)
	}
	return answer
}

func (l *chainLoop) join(h tracker.RouteHint, end uint64) (*sharednet.Peer, *sharedproto.Message) {
	l.t.Helper()
	peer := l.open(h)
	return peer, l.offer(peer, h, end)
}

func TestChainDonorRotatesItsSession(t *testing.T) {
	l := startChainLoop(t, listedChainPlan())
	first := l.listed("")
	// Layers outside the held range are declined, which ends the session.
	if _, answer := l.join(first, 14); answer.Type != sharedproto.TypeStageDecline {
		t.Fatalf("answer = %+v", answer)
	}
	second := l.listed(first.SessionID)
	if second.RelayTicket == first.RelayTicket || second.RelayTicket == "" {
		t.Fatalf("relay ticket %q after %q", second.RelayTicket, first.RelayTicket)
	}
	// The new listing replaces a withdrawal that has no answer yet.
	if w := l.rt.withdrawals(); len(w) > 0 && !slices.Equal(w, []bool{false}) {
		t.Fatalf("serving flags of the withdrawals = %v", w)
	}
	// The listed session is the one the donor waits in.
	if _, answer := l.join(second, 12); answer.Type != sharedproto.TypeStageAccept {
		t.Fatalf("answer = %+v", answer)
	}
	// A replaced withdrawal can still arrive late. The tracker then refuses it,
	// and it must have been signed before the new listing.
	msgs := l.rt.sent()
	slices.SortStableFunc(msgs, func(a, b trackerMessage) int { return cmp.Compare(a.ts, b.ts) })
	last := int64(0)
	for i, m := range msgs {
		late := !m.announce && !m.serving && m.status == http.StatusConflict && i == 1
		if m.ts <= last || m.status != http.StatusOK && !late {
			t.Errorf("message %d: status %d, timestamp %d after %d", i, m.status, m.ts, last)
		}
		last = m.ts
	}
}

func TestServingChainDonorIsReadyAfterAFailedSession(t *testing.T) {
	l := startChainLoop(t, listedChainPlan())
	first := l.listed("")
	peer, answer := l.join(first, 12)
	if answer.Type != sharedproto.TypeStageAccept {
		t.Fatalf("answer = %+v", answer)
	}
	if p := l.plan.Chain.state.get(); p != phaseServing {
		t.Fatalf("phase = %d after a grant", p)
	}
	waitUntil(t, "the donor is unlisted", func() bool { return slices.Equal(l.rt.withdrawals(), []bool{true}) })
	if err := peer.SendMessage(context.Background(), &sharedproto.Message{
		Type: sharedproto.TypeStageCancel, Lease: answer.Lease, Reason: "relay_lost",
	}); err != nil {
		t.Fatal(err)
	}
	// The loop waits a second before the next session, whose phases would hide
	// this one.
	waitUntil(t, "the session ends", func() bool { return slices.Equal(l.rt.withdrawals(), []bool{true, false}) })
	time.Sleep(100 * time.Millisecond)
	if p := l.plan.Chain.state.get(); p != phaseReady {
		t.Fatalf("phase = %d after a failed session", p)
	}
	l.listed(first.SessionID)
	if w := l.rt.withdrawals(); !slices.Equal(w, []bool{true, false}) {
		t.Fatalf("serving flags of the withdrawals = %v", w)
	}
	l.rt.checkOrder(t)
}

func TestChainDonorIsNotListedBeforeItsSliceIsReady(t *testing.T) {
	plan := listedChainPlan()
	preparing, prepared := make(chan struct{}), make(chan struct{})
	var once sync.Once
	plan.Chain.sliceDir = t.TempDir()
	plan.Chain.slicePath = plan.Chain.sliceDir + "/model.gguf"
	plan.Chain.deps = sliceDeps{localModel: func(string) (string, bool) {
		once.Do(func() { close(preparing) })
		<-prepared
		return "model.gguf", true
	}}
	l := startChainLoop(t, plan)
	<-preparing
	time.Sleep(2 * sharedRouteTick)
	if msgs := l.rt.sent(); len(msgs) != 0 || plan.Chain.state.get() != phaseFetching {
		t.Fatalf("phase %d, messages %+v", plan.Chain.state.get(), msgs)
	}
	close(prepared)
	l.listed("")
}

// A requester that joins and leaves without an offer uses up the session.
func TestChainDonorRotatesWhenNoOfferArrives(t *testing.T) {
	plan := listedChainPlan()
	plan.Chain.offerWait = 300 * time.Millisecond
	l := startChainLoop(t, plan)
	first := l.listed("")
	l.open(first)
	start := time.Now()
	second := l.listed(first.SessionID)
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("a new session was listed after %v", took)
	}
	if _, answer := l.join(second, 12); answer.Type != sharedproto.TypeStageAccept {
		t.Fatalf("answer = %+v", answer)
	}
}

// The limit covers the offer only, not what follows it.
func TestChainDonorTakesASlowOffer(t *testing.T) {
	plan := listedChainPlan()
	plan.Chain.offerWait = 2 * time.Second
	l := startChainLoop(t, plan)
	first := l.listed("")
	peer := l.open(first)
	time.Sleep(500 * time.Millisecond)
	if answer := l.offer(peer, first, 12); answer.Type != sharedproto.TypeStageAccept {
		t.Fatalf("answer = %+v", answer)
	}
	time.Sleep(plan.Chain.offerWait + 200*time.Millisecond)
	if p := l.plan.Chain.state.get(); p != phaseServing {
		t.Fatalf("phase = %d once the offer's time had passed", p)
	}
}

func TestHungTrackerDoesNotDelayTheNextSession(t *testing.T) {
	hung := newHungTracker(t)
	l := startChainLoop(t, listedChainPlan(), hung.srv.URL)
	first := l.listed("")
	start := time.Now()
	l.join(first, 14) // declined
	l.listed(first.SessionID)
	// The old listing is withdrawn at once and the next is due on a tick.
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Errorf("the next session was listed after %v", took)
	}
}

func TestChainDonorSaysWhetherItKeepsChats(t *testing.T) {
	for keeps, want := range map[bool]string{false: "cpu-small:standby", true: "cpu-small:standby:warm"} {
		plan := listedChainPlan()
		plan.Chain.options.Keeps = keeps
		rt := newRouteTracker(t)
		a := chainAnnouncer(t, rt, plan, newTestClock(time.Now()))
		a.start(t)
		plan.Chain.state.set(phaseReady)
		if h := waitTrackerRoutes(t, rt.cli, plan.Manifest, "", 1).Routes[0].Hint; h.CapsClass != want {
			t.Errorf("keeps %v: class %q, want %q", keeps, h.CapsClass, want)
		}
	}
}
