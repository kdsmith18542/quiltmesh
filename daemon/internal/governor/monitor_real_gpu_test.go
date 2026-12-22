package governor_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

// TestRealGPUMonitorMetersAndKillsTrackedProcess runs a real CUDA/Vulkan
// llama-server as a stand-in for a GPU stage helper, registers it through
// Governor.TrackProcess (the call the stage executor makes) and checks, on
// real hardware, that measured GPU busy time is charged to the GPU duty cap
// and that the process is killed once its VRAM exceeds a lowered cap.
//
//	QM_REAL_GPU_LLAMA_SERVER=/path/to/llama-server QM_REAL_GPU_MODEL=/path/to/small.gguf \
//	  go test ./internal/governor -run TestRealGPUMonitor -v
func TestRealGPUMonitorMetersAndKillsTrackedProcess(t *testing.T) {
	server, model := os.Getenv("QM_REAL_GPU_LLAMA_SERVER"), os.Getenv("QM_REAL_GPU_MODEL")
	if server == "" || model == "" {
		t.Skip("QM_REAL_GPU_LLAMA_SERVER / QM_REAL_GPU_MODEL not set")
	}
	start := time.Now()
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.GPU.Enabled = true
	gov, err := governor.New(env, start)
	if err != nil {
		t.Fatal(err)
	}
	var kills []string
	mon, err := governor.NewResourceMonitor(governor.ResourceMonitorConfig{
		Governor: gov, Sampler: &hardware.NVIDIASampler{},
		OnKill: func(reason governor.DenyReason, bytes uint64) {
			kills = append(kills, fmt.Sprintf("%s %d MiB", reason, bytes>>20))
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cmd := exec.Command(server, "-m", model, "-ngl", "8", "-c", "512", "--host", "127.0.0.1", "--port", fmt.Sprint(port), "--log-disable")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	ready := false
	for i := 0; i < 120 && !ready; i++ {
		if resp, err := http.Get(base + "/health"); err == nil {
			ready = resp.StatusCode == 200
			resp.Body.Close()
		}
		if !ready {
			time.Sleep(250 * time.Millisecond)
		}
	}
	if !ready {
		t.Fatal("llama-server did not become ready")
	}

	lease, err := gov.GrantLease(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := gov.TrackProcess(lease.ID, cmd.Process.Pid); err != nil {
		t.Fatalf("track: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { // keep the GPU busy
		body := []byte(`{"prompt":"Count slowly from one to two hundred:","n_predict":256}`)
		for ctx.Err() == nil {
			if resp, err := http.Post(base+"/completion", "application/json", bytes.NewReader(body)); err == nil {
				resp.Body.Close()
			}
		}
	}()

	// Phase 1: under the VRAM cap the process is metered, not killed.
	var busy time.Duration
	var snap governor.ResourceSnapshot
	for i := 0; i < 12; i++ {
		time.Sleep(500 * time.Millisecond)
		if _, err := gov.RenewLease(lease.ID, time.Now()); err != nil {
			t.Fatalf("renew: %v", err)
		}
		snap = mon.Sample(context.Background())
		busy += snap.GPUBusy
	}
	t.Logf("phase 1: util=%.0f%% tracked VRAM=%d MiB cap=%d MiB busy charged=%v kills=%v",
		snap.GPUUtilPct, snap.VRAMTrackedBytes>>20, snap.VRAMLimitBytes>>20, busy, kills)
	if !snap.Available || !snap.ProcessesAttributed || snap.VRAMTrackedBytes == 0 {
		t.Fatalf("tracked process not attributed: %+v", snap)
	}
	if len(kills) != 0 {
		t.Fatalf("killed under the cap: %v", kills)
	}
	if busy <= 0 {
		t.Fatal("no GPU busy time charged to the duty cap")
	}

	// Phase 2: lower the VRAM cap below what the process holds.
	lowered := gov.Envelope()
	lowered.Resources.GPU.VRAMBytes = 32 << 20
	if err := gov.SyncEnvelope(lowered, time.Now()); err != nil {
		t.Fatalf("lower cap: %v", err)
	}
	snap = mon.Sample(context.Background())
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatalf("process survived a VRAM cap of 32 MiB: %+v", snap)
	}
	t.Logf("phase 2: overshoot=%d MiB kills=%v", snap.VRAMOvershootBytes>>20, kills)
	if len(kills) != 1 {
		t.Fatalf("kills = %v, want one VRAM kill", kills)
	}
}
