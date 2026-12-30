package governor

import (
	"context"
	"errors"
	"math"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

const (
	// DefaultMonitorInterval is the resource monitor sampling cadence. It is
	// short compared with the 10 s duty window and bounds VRAM-kill overshoot.
	DefaultMonitorInterval = 500 * time.Millisecond
	maxTrackedProcesses    = 4096
	// readingGrace is how long donors may run on after the last complete GPU
	// reading. While a model loads, the driver can leave readings unanswered
	// for several seconds.
	readingGrace = 20 * time.Second
)

// ResourceMonitorConfig configures the GPU/VRAM resource monitor. Sampler,
// Now and Kill are injectable for deterministic tests; production uses the
// NVIDIA nvidia-smi sampler and OS process kill.
type ResourceMonitorConfig struct {
	Governor *Governor
	Sampler  hardware.GPUSampler
	Now      func() time.Time
	Kill     func(pid int) error
	// OnKill, when set, is called after a tracked donor is killed with the
	// fixed reason and attributed VRAM bytes (metadata only, never the PID).
	OnKill func(reason DenyReason, bytes uint64)
}

// ResourceSnapshot is metadata-only GPU/VRAM monitor state for watchdog and
// daemon status/UI. It never contains prompts, paths or process names.
type ResourceSnapshot struct {
	SampledAt           time.Time     `json:"sampledAt,omitempty"`
	Available           bool          `json:"available"`
	Source              string        `json:"source,omitempty"`
	Reason              DenyReason    `json:"reason,omitempty"`
	GPUBusy             time.Duration `json:"gpuBusy,omitempty"`
	GPUDutyOvershoot    time.Duration `json:"gpuDutyOvershoot,omitempty"`
	GPUUtilPct          float64       `json:"gpuUtilPct,omitempty"`
	VRAMUsedBytes       uint64        `json:"vramUsedBytes,omitempty"`
	VRAMTrackedBytes    uint64        `json:"vramTrackedBytes,omitempty"`
	VRAMTotalBytes      uint64        `json:"vramTotalBytes,omitempty"`
	VRAMLimitBytes      uint64        `json:"vramLimitBytes,omitempty"`
	VRAMOvershootBytes  uint64        `json:"vramOvershootBytes,omitempty"`
	ProcessesAttributed bool          `json:"processesAttributed"`
	Approximate         bool          `json:"approximate,omitempty"`
	Uncertainty         time.Duration `json:"uncertainty,omitempty"`
	CounterResets       uint64        `json:"counterResets,omitempty"`
	TrackedProcesses    int           `json:"trackedProcesses"`
	KillCount           uint64        `json:"killCount,omitempty"`
	KillFailures        uint64        `json:"killFailures,omitempty"`
	LastKillReason      DenyReason    `json:"lastKillReason,omitempty"`
	LastKillAt          time.Time     `json:"lastKillAt,omitempty"`
	LastKillBytes       uint64        `json:"lastKillBytes,omitempty"`
}

// ResourceMonitor meters GPU busy time into the GPU duty bucket and enforces
// the VRAM cap by killing only registered Shared-mode donor processes. It
// never accounts for or kills Local-inference/untracked GPU processes: busy
// time is debited only while donor processes are registered, and only tracked
// PIDs are candidates for a VRAM-limit kill. If metering or per-process
// attribution stays unavailable for readingGrace while GPU donation is active,
// or never worked, it fails closed by killing registered donors and revoking
// their leases.
type ResourceMonitor struct {
	gov     *Governor
	sampler hardware.GPUSampler
	now     func() time.Time
	kill    func(pid int) error
	onKill  func(reason DenyReason, bytes uint64)

	sampleMu sync.Mutex

	mu             sync.Mutex
	tracked        map[int]string // pid -> lease id
	prev           hardware.GPUSample
	prevAt         time.Time
	hasPrev        bool
	prevTracked    bool
	completeAt     time.Time // last sample with counters and processes
	snap           ResourceSnapshot
	kills          uint64
	killFailures   uint64
	counterResets  uint64
	lastKillReason DenyReason
	lastKillAt     time.Time
	lastKillBytes  uint64
}

// NewResourceMonitor creates and attaches a resource monitor to gov.
func NewResourceMonitor(cfg ResourceMonitorConfig) (*ResourceMonitor, error) {
	if cfg.Governor == nil {
		return nil, errors.New("resource monitor: missing governor")
	}
	sampler := cfg.Sampler
	if sampler == nil {
		sampler = hardware.DefaultGPUSampler()
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	kill := cfg.Kill
	if kill == nil {
		kill = defaultKillProcess
	}
	m := &ResourceMonitor{
		gov:     cfg.Governor,
		sampler: sampler,
		now:     now,
		kill:    kill,
		onKill:  cfg.OnKill,
		tracked: map[int]string{},
	}
	cfg.Governor.SetResourceMonitor(m)
	return m, nil
}

func defaultKillProcess(pid int) error {
	if pid <= 1 || pid == os.Getpid() {
		return errors.New("resource monitor: refusing to kill protected pid")
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// TrackProcess registers a Shared donor process and its active lease PID for
// metering/kill. Untracked or Local processes are never killed.
func (m *ResourceMonitor) TrackProcess(leaseID string, pid int) error {
	if leaseID == "" {
		return ErrLeaseRequired
	}
	if pid <= 0 || pid == os.Getpid() {
		return errors.New("resource monitor: invalid process pid")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.gov.ValidateLease(leaseID, m.now()); err != nil {
		return err
	}
	if _, exists := m.tracked[pid]; !exists && len(m.tracked) >= maxTrackedProcesses {
		return errors.New("resource monitor: process tracking limit reached")
	}
	m.tracked[pid] = leaseID
	m.snap.TrackedProcesses = len(m.tracked)
	return nil
}

// UntrackProcess removes a process from resource tracking.
func (m *ResourceMonitor) UntrackProcess(pid int) {
	m.mu.Lock()
	delete(m.tracked, pid)
	m.snap.TrackedProcesses = len(m.tracked)
	m.mu.Unlock()
}

// NeedsSampling reports whether the monitor has active GPU donor work or GPU
// donation enabled, so an idle Local-only daemon does not invoke the sampler.
func (m *ResourceMonitor) NeedsSampling() bool {
	m.mu.Lock()
	tracked := len(m.tracked)
	m.mu.Unlock()
	if tracked > 0 {
		return true
	}
	env := m.gov.Envelope()
	return env.SharedMode && env.Resources.GPU.Enabled
}

// Run samples at interval while ctx is active, skipping sampling when neither
// GPU donation nor tracked donor processes exist.
func (m *ResourceMonitor) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultMonitorInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if m.NeedsSampling() {
				_ = m.Sample(ctx)
			}
		}
	}
}

// Sample reads one hardware sample, debits measured GPU-busy time while
// tracked donors are active, and kills tracked processes to bring VRAM back
// under the envelope limit. Errors are reported via the metadata-only
// snapshot and fail closed for active GPU donation.
func (m *ResourceMonitor) Sample(ctx context.Context) ResourceSnapshot {
	m.sampleMu.Lock()
	defer m.sampleMu.Unlock()

	sample, sampleErr := m.sampler.Sample(ctx)
	now := m.now()

	m.mu.Lock()
	defer m.mu.Unlock()
	env := m.gov.Envelope()
	snap := ResourceSnapshot{
		SampledAt:        now,
		Source:           sample.Source,
		VRAMLimitBytes:   monitorVRAMCap(env, sample.VRAMTotalBytes),
		TrackedProcesses: len(m.tracked),
	}

	invalid := sampleErr != nil || !sample.Available || !validUtilization(sample.BusyPct)
	if invalid {
		snap.Available = false
		if snap.Source == "" {
			snap.Source = "unavailable"
		}
		snap.Reason = DenyGPUMeterUnavailable
		snap.ProcessesAttributed = false
		m.hasPrev = false
		m.prev = hardware.GPUSample{}
		m.prevAt = time.Time{}
		m.prevTracked = false
		if m.gpuDonationActiveLocked(env) && m.readingsLostLocked(now) {
			m.killAllTrackedLocked(DenyGPUMeterUnavailable, now)
		}
		m.fillKillStateLocked(&snap)
		m.snap = snap
		return snap
	}

	snap.Available = true
	if snap.Source == "" {
		snap.Source = "gpu"
	}
	snap.GPUUtilPct = sample.BusyPct
	snap.VRAMUsedBytes = sample.VRAMUsedBytes
	snap.VRAMTotalBytes = sample.VRAMTotalBytes
	snap.ProcessesAttributed = sample.ProcessesKnown
	if sample.ProcessesKnown {
		m.completeAt = now
	}

	donorActive := m.gpuDonationActiveLocked(env)
	approximate := sample.Approximate
	var busy time.Duration
	var uncertainty time.Duration
	reset := false

	switch {
	case sample.BusyTotalKnown:
		if m.hasPrev && m.prev.BusyTotalKnown && m.prevTracked {
			delta := sample.BusyTotal - m.prev.BusyTotal
			if delta < 0 {
				reset = true
				m.counterResets++
			} else {
				busy = delta
			}
		}
	case m.hasPrev && m.prevTracked && !m.prevAt.IsZero():
		elapsed := now.Sub(m.prevAt)
		if elapsed < 0 {
			reset = true
			m.counterResets++
		} else if elapsed > 0 {
			busy = scaleByPercent(elapsed, sample.BusyPct)
			approximate = true
			uncertainty = elapsed
		}
	}

	if donorActive && m.hasPrev && m.prevTracked && busy > 0 {
		if result, err := m.gov.Debit(ResourceGPU, now, busy); err == nil {
			snap.GPUBusy = busy
			snap.GPUDutyOvershoot = result.LastOvershoot
		}
	}
	if reset {
		snap.CounterResets = m.counterResets
		snap.Approximate = true
	}
	if uncertainty > 0 {
		snap.Uncertainty = uncertainty
	}
	snap.Approximate = snap.Approximate || (approximate && busy > 0)

	if donorActive {
		if !sample.ProcessesKnown {
			if m.readingsLostLocked(now) {
				m.killAllTrackedLocked(DenyVRAMUnverified, now)
			}
			snap.ProcessesAttributed = false
			snap.VRAMTrackedBytes = 0
		} else {
			usage := aggregateProcessVRAM(sample.Processes)
			var total uint64
			type candidate struct {
				pid   int
				bytes uint64
			}
			candidates := make([]candidate, 0, len(m.tracked))
			for pid := range m.tracked {
				bytes := usage[pid]
				total, _ = uint64AddSaturating(total, bytes)
				candidates = append(candidates, candidate{pid: pid, bytes: bytes})
			}
			capBytes := monitorVRAMCap(env, sample.VRAMTotalBytes)
			if total > capBytes {
				snap.VRAMOvershootBytes = total - capBytes
				sort.Slice(candidates, func(i, j int) bool {
					if candidates[i].bytes == candidates[j].bytes {
						return candidates[i].pid < candidates[j].pid
					}
					return candidates[i].bytes > candidates[j].bytes
				})
				remaining := total
				for _, cand := range candidates {
					if remaining <= capBytes {
						break
					}
					if m.killPIDLocked(cand.pid, DenyVRAMExceeded, cand.bytes, now) {
						remaining -= cand.bytes
					}
				}
				snap.VRAMTrackedBytes = remaining
			} else {
				snap.VRAMTrackedBytes = total
			}
		}
	}

	m.prev = sample
	m.prevAt = now
	m.hasPrev = true
	m.prevTracked = donorActive

	m.fillKillStateLocked(&snap)
	snap.TrackedProcesses = len(m.tracked)
	m.snap = snap
	return snap
}

// Snapshot returns the last metadata-only sample and live tracking/kill state.
func (m *ResourceMonitor) Snapshot(now time.Time) ResourceSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap := m.snap
	snap.TrackedProcesses = len(m.tracked)
	snap.VRAMLimitBytes = monitorVRAMCap(m.gov.Envelope(), CurrentMachineMemory().VRAMBytes)
	m.fillKillStateLocked(&snap)
	return snap
}

func (m *ResourceMonitor) fillKillStateLocked(snap *ResourceSnapshot) {
	snap.TrackedProcesses = len(m.tracked)
	snap.KillCount = m.kills
	snap.KillFailures = m.killFailures
	snap.LastKillReason = m.lastKillReason
	snap.LastKillAt = m.lastKillAt
	snap.LastKillBytes = m.lastKillBytes
	if m.counterResets > 0 {
		snap.CounterResets = m.counterResets
	}
}

func (m *ResourceMonitor) gpuDonationActiveLocked(env Envelope) bool {
	return env.SharedMode && env.Resources.GPU.Enabled && len(m.tracked) > 0
}

// readingsLostLocked reports whether the last complete reading is too old, or
// there never was one.
func (m *ResourceMonitor) readingsLostLocked(now time.Time) bool {
	return m.completeAt.IsZero() || now.Sub(m.completeAt) >= readingGrace
}

func (m *ResourceMonitor) killAllTrackedLocked(reason DenyReason, now time.Time) {
	pids := make([]int, 0, len(m.tracked))
	for pid := range m.tracked {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	for _, pid := range pids {
		m.killPIDLocked(pid, reason, 0, now)
	}
}

func (m *ResourceMonitor) killPIDLocked(pid int, reason DenyReason, bytes uint64, now time.Time) bool {
	leaseID, ok := m.tracked[pid]
	if !ok {
		return false
	}
	if err := m.kill(pid); err != nil {
		m.killFailures++
		return false
	}
	delete(m.tracked, pid)
	m.kills++
	m.lastKillReason = reason
	m.lastKillAt = now
	m.lastKillBytes = bytes
	if leaseID != "" {
		m.gov.RevokeLease(leaseID)
	}
	if m.onKill != nil {
		m.onKill(reason, bytes)
	}
	return true
}

func validUtilization(pct float64) bool {
	return !math.IsNaN(pct) && !math.IsInf(pct, 0) && pct >= 0 && pct <= 100
}

func scaleByPercent(d time.Duration, pct float64) time.Duration {
	if d <= 0 || pct <= 0 || !validUtilization(pct) {
		return 0
	}
	ns := float64(d) * pct / 100
	if ns >= float64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	if ns <= 0 {
		return 0
	}
	return time.Duration(math.Round(ns))
}

func aggregateProcessVRAM(processes []hardware.GPUProcessUsage) map[int]uint64 {
	out := make(map[int]uint64, len(processes))
	for _, p := range processes {
		if p.PID <= 0 {
			continue
		}
		v, _ := uint64AddSaturating(out[p.PID], p.VRAMBytes)
		out[p.PID] = v
	}
	return out
}

func uint64AddSaturating(a, b uint64) (uint64, bool) {
	if a > ^uint64(0)-b {
		return ^uint64(0), false
	}
	return a + b, true
}

// monitorVRAMCap is the VRAM the monitor lets donor processes hold: the
// envelope limit, never more than 10% of the measured VRAM (0 on maintainer
// nodes, which are CPU-only, so any tracked GPU use there is over the cap).
// When the sample has no total, the probed machine total is used.
func monitorVRAMCap(env Envelope, sampledTotal uint64) uint64 {
	total := sampledTotal
	if total == 0 {
		total = CurrentMachineMemory().VRAMBytes
	}
	return MemoryCeiling(env, ResourceGPU, MachineMemory{VRAMBytes: total})
}
