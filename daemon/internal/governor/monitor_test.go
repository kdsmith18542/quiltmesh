package governor

import (
	"context"
	"errors"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

type scriptedSampler struct {
	mu      sync.Mutex
	samples []hardware.GPUSample
	errs    []error
	calls   int
}

func (s *scriptedSampler) Sample(context.Context) (hardware.GPUSample, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.calls
	s.calls++
	if i >= len(s.samples) {
		if len(s.samples) == 0 {
			return hardware.GPUSample{}, nil
		}
		i = len(s.samples) - 1
	}
	var err error
	if i < len(s.errs) {
		err = s.errs[i]
	}
	return s.samples[i], err
}

type funcSampler func(context.Context) (hardware.GPUSample, error)

func (f funcSampler) Sample(ctx context.Context) (hardware.GPUSample, error) { return f(ctx) }

type monitorFixture struct {
	t      *testing.T
	gov    *Governor
	mon    *ResourceMonitor
	now    time.Time
	mu     sync.Mutex
	kills  []int
	killEr func(pid int) error
}

func newMonitorFixture(t *testing.T, sampler hardware.GPUSampler, mutate func(*Envelope)) *monitorFixture {
	t.Helper()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	env := DefaultEnvelope()
	env.SharePct = 10
	env.SharedMode = true
	env.Resources.GPU.Enabled = true
	env.Resources.GPU.VRAMBytes = 1 << 30
	env.LeaseMs = 10000
	if mutate != nil {
		mutate(&env)
	}
	gov, err := New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	f := &monitorFixture{t: t, gov: gov, now: now}
	mon, err := NewResourceMonitor(ResourceMonitorConfig{
		Governor: gov,
		Sampler:  sampler,
		Now:      func() time.Time { return f.now },
		Kill: func(pid int) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.killEr != nil {
				if err := f.killEr(pid); err != nil {
					return err
				}
			}
			f.kills = append(f.kills, pid)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.mon = mon
	return f
}

func (f *monitorFixture) grantLease() Lease {
	f.t.Helper()
	lease, err := f.gov.GrantLease(f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return lease
}

func (f *monitorFixture) killed() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.kills...)
}

func TestResourceMonitorDebitsMeasuredGPUBusyOnlyForTrackedDonors(t *testing.T) {
	sampler := &scriptedSampler{samples: []hardware.GPUSample{
		{Available: true, Source: "test-gpu", BusyTotalKnown: true, BusyTotal: 100 * time.Millisecond, ProcessesKnown: true},
		{Available: true, Source: "test-gpu", BusyTotalKnown: true, BusyTotal: 350 * time.Millisecond, ProcessesKnown: true},
		{Available: true, Source: "test-gpu", BusyTotalKnown: true, BusyTotal: 350 * time.Millisecond, ProcessesKnown: true},
		{Available: true, Source: "test-gpu", BusyTotalKnown: true, BusyTotal: 100 * time.Millisecond, ProcessesKnown: true},
		{Available: true, Source: "test-gpu", BusyTotalKnown: true, BusyTotal: 300 * time.Millisecond, ProcessesKnown: true},
	}}
	f := newMonitorFixture(t, sampler, nil)
	lease := f.grantLease()
	if err := f.mon.TrackProcess(lease.ID, 2001); err != nil {
		t.Fatal(err)
	}

	// First cumulative sample establishes a baseline; no prior interval is
	// charged to the donor.
	snap := f.mon.Sample(context.Background())
	if !snap.Available || snap.GPUBusy != 0 || snap.TrackedProcesses != 1 || !snap.ProcessesAttributed {
		t.Fatalf("baseline sample = %+v", snap)
	}
	if gpu, _ := f.gov.DutySnapshot(ResourceGPU, f.now); gpu.WindowSpent != 0 {
		t.Fatalf("baseline charged GPU duty: %+v", gpu)
	}

	f.now = f.now.Add(time.Second)
	snap = f.mon.Sample(context.Background())
	if snap.GPUBusy != 250*time.Millisecond || snap.Approximate || snap.Uncertainty != 0 {
		t.Fatalf("measured sample = %+v", snap)
	}
	// 250 ms busy at 10% duty also earns 25 ms during the busy time; only
	// the idle part of the interval is capped at the 250 ms burst.
	gpu, err := f.gov.DutySnapshot(ResourceGPU, f.now)
	if err != nil || gpu.WindowSpent != 250*time.Millisecond || gpu.Tokens != 25*time.Millisecond {
		t.Fatalf("GPU duty after debit = %+v err=%v", gpu, err)
	}
	gsnap := f.gov.Snapshot(f.now)
	if gsnap.Resources == nil || gsnap.Resources.GPUBusy != 250*time.Millisecond ||
		gsnap.Resources.VRAMLimitBytes != 1<<30 || gsnap.Resources.Source != "test-gpu" {
		t.Fatalf("governor snapshot resources = %+v", gsnap.Resources)
	}

	// No new busy time -> no new debit.
	f.now = f.now.Add(time.Second)
	snap = f.mon.Sample(context.Background())
	if snap.GPUBusy != 0 {
		t.Fatalf("zero-delta sample = %+v", snap)
	}
	gpu, _ = f.gov.DutySnapshot(ResourceGPU, f.now)
	if gpu.WindowSpent != 250*time.Millisecond {
		t.Fatalf("zero-delta sample changed duty: %+v", gpu)
	}

	// A backward counter is reported and not charged; subsequent deltas use
	// the reset baseline.
	f.now = f.now.Add(time.Second)
	snap = f.mon.Sample(context.Background())
	if snap.GPUBusy != 0 || snap.CounterResets != 1 || !snap.Approximate {
		t.Fatalf("counter reset sample = %+v", snap)
	}
	gpu, _ = f.gov.DutySnapshot(ResourceGPU, f.now)
	if gpu.WindowSpent != 250*time.Millisecond {
		t.Fatalf("counter reset charged duty: %+v", gpu)
	}
	f.now = f.now.Add(time.Second)
	snap = f.mon.Sample(context.Background())
	if snap.GPUBusy != 200*time.Millisecond || snap.CounterResets != 1 {
		t.Fatalf("post-reset sample = %+v", snap)
	}
	gpu, _ = f.gov.DutySnapshot(ResourceGPU, f.now)
	if gpu.WindowSpent != 450*time.Millisecond {
		t.Fatalf("post-reset GPU duty = %+v", gpu)
	}

	// Without a tracked donor, machine GPU activity is Local/other use and
	// must never debit the donation bucket.
	localSampler := &scriptedSampler{samples: []hardware.GPUSample{
		{Available: true, BusyTotalKnown: true, BusyTotal: 500 * time.Millisecond, ProcessesKnown: true,
			VRAMUsedBytes: 8 << 30, Processes: []hardware.GPUProcessUsage{{PID: 9999, VRAMBytes: 8 << 30}}},
		{Available: true, BusyTotalKnown: true, BusyTotal: 2000 * time.Millisecond, ProcessesKnown: true,
			VRAMUsedBytes: 8 << 30, Processes: []hardware.GPUProcessUsage{{PID: 9999, VRAMBytes: 8 << 30}}},
	}}
	fl := newMonitorFixture(t, localSampler, nil)
	fl.mon.Sample(context.Background())
	fl.now = fl.now.Add(time.Second)
	snap = fl.mon.Sample(context.Background())
	if !snap.Available || snap.GPUBusy != 0 || snap.KillCount != 0 || len(fl.killed()) != 0 {
		t.Fatalf("local GPU activity sample = %+v kills=%v", snap, fl.killed())
	}
	if gpu, _ := fl.gov.DutySnapshot(ResourceGPU, fl.now); gpu.WindowSpent != 0 {
		t.Fatalf("local GPU activity debited donation bucket: %+v", gpu)
	}
}

func TestResourceMonitorIntegratesUtilizationWhenNoBusyCounter(t *testing.T) {
	sampler := &scriptedSampler{samples: []hardware.GPUSample{
		{Available: true, Source: "nvidia-smi", BusyPct: 50, ProcessesKnown: true},
		{Available: true, Source: "nvidia-smi", BusyPct: 50, ProcessesKnown: true},
	}}
	f := newMonitorFixture(t, sampler, nil)
	lease := f.grantLease()
	if err := f.mon.TrackProcess(lease.ID, 2100); err != nil {
		t.Fatal(err)
	}
	f.mon.Sample(context.Background())
	f.now = f.now.Add(time.Second)
	snap := f.mon.Sample(context.Background())
	if snap.GPUBusy != 500*time.Millisecond || !snap.Approximate || snap.Uncertainty != time.Second {
		t.Fatalf("utilization sample = %+v", snap)
	}
	gpu, _ := f.gov.DutySnapshot(ResourceGPU, f.now)
	if gpu.WindowSpent != 500*time.Millisecond {
		t.Fatalf("utilization GPU duty = %+v", gpu)
	}
	// Measured GPU-busy debit feeds the same duty bucket that gates the next
	// GPU quantum, so over-budget work stops at the quantum boundary.
	guards := GuardState{IdleKnown: true, IdleFor: time.Hour, PowerKnown: true, MeteredKnown: true}
	if ok, reason := f.gov.CanStartQuantum(lease.ID, ResourceGPU, guards, f.now, 50*time.Millisecond); ok || reason != DenyDutyBudget {
		t.Fatalf("CanStartQuantum after measured GPU busy = %v (%s), want duty_budget denial", ok, reason)
	}
}

func TestResourceMonitorKillsTrackedProcessesOverVRAMLimit(t *testing.T) {
	sampler := &scriptedSampler{samples: []hardware.GPUSample{
		{
			Available: true, Source: "test-gpu", ProcessesKnown: true,
			VRAMUsedBytes: 9 << 30,
			Processes: []hardware.GPUProcessUsage{
				{PID: 999, VRAMBytes: 8 << 30},   // untracked user/Local process
				{PID: 202, VRAMBytes: 500 << 20}, // smaller donor
				{PID: 201, VRAMBytes: 700 << 20}, // larger donor
			},
		},
		{
			Available: true, Source: "test-gpu", ProcessesKnown: true,
			VRAMUsedBytes: 500 << 20,
			Processes: []hardware.GPUProcessUsage{
				{PID: 999, VRAMBytes: 8 << 30},
				{PID: 202, VRAMBytes: 500 << 20},
			},
		},
		{
			Available: true, Source: "test-gpu", ProcessesKnown: true,
			VRAMUsedBytes: 500 << 20,
			Processes: []hardware.GPUProcessUsage{
				{PID: 999, VRAMBytes: 8 << 30},
				{PID: 202, VRAMBytes: 500 << 20},
			},
		},
	}}
	f := newMonitorFixture(t, sampler, nil)
	lease1 := f.grantLease()
	lease2 := f.grantLease()
	if err := f.mon.TrackProcess(lease1.ID, 201); err != nil {
		t.Fatal(err)
	}
	if err := f.mon.TrackProcess(lease2.ID, 202); err != nil {
		t.Fatal(err)
	}

	snap := f.mon.Sample(context.Background())
	if got := f.killed(); len(got) != 1 || got[0] != 201 {
		t.Fatalf("kills = %v, want largest tracked donor [201] only", got)
	}
	if snap.KillCount != 1 || snap.KillFailures != 0 || snap.LastKillReason != DenyVRAMExceeded ||
		snap.LastKillBytes != 700<<20 || snap.VRAMOvershootBytes != 176<<20 ||
		snap.VRAMTrackedBytes != 500<<20 || snap.TrackedProcesses != 1 || snap.VRAMLimitBytes != 1<<30 {
		t.Fatalf("vram kill snapshot = %+v", snap)
	}
	if err := f.gov.ValidateLease(lease1.ID, f.now); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("killed donor lease still valid: %v", err)
	}
	if err := f.gov.ValidateLease(lease2.ID, f.now); err != nil {
		t.Fatalf("surviving donor lease invalid: %v", err)
	}

	// A lower UI cap kills the remaining tracked donor on the next sample.
	lower := f.gov.Envelope()
	lower.Resources.GPU.VRAMBytes = 200 << 20
	if _, err := f.gov.ApplyUIUpdate(lower, f.now); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(500 * time.Millisecond)
	snap = f.mon.Sample(context.Background())
	if got := f.killed(); len(got) != 2 || got[1] != 202 {
		t.Fatalf("kills after cap lower = %v", got)
	}
	if snap.KillCount != 2 || snap.LastKillReason != DenyVRAMExceeded || snap.LastKillBytes != 500<<20 ||
		snap.VRAMOvershootBytes != 300<<20 || snap.VRAMTrackedBytes != 0 || snap.TrackedProcesses != 0 {
		t.Fatalf("lowered-cap snapshot = %+v", snap)
	}
	if snap.VRAMLimitBytes != 200<<20 {
		t.Fatalf("snapshot limit = %d, want 200 MiB", snap.VRAMLimitBytes)
	}
	if active := f.gov.Leases(f.now); len(active) != 0 {
		t.Fatalf("leases after kills = %+v", active)
	}

	// Untracked/other-GPU processes are never killed even above the cap.
	f.now = f.now.Add(500 * time.Millisecond)
	snap = f.mon.Sample(context.Background())
	if got := f.killed(); len(got) != 2 || snap.KillCount != 2 {
		t.Fatalf("untracked process was killed: kills=%v snap=%+v", got, snap)
	}
}

func TestResourceMonitorKillFailureTracksAndRetries(t *testing.T) {
	sampler := &scriptedSampler{samples: []hardware.GPUSample{
		{Available: true, ProcessesKnown: true, Processes: []hardware.GPUProcessUsage{
			{PID: 301, VRAMBytes: 800 << 20},
			{PID: 302, VRAMBytes: 600 << 20},
		}},
	}}
	f := newMonitorFixture(t, sampler, nil)
	f.killEr = func(pid int) error {
		if pid == 301 {
			return errors.New("operation not permitted")
		}
		return nil
	}
	lease1 := f.grantLease()
	lease2 := f.grantLease()
	if err := f.mon.TrackProcess(lease1.ID, 301); err != nil {
		t.Fatal(err)
	}
	if err := f.mon.TrackProcess(lease2.ID, 302); err != nil {
		t.Fatal(err)
	}
	snap := f.mon.Sample(context.Background())
	if got := f.killed(); len(got) != 1 || got[0] != 302 {
		t.Fatalf("kills = %v, want [302]", got)
	}
	if snap.KillCount != 1 || snap.KillFailures != 1 || snap.TrackedProcesses != 1 ||
		snap.VRAMTrackedBytes != 800<<20 || snap.VRAMOvershootBytes != 376<<20 {
		t.Fatalf("kill failure snapshot = %+v", snap)
	}
	// The failed PID stays tracked so the next sample retries; the killed
	// PID's lease is revoked while the failed PID keeps its lease.
	if err := f.gov.ValidateLease(lease2.ID, f.now); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("killed lease still valid: %v", err)
	}
	if err := f.gov.ValidateLease(lease1.ID, f.now); err != nil {
		t.Fatalf("failed-kill lease revoked: %v", err)
	}
	f.mon.UntrackProcess(301)
	if snap := f.mon.Snapshot(f.now); snap.TrackedProcesses != 0 {
		t.Fatalf("untrack left tracked process: %+v", snap)
	}
}

func TestResourceMonitorFailsClosedOnUnavailableOrUnattributedMetering(t *testing.T) {
	// Sampler error while GPU donation is active kills tracked donors and
	// revokes their lease rather than letting usage go unmetered.
	busySample := hardware.GPUSample{Available: true, BusyTotalKnown: true, BusyTotal: time.Second, ProcessesKnown: true}
	f := newMonitorFixture(t, &scriptedSampler{
		samples: []hardware.GPUSample{busySample, busySample, busySample, busySample},
		errs:    []error{errors.New("nvidia-smi failed"), nil, nil, nil},
	}, nil)
	lease := f.grantLease()
	if err := f.mon.TrackProcess(lease.ID, 401); err != nil {
		t.Fatal(err)
	}
	snap := f.mon.Sample(context.Background())
	if snap.Available || snap.Reason != DenyGPUMeterUnavailable || snap.LastKillReason != DenyGPUMeterUnavailable ||
		snap.TrackedProcesses != 0 || snap.KillCount != 1 {
		t.Fatalf("unavailable sample = %+v", snap)
	}
	if got := f.killed(); len(got) != 1 || got[0] != 401 {
		t.Fatalf("unavailable kills = %v", got)
	}
	if gpu, _ := f.gov.DutySnapshot(ResourceGPU, f.now); gpu.WindowSpent != 0 {
		t.Fatalf("unavailable sample debited GPU: %+v", gpu)
	}
	if err := f.gov.ValidateLease(lease.ID, f.now); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("failing-closed lease still valid: %v", err)
	}

	// Available GPU counters with unknown per-process attribution cannot
	// attribute donor VRAM, so it fails closed the same way.
	f2 := newMonitorFixture(t, &scriptedSampler{samples: []hardware.GPUSample{
		{Available: true, ProcessesKnown: false, VRAMUsedBytes: 512 << 20},
	}}, nil)
	lease2 := f2.grantLease()
	if err := f2.mon.TrackProcess(lease2.ID, 402); err != nil {
		t.Fatal(err)
	}
	snap = f2.mon.Sample(context.Background())
	if !snap.Available || snap.ProcessesAttributed || snap.LastKillReason != DenyVRAMUnverified || snap.KillCount != 1 {
		t.Fatalf("unattributed sample = %+v", snap)
	}
	if got := f2.killed(); len(got) != 1 || got[0] != 402 {
		t.Fatalf("unattributed kills = %v", got)
	}

	// Invalid utilization values are treated as unavailable.
	f3 := newMonitorFixture(t, &scriptedSampler{samples: []hardware.GPUSample{
		{Available: true, BusyPct: math.NaN(), ProcessesKnown: true},
	}}, nil)
	lease3 := f3.grantLease()
	if err := f3.mon.TrackProcess(lease3.ID, 403); err != nil {
		t.Fatal(err)
	}
	snap = f3.mon.Sample(context.Background())
	if snap.Available || snap.Reason != DenyGPUMeterUnavailable || snap.KillCount != 1 {
		t.Fatalf("invalid-utilization sample = %+v", snap)
	}

	// GPU donation disabled: tracked CPU/other processes must not be killed
	// when GPU metering is unavailable.
	f4 := newMonitorFixture(t, &scriptedSampler{
		samples: []hardware.GPUSample{{Available: true, ProcessesKnown: true}},
		errs:    []error{errors.New("nvidia-smi failed")},
	}, nil)
	lease4 := f4.grantLease()
	if err := f4.mon.TrackProcess(lease4.ID, 404); err != nil {
		t.Fatal(err)
	}
	disabled := f4.gov.Envelope()
	disabled.Resources.GPU.Enabled = false
	if _, err := f4.gov.ApplyUIUpdate(disabled, f4.now); err != nil {
		t.Fatal(err)
	}
	snap = f4.mon.Sample(context.Background())
	if snap.Available || snap.KillCount != 0 || snap.TrackedProcesses != 1 || len(f4.killed()) != 0 {
		t.Fatalf("GPU-disabled unavailable sample = %+v kills=%v", snap, f4.killed())
	}
	if err := f4.gov.ValidateLease(lease4.ID, f4.now); err != nil {
		t.Fatalf("GPU-disabled sample revoked lease: %v", err)
	}
}

func TestResourceMonitorRidesOutAShortGapInReadings(t *testing.T) {
	good := hardware.GPUSample{Available: true, ProcessesKnown: true}
	for _, tc := range []struct {
		name   string
		sample hardware.GPUSample
		err    error
		reason DenyReason
	}{
		{"no reading", hardware.GPUSample{}, errors.New("nvidia-smi timed out"), DenyGPUMeterUnavailable},
		{"no processes", hardware.GPUSample{Available: true}, nil, DenyVRAMUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sample, err := good, error(nil)
			f := newMonitorFixture(t, funcSampler(func(context.Context) (hardware.GPUSample, error) { return sample, err }), nil)
			f.mon.Sample(context.Background())
			if e := f.mon.TrackProcess(f.grantLease().ID, 501); e != nil {
				t.Fatal(e)
			}
			at := func(wait time.Duration, s hardware.GPUSample, e error) int {
				f.now, sample, err = f.now.Add(wait), s, e
				f.mon.Sample(context.Background())
				return len(f.killed())
			}
			// A complete reading starts the wait again.
			for range 2 {
				if n := at(readingGrace-time.Millisecond, tc.sample, tc.err); n != 0 {
					t.Fatalf("killed %d donors in a short gap", n)
				}
				if n := at(time.Millisecond, good, nil); n != 0 {
					t.Fatalf("killed %d donors on a good reading", n)
				}
			}
			at(readingGrace/2, tc.sample, tc.err)
			if n := at(readingGrace/2, tc.sample, tc.err); n != 1 {
				t.Fatalf("killed %d donors after %s without a reading, want 1", n, readingGrace)
			}
			if got := f.mon.Snapshot(f.now).LastKillReason; got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
		})
	}

	// The limit holds again with the first reading after a gap.
	sample, err := good, error(nil)
	f := newMonitorFixture(t, funcSampler(func(context.Context) (hardware.GPUSample, error) { return sample, err }), nil)
	f.mon.Sample(context.Background())
	if e := f.mon.TrackProcess(f.grantLease().ID, 502); e != nil {
		t.Fatal(e)
	}
	err = errors.New("nvidia-smi timed out")
	f.mon.Sample(context.Background())
	sample, err = good, nil
	sample.Processes = []hardware.GPUProcessUsage{{PID: 502, VRAMBytes: 64 << 30}}
	if snap := f.mon.Sample(context.Background()); snap.LastKillReason != DenyVRAMExceeded || len(f.killed()) != 1 {
		t.Fatalf("after a gap: %+v", snap)
	}
}

func TestResourceMonitorTrackingValidationAndSamplingCycle(t *testing.T) {
	f := newMonitorFixture(t, &scriptedSampler{}, nil)
	lease := f.grantLease()
	invalid := []struct {
		lease string
		pid   int
	}{
		{"", 500},
		{"lease-unknown", 500},
		{lease.ID, 0},
		{lease.ID, -1},
		{lease.ID, os.Getpid()},
	}
	for _, tc := range invalid {
		if err := f.mon.TrackProcess(tc.lease, tc.pid); err == nil {
			t.Fatalf("accepted invalid tracking %+v", tc)
		}
	}
	if err := f.mon.TrackProcess(lease.ID, 501); err != nil {
		t.Fatal(err)
	}
	if err := f.mon.TrackProcess(lease.ID, 501); err != nil {
		t.Fatalf("duplicate tracking failed: %v", err)
	}
	if snap := f.mon.Snapshot(f.now); snap.TrackedProcesses != 1 || snap.VRAMLimitBytes != 1<<30 {
		t.Fatalf("snapshot after tracking = %+v", snap)
	}
	f.gov.RevokeLease(lease.ID)
	if err := f.mon.TrackProcess(lease.ID, 502); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("tracking revoked lease error = %v", err)
	}
	if !f.mon.NeedsSampling() {
		t.Fatal("tracked process did not request sampling")
	}
	f.mon.UntrackProcess(501)
	if !f.mon.NeedsSampling() {
		t.Fatal("enabled GPU donation did not request sampling")
	}
	disabled := f.gov.Envelope()
	disabled.Resources.GPU.Enabled = false
	if _, err := f.gov.ApplyUIUpdate(disabled, f.now); err != nil {
		t.Fatal(err)
	}
	if f.mon.NeedsSampling() {
		t.Fatal("idle Local/GPU-disabled monitor requested sampling")
	}

	// Run loop samples periodically and exits when cancelled.
	calls := make(chan struct{}, 8)
	var gov *Governor
	env := DefaultEnvelope()
	env.SharePct = 10
	env.SharedMode = true
	env.Resources.GPU.Enabled = true
	gov, err := New(env, f.now)
	if err != nil {
		t.Fatal(err)
	}
	mon, err := NewResourceMonitor(ResourceMonitorConfig{
		Governor: gov,
		Sampler: funcSampler(func(context.Context) (hardware.GPUSample, error) {
			select {
			case calls <- struct{}{}:
			default:
			}
			return hardware.GPUSample{Available: true, ProcessesKnown: true, Source: "loop"}, nil
		}),
		Now:  func() time.Time { return f.now },
		Kill: func(int) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		mon.Run(ctx, 5*time.Millisecond)
		close(done)
	}()
	select {
	case <-calls:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("monitor Run loop did not sample")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("monitor Run loop did not exit on cancel")
	}
}
