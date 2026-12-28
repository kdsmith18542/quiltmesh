package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

const autoGiB = uint64(1) << 30

var autoModel = chainplan.Model{
	ID: "m", Manifest: "man:" + strings.Repeat("a", 64), Layers: 8,
	LayerBytes: []uint64{100, 100, 100, 100, 100, 100, 100, 100}, EmbedBytes: 100, HeadBytes: 100,
	KVHeads: 1, KVHeadDim: 1,
}

func autoRun(start, end uint32) tracker.AssignRun {
	return tracker.AssignRun{Manifest: autoModel.Manifest, LayerStart: start, LayerEnd: end}
}

type autoFixture struct {
	a     *autoDonor
	gov   *autoGov
	mu    sync.Mutex
	reqs  []tracker.AssignRequest
	resp  tracker.AssignResponse
	down  bool
	mem   uint64
	clock time.Time
	// started and live count donors.
	started, live int
	loaded        func(error)
}

type autoGov struct {
	governor.Controller
	env governor.Envelope
}

func (g *autoGov) Envelope() governor.Envelope            { return g.env }
func (g *autoGov) ReportGuards(governor.GuardState) error { return nil }
func (g *autoGov) GuardsAllowed(s governor.GuardState) (bool, governor.DenyReason) {
	if s.Paused {
		return false, governor.DenyPaused
	}
	return true, ""
}

func newAutoFixture(t *testing.T) *autoFixture {
	t.Helper()
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	f := &autoFixture{gov: &autoGov{env: env}, mem: 2 * autoGiB, clock: time.Unix(1_800_000_000, 0)}
	run := autoRun(0, 4)
	f.resp = tracker.AssignResponse{Run: &run}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		var req tracker.AssignRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.reqs = append(f.reqs, req)
		_ = json.NewEncoder(w).Encode(f.resp)
	}))
	t.Cleanup(srv.Close)
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f.a = &autoDonor{
		trackers: []string{srv.URL}, http: srv.Client(), key: key, models: []chainplan.Model{autoModel},
		gov: f.gov, guards: func() governor.GuardState { return governor.GuardState{} },
		stateDir: t.TempDir(), runtime: chainRuntime,
		allowance: func(env governor.Envelope, _ governor.ResourceKind) (uint64, bool) {
			return f.mem, env.SharedMode && f.mem > 0
		},
		diskFree: func() uint64 { return math.MaxUint64 },
		build: func(_ tracker.AssignRun, _ chainplan.Model, res governor.ResourceKind, loaded func(error)) (*sharedDonorPlan, error) {
			f.loaded = loaded
			return &sharedDonorPlan{Resource: res, Chain: &chainPlan{}}, nil
		},
		start: func(ctx context.Context, _ *sharedDonorPlan) <-chan struct{} {
			done := make(chan struct{})
			f.mu.Lock()
			f.started++
			f.live++
			f.mu.Unlock()
			go func() {
				<-ctx.Done()
				f.mu.Lock()
				f.live--
				f.mu.Unlock()
				close(done)
			}()
			return done
		},
		now: func() time.Time { return f.clock },
	}
	t.Cleanup(f.a.stop)
	return f
}

func (f *autoFixture) step() { f.a.step(context.Background()) }

func (f *autoFixture) counts() (asked, started, live int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs), f.started, f.live
}

func (f *autoFixture) answer(resp tracker.AssignResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resp = resp
}

func (f *autoFixture) last() tracker.AssignRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

func TestCheckAssignment(t *testing.T) {
	models := []chainplan.Model{autoModel}
	big := uint64(math.MaxUint64)
	for name, c := range map[string]struct {
		run             tracker.AssignRun
		allowance, disk uint64
		ok              bool
	}{
		"unknown manifest": {tracker.AssignRun{Manifest: "man:" + strings.Repeat("b", 64), LayerEnd: 4}, big, big, false},
		"empty":            {autoRun(3, 3), big, big, false},
		"past the model":   {autoRun(4, 9), big, big, false},
		"the whole model":  {autoRun(0, 8), big, big, false},
		"over memory":      {autoRun(0, 4), autoModel.RunCost(0, 4) - 1, big, false},
		"over disk":        {autoRun(0, 4), big, autoModel.RunDisk(0, 4) - 1, false},
		"valid":            {autoRun(0, 4), autoModel.RunCost(0, 4), autoModel.RunDisk(0, 4), true},
	} {
		if _, err := checkAssignment(c.run, models, c.allowance, c.disk); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestShareZeroAsksNothing(t *testing.T) {
	f := newAutoFixture(t)
	f.mem = 0
	f.step()
	if asked, started, _ := f.counts(); asked != 0 || started != 0 || f.a.Status().State != "off" {
		t.Fatal(asked, started, f.a.Status())
	}
}

func TestLoweringTheShareAsksAgain(t *testing.T) {
	f := newAutoFixture(t)
	f.step()
	f.mem = autoGiB / 4
	f.answer(tracker.AssignResponse{Reason: "too_small"})
	f.step()
	asked, _, live := f.counts()
	if asked != 2 || live != 0 || f.last().MemoryBytes != autoGiB/4 || f.a.Status().State != "too_small" {
		t.Fatal(asked, live, f.a.Status())
	}
}

func TestTrackerLossKeepsTheRun(t *testing.T) {
	f := newAutoFixture(t)
	f.step()
	f.down = true
	f.clock = f.clock.Add(autoAskEvery)
	f.step()
	if _, started, live := f.counts(); started != 1 || live != 1 {
		t.Fatal(started, live, f.a.Status())
	}
}

func TestStatusSaysThatNoTrackerAnswers(t *testing.T) {
	f := newAutoFixture(t)
	f.down = true
	f.step()
	if s := f.a.Status(); s.State != "waiting" || s.Reason != "tracker" {
		t.Fatalf("status %+v", s)
	}
	f.down = false
	f.clock = f.clock.Add(autoAskRetry)
	f.step()
	if s := f.a.Status(); s.Reason != "" || f.a.running == nil {
		t.Fatalf("status once it answers %+v", s)
	}
}

func TestMovesAtMostOnceADay(t *testing.T) {
	f := newAutoFixture(t)
	f.step()
	move := func(start, end uint32, after time.Duration) tracker.AssignRun {
		run := autoRun(start, end)
		f.answer(tracker.AssignResponse{Run: &run})
		f.clock = f.clock.Add(after)
		f.step()
		return f.a.running.run
	}
	if got := move(4, 8, autoAskEvery); got != autoRun(4, 8) {
		t.Fatal("first move", got)
	}
	if got := move(2, 6, autoAskEvery); got != autoRun(4, 8) {
		t.Fatal("second move within a day", got)
	}
	if held := f.last().Held; held == nil || *held != autoRun(4, 8) {
		t.Fatal("held", held)
	}
	if got := move(2, 6, autoMoveEvery); got != autoRun(2, 6) {
		t.Fatal("move after a day", got)
	}
	// A share that no longer fits the run is not held to the limit.
	f.mem = autoModel.RunCost(0, 2) + autoMemoryStep
	f.mem -= f.mem % autoMemoryStep
	run := autoRun(0, 2)
	f.answer(tracker.AssignResponse{Run: &run})
	big := autoModel
	big.LayerBytes = []uint64{100, 100, autoGiB, 100, 100, 100, 100, 100}
	f.a.running.model = big
	f.step()
	if f.a.running == nil || f.a.running.run != run {
		t.Fatal("shrunk share", f.a.Status())
	}
}

func TestLeavingSharedModeStopsTheDonor(t *testing.T) {
	f := newAutoFixture(t)
	f.step()
	f.gov.env.SharedMode = false
	f.step()
	if _, _, live := f.counts(); live != 0 || f.a.Status().State != "off" {
		t.Fatal(live, f.a.Status())
	}
}

func TestOtherSystemsReportUnsupported(t *testing.T) {
	f := newAutoFixture(t)
	f.a.runtime = ""
	f.answer(tracker.AssignResponse{Reason: "unsupported"})
	f.step()
	if _, started, _ := f.counts(); started != 0 || f.last().Runtime != "" || f.a.Status().State != "unsupported" {
		t.Fatal(started, f.a.Status())
	}
}

func TestGPUFallsBackToCPU(t *testing.T) {
	f := newAutoFixture(t)
	f.gov.env.Resources.GPU.Enabled, f.gov.env.Resources.GPU.VRAMBytes = true, 4*autoGiB
	f.step()
	if f.last().Resource != "gpu" {
		t.Fatal(f.last().Resource)
	}
	f.loaded(fmt.Errorf("%w: driver", skippy.ErrGPU))
	f.step()
	_, started, live := f.counts()
	if f.last().Resource != "cpu" || started != 2 || live != 1 {
		t.Fatal(f.last().Resource, started, live)
	}
	f.a.running.plan.Chain.state.set(phaseReady)
	f.step()
	if s := f.a.Status(); s.State != "helping" || s.Reason != "gpu_failed" {
		t.Fatalf("status %+v", s)
	}
	// Turning the graphics card off and on gives it another try.
	f.gov.env.Resources.GPU.Enabled = false
	f.step()
	f.gov.env.Resources.GPU.Enabled = true
	f.step()
	if f.last().Resource != "gpu" {
		t.Fatal("the graphics card was not tried again")
	}
}

// The app's share covers both, also on a PC without a graphics card.
func TestPCWithoutAGraphicsCardHelpsWithItsCPU(t *testing.T) {
	f := newAutoFixture(t)
	f.gov.env.Resources.GPU.Enabled, f.gov.env.Resources.GPU.VRAMBytes = true, autoGiB
	f.a.allowance = func(_ governor.Envelope, r governor.ResourceKind) (uint64, bool) {
		return f.mem, r == governor.ResourceCPU
	}
	f.step()
	if _, started, _ := f.counts(); started != 1 || f.last().Resource != "cpu" {
		t.Fatal(started, f.a.Status())
	}
	f.a.running.plan.Chain.state.set(phaseReady)
	f.step()
	if s := f.a.Status(); s.State != "helping" || s.Reason != "" {
		t.Fatalf("status %+v", s)
	}
}

func TestDonorRestsWhenItsStageDoesNotLoad(t *testing.T) {
	f := newAutoFixture(t)
	f.step()
	bad := errors.New("no")
	f.loaded(bad)
	f.loaded(bad)
	f.loaded(nil) // a load in between starts the count again
	f.loaded(bad)
	f.loaded(bad)
	f.step()
	if _, _, live := f.counts(); live != 1 {
		t.Fatal("stopped before three failures in a row")
	}
	f.loaded(bad)
	f.step()
	asked, _, live := f.counts()
	if s := f.a.Status(); live != 0 || s.State != "waiting" || s.Reason != "load_failed" {
		t.Fatalf("live %d, status %+v", live, s)
	}
	f.clock = f.clock.Add(autoLoadRest - time.Second)
	f.step()
	if again, _, live := f.counts(); again != asked || live != 0 {
		t.Fatal("came back during the rest")
	}
	f.clock = f.clock.Add(time.Second)
	f.step()
	if again, _, live := f.counts(); again != asked+1 || live != 1 || f.a.Status().Reason != "" {
		t.Fatalf("did not come back after the rest: %+v", f.a.Status())
	}
	f.loaded(bad)
	f.step()
	if _, _, live := f.counts(); live != 0 {
		t.Fatal("a failure right after the rest did not start another")
	}
}

func TestConfigFileWins(t *testing.T) {
	on := autoFlags{Enabled: true}
	if !on.wanted("") || on.wanted("donor.json") || (autoFlags{}).wanted("") {
		t.Fatal("the donor config file must win over assignment")
	}
}

func TestAutoDonorSendsItsDiskSpaceOnlyWhenShort(t *testing.T) {
	big := autoModel
	big.LayerBytes = slices.Repeat([]uint64{autoGiB}, 8)
	f := newAutoFixture(t)
	f.a.models, f.mem = []chainplan.Model{big}, big.RunCost(0, 4)+autoMemoryStep
	f.answer(tracker.AssignResponse{Reason: "no_disk"})
	need := chainplan.DiskNeeded(f.a.models, f.mem/autoMemoryStep*autoMemoryStep)
	if need < 4*autoGiB {
		t.Fatalf("the fixture needs only %d bytes", need)
	}
	for _, c := range []struct{ free, limit, want uint64 }{
		{need, 1 << 40, 0},
		{math.MaxUint64, 1 << 40, 0},
		{3*autoGiB + 5, 1 << 40, 3 * autoGiB},
		{math.MaxUint64, 2 * autoGiB, 2 * autoGiB}, // the person's own limit
		{5, 1 << 40, autoGiB},
	} {
		f.a.diskFree = func() uint64 { return c.free }
		f.gov.env.Resources.Disk.MaxBytes = c.limit
		f.a.askAt = time.Time{}
		f.step()
		if got := f.last().DiskBytes; got != c.want {
			t.Errorf("%d free, limit %d: sent %d, want %d", c.free, c.limit, got, c.want)
		}
	}
	if got := f.a.Status().State; got != "no_disk" {
		t.Errorf("state %q", got)
	}
}

// Pause sharing stops helping with models too, not only uploads.
func TestAutoDonorPausedByUser(t *testing.T) {
	f := newAutoFixture(t)
	paused := false
	f.a.guards = func() governor.GuardState {
		return governor.GuardState{IdleKnown: true, IdleFor: time.Hour, PowerKnown: true, MeteredKnown: true, Paused: paused}
	}
	if why := f.a.pausedBy(); why != "" {
		t.Fatalf("paused by %q, want nothing", why)
	}
	paused = true
	f.a.publish(f.clock, "", "")
	if s := f.a.Status(); s.State != "paused" || s.Reason != "user" {
		t.Fatalf("status = %+v, want paused by the user", s)
	}
}
