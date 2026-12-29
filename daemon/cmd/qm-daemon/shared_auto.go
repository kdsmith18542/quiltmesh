package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/api"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

const (
	// chainRuntime names the stage runtime in assignment requests.
	chainRuntime   = "skippy-chain-1"
	autoFile       = "shared-auto.json"
	autoTick       = time.Second
	autoAskEvery   = 30 * time.Minute
	autoAskRetry   = time.Minute
	autoMoveEvery  = 24 * time.Hour
	autoUnseen     = 2 * time.Minute
	autoMemoryStep = 256 << 20
	// A donor whose stage fails to load autoLoadTries times in a row would fail
	// everyone it is picked for, so it leaves for autoLoadRest.
	autoLoadTries = 3
	autoLoadRest  = 10 * time.Minute
)

// autoSaved is what a donor keeps across restarts.
type autoSaved struct {
	Run   *tracker.AssignRun `json:"run,omitempty"`
	Moved time.Time          `json:"moved"`
}

type autoRunning struct {
	run    tracker.AssignRun
	model  chainplan.Model
	plan   *sharedDonorPlan
	cancel context.CancelFunc
	done   <-chan struct{}
	ready  time.Time // when it first became ready to serve
}

// autoDonor asks the tracker which layers to hold and runs a chain donor for
// them.
type autoDonor struct {
	trackers []string
	http     *http.Client
	key      ed25519.PrivateKey
	models   []chainplan.Model
	gov      governor.Controller
	guards   func() governor.GuardState
	stateDir string
	// runtime is empty when this PC cannot run a stage.
	runtime string
	// allowance is the memory a donor of resource may use.
	allowance func(governor.Envelope, governor.ResourceKind) (uint64, bool)
	// diskFree is what a download may still take.
	diskFree func() uint64
	// build makes the plan for run; loaded is told whether each of its stages
	// loaded.
	build func(run tracker.AssignRun, m chainplan.Model, resource governor.ResourceKind, loaded func(error)) (*sharedDonorPlan, error)
	// start runs the donor until ctx ends and closes the channel.
	start func(ctx context.Context, plan *sharedDonorPlan) <-chan struct{}
	now   func() time.Time
	tick  time.Duration

	// gpuBad is set once the graphics card could not load a stage, until the
	// user turns it off or the app restarts.
	gpuBad     atomic.Bool
	loadFailed atomic.Int32 // loads that failed in a row
	restUntil  time.Time    // owned by run

	mu      sync.Mutex
	status  api.HelpStatus
	running *autoRunning

	// Owned by run.
	saved    autoSaved
	askAt    time.Time
	askedMem uint64
	askedRes governor.ResourceKind
	answer   string // state shown while no donor runs
	problem  string // reason shown with it
}

// checkAssignment refuses a run that the signed catalogue or this PC's limits
// do not allow.
func checkAssignment(run tracker.AssignRun, models []chainplan.Model, allowance, diskFree uint64) (*chainplan.Model, error) {
	for i := range models {
		m := &models[i]
		if m.Manifest != run.Manifest {
			continue
		}
		if err := chainplan.ValidateRun(uint64(m.Layers), uint64(run.LayerStart), uint64(run.LayerEnd)); err != nil {
			return nil, errors.New("assigned layer range is not part of the model")
		}
		start, end := int(run.LayerStart), int(run.LayerEnd)
		if m.RunCost(start, end) > allowance {
			return nil, errors.New("assigned layers need more memory than the share allows")
		}
		if m.RunDisk(start, end) > diskFree {
			return nil, errAssignmentDisk
		}
		return m, nil
	}
	return nil, errors.New("assigned model is not shared by this catalogue")
}

var errAssignmentDisk = errors.New("assigned layers need more disk than is free")

// Status reports what the donor is doing.
func (a *autoDonor) Status() api.HelpStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status
}

func (a *autoDonor) run(ctx context.Context) {
	a.load()
	tick := a.tick
	if tick <= 0 {
		tick = autoTick
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	defer a.stop()
	for {
		a.step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *autoDonor) step(ctx context.Context) {
	now := a.now()
	if r := a.running; r != nil {
		select {
		case <-r.done:
			a.stop()
		default:
		}
	}
	env := a.gov.Envelope()
	resource := governor.ResourceCPU
	if !env.Resources.GPU.Enabled {
		a.gpuBad.Store(false)
	}
	if env.Resources.GPU.Enabled && env.Resources.GPU.VRAMBytes > 0 && !a.gpuBad.Load() {
		// The share covers both, so a PC without a usable card comes here too.
		if _, ok := a.allowance(env, governor.ResourceGPU); ok {
			resource = governor.ResourceGPU
		}
	}
	if r := a.running; r != nil && a.gpuBad.Load() && r.plan.Resource == governor.ResourceGPU {
		a.stop()
	}
	allowance, ok := a.allowance(env, resource)
	if !ok {
		a.stop()
		a.askAt, a.askedMem, a.answer, a.problem = time.Time{}, 0, "", ""
		a.publish(now, "off", "")
		return
	}
	if a.loadFailed.Load() >= autoLoadTries {
		log.Printf("shared donor: the stage did not load %d times in a row, trying again in %s", autoLoadTries, autoLoadRest)
		a.stop()
		// One more failure after the rest is enough for the next.
		a.loadFailed.Store(autoLoadTries - 1)
		a.restUntil, a.askAt = now.Add(autoLoadRest), time.Time{}
	}
	if now.Before(a.restUntil) {
		a.publish(now, "waiting", "load_failed")
		return
	}
	mem := allowance / autoMemoryStep * autoMemoryStep
	// A run that no longer fits stops at once, with or without a tracker.
	if r := a.running; r != nil {
		cost, draft := r.model.RunCost(int(r.run.LayerStart), int(r.run.LayerEnd)), r.plan.Chain.draftMemory()
		if cost+draft > allowance {
			a.stop()
			if draft > 0 {
				a.askAt = time.Time{} // it may still fit without the draft
			}
		}
	}
	if a.askAt.IsZero() || !now.Before(a.askAt) || mem != a.askedMem || resource != a.askedRes {
		a.ask(ctx, now, mem, allowance, resource)
	}
	a.publish(now, a.answer, a.problem)
}

// askedDisk is the free disk space to tell the tracker, rounded down. It is 0,
// which leaves it out, while no run the donor could get needs more.
func askedDisk(models []chainplan.Model, mem, free uint64) uint64 {
	if free >= chainplan.DiskNeeded(models, mem) {
		return 0
	}
	return max(1, free/tracker.AssignDiskStep) * tracker.AssignDiskStep
}

func (a *autoDonor) ask(ctx context.Context, now time.Time, mem, allowance uint64, resource governor.ResourceKind) {
	a.askedMem, a.askedRes, a.askAt = mem, resource, now.Add(autoAskEvery)
	if mem == 0 && a.runtime != "" {
		a.stop()
		a.answer, a.problem = "too_small", ""
		return
	}
	req := tracker.AssignRequest{MemoryBytes: mem, Resource: "cpu", Runtime: a.runtime, Held: a.saved.Run}
	if resource == governor.ResourceGPU {
		req.Resource = "gpu"
	}
	req.DiskBytes = askedDisk(a.models, mem, min(a.diskFree(), a.gov.Envelope().Resources.Disk.MaxBytes))
	if r := a.running; r != nil {
		held := r.run
		req.Held = &held
	}
	resp, err := a.send(ctx, req, now)
	if err != nil {
		a.askAt = now.Add(autoAskRetry)
		a.answer, a.problem = "waiting", "tracker"
		return
	}
	a.problem = ""
	if a.runtime == "" {
		a.stop()
		a.answer = "unsupported"
		return
	}
	if resp.Run == nil {
		switch chainplan.Reason(resp.Reason) {
		case "too_small":
			a.stop()
			a.answer = "too_small"
		case "unsupported":
			a.stop()
			a.answer = "unsupported"
		case chainplan.NoDisk:
			a.answer = "no_disk"
		default:
			a.answer = "waiting"
		}
		return
	}
	a.take(ctx, now, *resp.Run, allowance, resource)
}

// take starts the donor for run, unless it already runs or may not move yet.
func (a *autoDonor) take(ctx context.Context, now time.Time, run tracker.AssignRun, allowance uint64, resource governor.ResourceKind) {
	r := a.running
	if r != nil && r.run == run {
		return
	}
	disk := a.diskFree()
	if a.saved.Run != nil && *a.saved.Run == run {
		disk = math.MaxUint64 // already downloaded, or being
	}
	m, err := checkAssignment(run, a.models, allowance, disk)
	if err != nil {
		log.Printf("shared donor: %v", err)
		a.answer, a.problem = "waiting", "refused"
		if errors.Is(err, errAssignmentDisk) {
			a.answer, a.problem = "no_disk", ""
		}
		return
	}
	if r != nil && now.Sub(a.saved.Moved) < autoMoveEvery {
		return
	}
	plan, err := a.build(run, *m, resource, a.stageLoaded)
	if err != nil {
		log.Printf("shared donor: %v", err)
		a.answer, a.problem = "waiting", "refused"
		return
	}
	if r != nil {
		a.saved.Moved = now
		a.stop()
	}
	a.saved.Run = &run
	a.save()
	runCtx, cancel := context.WithCancel(ctx)
	next := &autoRunning{run: run, model: *m, plan: plan, cancel: cancel, done: a.start(runCtx, plan)}
	a.mu.Lock()
	a.running = next
	a.mu.Unlock()
	a.answer = "waiting"
}

// stageLoaded counts loads that fail in a row. A graphics card that failed is
// not counted: the donor goes on with the CPU.
func (a *autoDonor) stageLoaded(err error) {
	switch {
	case err == nil:
		a.loadFailed.Store(0)
	case errors.Is(err, skippy.ErrGPU):
		a.gpuBad.Store(true)
	default:
		a.loadFailed.Add(1)
	}
}

func (a *autoDonor) send(ctx context.Context, req tracker.AssignRequest, now time.Time) (tracker.AssignResponse, error) {
	signed, err := tracker.SignAssign(req, a.key, now)
	if err != nil {
		return tracker.AssignResponse{}, err
	}
	err = errors.New("no tracker configured")
	for _, raw := range a.trackers {
		base := strings.TrimSpace(raw)
		if base == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, callErr := tracker.NewClient(base, a.http).Assign(callCtx, signed)
		cancel()
		if callErr == nil {
			return resp, nil
		}
		err = callErr
	}
	return tracker.AssignResponse{}, err
}

// stop ends the running donor and waits for it, so that its ports are free.
func (a *autoDonor) stop() {
	r := a.running
	if r == nil {
		return
	}
	r.cancel()
	<-r.done
	a.mu.Lock()
	a.running = nil
	a.mu.Unlock()
}

// publish sets the status from the running donor, or else from state and reason.
func (a *autoDonor) publish(now time.Time, state, reason string) {
	s := api.HelpStatus{State: state, Reason: reason}
	if s.State == "" {
		s.State = "waiting"
	}
	if r := a.running; r != nil && r.plan.Chain != nil {
		start, end := int(r.run.LayerStart), int(r.run.LayerEnd)
		s.Model, s.LayerStart, s.LayerEnd = r.model.ID, start, end
		s.Bytes = r.model.RunDisk(start, end)
		var draft uint64
		if r.plan.Chain.draftMemory() > 0 {
			draft = r.plan.Chain.draft.Disk
			s.Bytes += draft
		}
		phase := r.plan.Chain.state.get()
		s.State = "fetching"
		if phase == phaseReady || phase == phaseServing {
			if r.ready.IsZero() {
				r.ready = now
			}
			s.State = "helping"
			s.FetchedBytes = s.Bytes
		} else if r.plan.Chain.sliceDir != "" {
			used, err := slicesSize(r.plan.Chain.sliceDir)
			if err == nil && draft > 0 {
				var more uint64
				more, err = slicesSize(r.plan.Chain.draft.tiles.dir)
				used += more
			}
			if err == nil {
				s.FetchedBytes = min(used, s.Bytes)
			}
		}
		if seen := r.plan.Chain.state.lastSeen(); !seen.IsZero() {
			s.SeenAt = &seen
		}
		if s.State == "helping" && phase == phaseReady && now.Sub(r.ready) >= autoUnseen &&
			(s.SeenAt == nil || now.Sub(*s.SeenAt) >= autoUnseen) {
			s.State = "unseen"
		}
		if s.State == "helping" && a.gpuBad.Load() {
			s.Reason = "gpu_failed"
		}
	}
	if s.State != "off" && s.State != "too_small" && s.State != "unsupported" {
		if why := a.pausedBy(); why != "" {
			s.State, s.Reason = "paused", why
		}
	}
	a.mu.Lock()
	a.status = s
	a.mu.Unlock()
}

// pausedBy names the guard that stops donating now, or nothing.
func (a *autoDonor) pausedBy() string {
	g := a.guards()
	if sliceAllowed(a.gov, func() governor.GuardState { return g }) == nil {
		return ""
	}
	switch {
	case g.Paused:
		return "user"
	case g.OnBattery:
		return "battery"
	case g.Metered:
		return "metered"
	case !g.MeteredKnown:
		return "metered_unknown"
	default:
		return "idle"
	}
}

func (a *autoDonor) load() {
	raw, err := os.ReadFile(filepath.Join(a.stateDir, autoFile))
	if err != nil {
		return
	}
	var s autoSaved
	if json.Unmarshal(raw, &s) != nil {
		return
	}
	if h := s.Run; h != nil && (h.LayerStart >= h.LayerEnd || !strings.HasPrefix(h.Manifest, "man:")) {
		s.Run = nil
	}
	a.saved = s
}

func (a *autoDonor) save() {
	raw, err := json.Marshal(a.saved)
	if err != nil {
		return
	}
	path := filepath.Join(a.stateDir, autoFile)
	if err := os.WriteFile(path+".tmp", raw, 0o600); err == nil {
		if err = securefile.Restrict(path + ".tmp"); err == nil {
			err = os.Rename(path+".tmp", path)
		}
		if err == nil {
			err = securefile.Restrict(path)
		}
		if err != nil {
			log.Printf("shared donor: the assignment was not saved")
		}
	}
}
