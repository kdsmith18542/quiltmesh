package watchdog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

type monitorSampler struct {
	mu      sync.Mutex
	samples []hardware.GPUSample
	calls   int
}

func (s *monitorSampler) Sample(context.Context) (hardware.GPUSample, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.calls
	s.calls++
	if len(s.samples) == 0 {
		return hardware.GPUSample{}, nil
	}
	if i >= len(s.samples) {
		i = len(s.samples) - 1
	}
	return s.samples[i], nil
}

func TestWatchdogResourceMonitorProcessTrackingAndVRAMKill(t *testing.T) {
	sampler := &monitorSampler{samples: []hardware.GPUSample{
		{
			Available: true, Source: "fake-gpu", BusyPct: 10,
			BusyTotalKnown: true, BusyTotal: 100 * time.Millisecond,
			VRAMUsedBytes: 512 << 20, VRAMTotalBytes: 8 << 30, ProcessesKnown: true,
			Processes: []hardware.GPUProcessUsage{{PID: 4242, VRAMBytes: 512 << 20}},
		},
		{
			Available: true, Source: "fake-gpu", BusyPct: 10,
			BusyTotalKnown: true, BusyTotal: 150 * time.Millisecond,
			VRAMUsedBytes: 1200 << 20, VRAMTotalBytes: 8 << 30, ProcessesKnown: true,
			Processes: []hardware.GPUProcessUsage{{PID: 4242, VRAMBytes: 1200 << 20}},
		},
		{
			Available: true, Source: "fake-gpu", BusyPct: 10,
			BusyTotalKnown: true, BusyTotal: 150 * time.Millisecond,
			VRAMUsedBytes: 100 << 20, VRAMTotalBytes: 8 << 30, ProcessesKnown: true,
			Processes: []hardware.GPUProcessUsage{{PID: 5151, VRAMBytes: 100 << 20}},
		},
		{
			Available: true, Source: "fake-gpu", BusyPct: 10,
			BusyTotalKnown: true, BusyTotal: 150 * time.Millisecond,
			VRAMUsedBytes: 2 << 30, VRAMTotalBytes: 8 << 30, ProcessesKnown: true,
			Processes: []hardware.GPUProcessUsage{{PID: 7777, VRAMBytes: 2 << 30}},
		},
	}}
	var killMu sync.Mutex
	var killed []int
	store, err := OpenEnvelopeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(ServerConfig{
		Store:       store,
		APIToken:    "api-secret",
		NativeToken: "native-secret",
		GuardTTL:    time.Second,
		GPUSampler:  sampler,
		KillProcess: func(pid int) error {
			killMu.Lock()
			killed = append(killed, pid)
			killMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	auth := map[string]string{"Authorization": "Bearer api-secret"}

	env := sharedEnvelope()
	env.Resources.GPU.Enabled = true
	env.Resources.GPU.VRAMBytes = 1 << 30
	if _, err := srv.applyEnvelope(env, true); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(ClientConfig{URL: ts.URL, Token: "api-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.ReportGuards(validGuards()); err != nil {
		t.Fatal(err)
	}
	lease, err := client.GrantLease(time.Now())
	if err != nil {
		t.Fatal(err)
	}

	// Process registration requires watchdog auth and an active lease.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/processes", nil)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated process track status = %d", resp.StatusCode)
	}
	if err := client.TrackProcess("lease-unknown", 4242); err == nil {
		t.Fatal("accepted process tracking with unknown lease")
	}
	if err := client.TrackProcess(lease.ID, 0); err == nil {
		t.Fatal("accepted zero pid tracking")
	}
	if err := client.TrackProcess(lease.ID, 4242); err != nil {
		t.Fatal(err)
	}

	// First sample establishes the GPU busy baseline; under-cap VRAM is kept.
	snap := srv.Monitor().Sample(context.Background())
	if !snap.Available || snap.GPUBusy != 0 || snap.KillCount != 0 || snap.TrackedProcesses != 1 {
		t.Fatalf("baseline sample = %+v", snap)
	}
	if killMu.Lock(); len(killed) != 0 {
		got := append([]int(nil), killed...)
		killMu.Unlock()
		t.Fatalf("baseline sample killed %v", got)
	} else {
		killMu.Unlock()
	}

	// Second sample measures 50 ms GPU busy and kills the tracked donor
	// above its VRAM cap (the 1 GiB envelope limit clamped to 10% of the
	// fake 8 GiB card), revoking its lease.
	snap = srv.Monitor().Sample(context.Background())
	wantCap := uint64(8<<30) / 10
	if snap.GPUBusy != 50*time.Millisecond || snap.KillCount != 1 ||
		snap.LastKillReason != governor.DenyVRAMExceeded || snap.LastKillBytes != 1200<<20 ||
		snap.VRAMLimitBytes != wantCap || snap.VRAMOvershootBytes != 1200<<20-wantCap || snap.TrackedProcesses != 0 {
		t.Fatalf("over-limit sample = %+v", snap)
	}
	killMu.Lock()
	if len(killed) != 1 || killed[0] != 4242 {
		killMu.Unlock()
		t.Fatalf("killed = %v, want [4242]", killed)
	}
	killMu.Unlock()
	goSnap := srv.Snapshot()
	if goSnap.ActiveLeases != 0 || goSnap.GPU.WindowSpent != 50*time.Millisecond {
		t.Fatalf("governor after kill = %+v", goSnap)
	}

	// Client status carries the metadata-only resource snapshot.
	cSnap := client.Snapshot(time.Now())
	if cSnap.Resources == nil || cSnap.Resources.KillCount != 1 ||
		cSnap.Resources.LastKillReason != governor.DenyVRAMExceeded ||
		cSnap.Resources.GPUBusy != 50*time.Millisecond ||
		cSnap.Resources.VRAMLimitBytes != 1<<30 {
		t.Fatalf("client resource snapshot = %+v", cSnap.Resources)
	}

	// A new tracked donor under the cap survives; after untracking, an
	// over-cap PID that is not registered is never killed.
	lease2, err := client.GrantLease(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := client.TrackProcess(lease2.ID, 5151); err != nil {
		t.Fatal(err)
	}
	snap = srv.Monitor().Sample(context.Background())
	if snap.KillCount != 1 || snap.TrackedProcesses != 1 || snap.VRAMTrackedBytes != 100<<20 {
		t.Fatalf("under-cap tracked sample = %+v", snap)
	}
	client.UntrackProcess(5151)
	snap = srv.Monitor().Sample(context.Background())
	if snap.KillCount != 1 || snap.TrackedProcesses != 0 {
		t.Fatalf("untracked over-cap sample = %+v", snap)
	}
	killMu.Lock()
	if len(killed) != 1 {
		killMu.Unlock()
		t.Fatalf("untracked PID was killed: %v", killed)
	}
	killMu.Unlock()

	// The endpoint authenticates and rejects malformed untrack paths.
	resp, _ = doJSON(t, http.MethodDelete, ts.URL+"/v1/processes/not-a-pid", nil, auth)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed untrack status = %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodDelete, ts.URL+"/v1/processes/5151", nil, auth)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("untrack status = %d", resp.StatusCode)
	}
}

func TestWatchdogRunMonitorLoopSamplesAndStops(t *testing.T) {
	calls := make(chan struct{}, 8)
	var samplerFunc hardware.GPUSampler = funcSamplerWatchdog(func(ctx context.Context) (hardware.GPUSample, error) {
		select {
		case calls <- struct{}{}:
		default:
		}
		return hardware.GPUSample{Available: true, ProcessesKnown: true, Source: "loop"}, nil
	})
	store, err := OpenEnvelopeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(ServerConfig{
		Store:       store,
		APIToken:    "api-secret",
		NativeToken: "native-secret",
		GPUSampler:  samplerFunc,
		KillProcess: func(int) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	env := sharedEnvelope()
	env.Resources.GPU.Enabled = true
	if _, err := srv.applyEnvelope(env, true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		srv.RunMonitor(ctx, 5*time.Millisecond)
		close(done)
	}()
	select {
	case <-calls:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("RunMonitor did not sample")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunMonitor did not stop on cancel")
	}
}

type funcSamplerWatchdog func(context.Context) (hardware.GPUSample, error)

func (f funcSamplerWatchdog) Sample(ctx context.Context) (hardware.GPUSample, error) {
	return f(ctx)
}
