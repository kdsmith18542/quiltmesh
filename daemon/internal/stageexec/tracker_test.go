package stageexec

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

type fakeTracker struct {
	mu        sync.Mutex
	failTrack bool
	tracked   map[int]string
	tracks    []int
	untracks  []int
}

func (f *fakeTracker) TrackProcess(leaseID string, pid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failTrack {
		return errors.New("monitor down")
	}
	if f.tracked == nil {
		f.tracked = map[int]string{}
	}
	f.tracked[pid] = leaseID
	f.tracks = append(f.tracks, pid)
	return nil
}

func (f *fakeTracker) UntrackProcess(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.tracked, pid)
	f.untracks = append(f.untracks, pid)
}

func (f *fakeTracker) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tracked)
}

func stageWithTracker(t *testing.T, provider string, tr *fakeTracker) *Stage {
	t.Helper()
	stage, _ := testStage(t)
	stage.cfg.ExecutionProvider = provider
	stage.cfg.Tracker = tr
	return stage
}

func runOnce(t *testing.T, stage *Stage, lease string) error {
	t.Helper()
	in, data := testInput()
	_, _, _, err := stage.ExecuteStageTensorsMeasured(context.Background(), lease,
		[]sharedproto.StageTensor{{Tensor: in, Data: data}})
	return err
}

func TestAcceleratorStageHelperTrackedForEachExecution(t *testing.T) {
	tr := &fakeTracker{}
	stage := stageWithTracker(t, ProviderCUDA, tr)
	for i, lease := range []string{"lease-gpu-0001", "lease-gpu-0002"} {
		if err := runOnce(t, stage, lease); err != nil {
			t.Fatalf("execute %d: %v", i, err)
		}
	}
	stage.execMu.Lock()
	pid := stage.helperPIDLocked()
	stage.execMu.Unlock()
	if pid <= 0 {
		t.Fatal("warm helper not running")
	}
	if len(tr.tracks) != 2 || tr.tracks[0] != pid || tr.tracks[1] != pid {
		t.Fatalf("tracked pids = %v, want the warm helper %d twice", tr.tracks, pid)
	}
	if len(tr.untracks) != 2 || tr.live() != 0 {
		t.Fatalf("untracked = %v live = %d; every execution must untrack", tr.untracks, tr.live())
	}
}

func TestAcceleratorStageRefusedWhenMonitorTrackingFails(t *testing.T) {
	tr := &fakeTracker{failTrack: true}
	stage := stageWithTracker(t, ProviderCUDA, tr)
	if err := runOnce(t, stage, "lease-gpu-0001"); !errors.Is(err, ErrMonitorUnavailable) {
		t.Fatalf("error = %v, want ErrMonitorUnavailable", err)
	}
	stage.execMu.Lock()
	pid := stage.helperPIDLocked()
	stage.execMu.Unlock()
	if pid != 0 {
		t.Fatalf("helper %d still running after refused tracking; an unmetered GPU helper must be stopped", pid)
	}
}

func TestCPUStageNeverTracked(t *testing.T) {
	tr := &fakeTracker{}
	stage := stageWithTracker(t, ProviderCPU, tr)
	if err := runOnce(t, stage, "lease-cpu-0001"); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(tr.tracks) != 0 {
		t.Fatalf("CPU stage tracked %v; the GPU monitor must not meter CPU helpers", tr.tracks)
	}
}
