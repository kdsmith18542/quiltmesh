package governor

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrGovernorUnavailable indicates the separate governor watchdog process is
// not reachable; callers must fail closed for Shared work while Local
// inference remains available.
var ErrGovernorUnavailable = errors.New("governor watchdog unavailable")

// Controller is the governed-work surface used by the transfer service and
// donor executor. *Governor implements it locally; the separate watchdog
// process client implements the same surface over its loopback IPC while
// mirroring envelope/duty state locally and authorizing leases remotely.
type Controller interface {
	Envelope() Envelope
	SyncEnvelope(env Envelope, now time.Time) error
	GuardsAllowed(guards GuardState) (bool, DenyReason)
	ReportGuards(guards GuardState) error
	GrantLease(now time.Time) (Lease, error)
	RenewLease(id string, now time.Time) (Lease, error)
	RevokeLease(id string)
	RevokeAllLeases()
	NetworkWorkAllowed(leaseID string, guards GuardState, now time.Time) (bool, DenyReason)
	Admit(req AdmissionRequest, limits AdmissionLimits, guards GuardState, now time.Time) AdmissionDecision
	CanStartQuantum(leaseID string, resource ResourceKind, guards GuardState, now time.Time, quantum time.Duration) (bool, DenyReason)
	NextQuantumAllowed(leaseID string, resource ResourceKind, guards GuardState, now time.Time) (bool, DenyReason)
	Debit(resource ResourceKind, now time.Time, actual time.Duration) (DebitResult, error)
	DebitInterval(resource ResourceKind, now time.Time, wall, actual time.Duration) (DebitResult, error)
	Snapshot(now time.Time) GovernorSnapshot
}

// Governor combines the envelope, duty buckets, lease manager and fail-closed
// guards. It is a pure primitive object: no goroutines or OS backstops are
// started here (the separate watchdog/OS adapters are Phase 2 work packages).
type Governor struct {
	mu      sync.Mutex
	env     Envelope
	cpu     *DutyBucket
	gpu     *DutyBucket
	leases  *LeaseManager
	monitor *ResourceMonitor
}

// New creates a governor from a validated envelope. When Shared mode is off,
// contribution toggles are normalized off.
func New(env Envelope, now time.Time) (*Governor, error) {
	if err := env.Validate(); err != nil {
		return nil, err
	}
	env = env.Normalized()
	cpu, err := NewDutyBucket(env.CPUDutyLimit(), now)
	if err != nil {
		return nil, err
	}
	gpu, err := NewDutyBucket(env.GPUDutyLimit(), now)
	if err != nil {
		return nil, err
	}
	leases, err := NewLeaseManager(time.Duration(env.LeaseMs) * time.Millisecond)
	if err != nil {
		return nil, err
	}
	return &Governor{env: env, cpu: cpu, gpu: gpu, leases: leases}, nil
}

// Compile-time check that the in-process governor implements Controller.
var _ Controller = (*Governor)(nil)

// Envelope returns a copy of the current envelope.
func (g *Governor) Envelope() Envelope {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.env
}

// SyncEnvelope replaces the governor envelope with an already-authoritative
// envelope (validated/persisted by the governor store or watchdog IPC). Hard
// ceilings are still checked and leaving Shared mode revokes all leases.
func (g *Governor) SyncEnvelope(env Envelope, now time.Time) error {
	_, err := g.ApplyNativeUpdate(env, now)
	return err
}

// ReportGuards is a no-op for the in-process governor because guards are
// supplied on every gate call. The watchdog client reports them over IPC so
// lease grants can fail closed on stale/foreground/battery/metered state.
func (g *Governor) ReportGuards(GuardState) error { return nil }

func (g *Governor) applyLocked(next Envelope, now time.Time) error {
	if err := g.cpu.UpdateLimit(next.CPUDutyLimit(), now); err != nil {
		return err
	}
	if err := g.gpu.UpdateLimit(next.GPUDutyLimit(), now); err != nil {
		return err
	}
	leaseTTL := time.Duration(next.LeaseMs) * time.Millisecond
	// Leaving Shared mode ends every lease, including when downloads stay
	// shared; the seeder takes a new one.
	if !next.Active() || (g.env.SharedMode && !next.SharedMode) {
		g.leases.RevokeAll()
	}
	if err := g.leases.SetTTL(leaseTTL); err != nil {
		return err
	}
	g.env = next
	return nil
}

// ApplyUIUpdate applies a lower-only webview update and resets/tightens
// governor state. Leaving Shared mode immediately revokes all leases.
func (g *Governor) ApplyUIUpdate(next Envelope, now time.Time) (Envelope, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	cur := g.env
	validated, err := ApplyUIUpdate(cur, next)
	if err != nil {
		return Envelope{}, err
	}
	if err := g.applyLocked(validated, now); err != nil {
		return Envelope{}, err
	}
	return validated, nil
}

// ApplyNativeUpdate applies a native-dialog-approved envelope update (hard
// ceilings still apply). Leaving Shared mode revokes all leases.
func (g *Governor) ApplyNativeUpdate(next Envelope, now time.Time) (Envelope, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	validated, err := ApplyNativeUpdate(g.env, next)
	if err != nil {
		return Envelope{}, err
	}
	if err := g.applyLocked(validated, now); err != nil {
		return Envelope{}, err
	}
	return validated, nil
}

// GrantLease issues a donor-work lease when Shared mode is on.
func (g *Governor) GrantLease(now time.Time) (Lease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.env.Active() {
		return Lease{}, ErrSharedModeOff
	}
	return g.leases.Grant(now)
}

// RenewLease renews an active lease while Shared mode remains on.
func (g *Governor) RenewLease(id string, now time.Time) (Lease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.env.Active() {
		return Lease{}, ErrSharedModeOff
	}
	return g.leases.Renew(id, now)
}

// RevokeLease revokes one lease.
func (g *Governor) RevokeLease(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.leases.Revoke(id)
}

// ImportLease mirrors a lease granted by the external watchdog into the local
// gate so duty/guard checks can validate it without another IPC round-trip.
// It grants no authority by itself: the watchdog remains the lease authority.
func (g *Governor) ImportLease(l Lease) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.leases.Import(l)
}

// RevokeAllLeases revokes all work grants immediately.
func (g *Governor) RevokeAllLeases() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.leases.RevokeAll()
}

// Leases lists active leases, pruning expired ones.
func (g *Governor) Leases(now time.Time) []Lease {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.leases.Active(now)
}

// resourceGateLocked performs Shared mode, resource toggle, memory toggle,
// guard and lease checks common to admission and per-quantum continuation.
func (g *Governor) resourceGateLocked(resource ResourceKind, leaseID string, guards GuardState, now time.Time) (DenyReason, bool) {
	if !g.env.SharedMode && !(resource == ResourceNetwork && g.env.Active()) {
		return DenySharedModeOff, false
	}
	switch resource {
	case ResourceCPU:
		if !g.env.Resources.CPU.Enabled {
			return DenyResourceDisabled, false
		}
		if !g.env.Resources.RAM.Enabled {
			return DenyMemoryResourceDisabled, false
		}
	case ResourceGPU:
		if !g.env.Resources.GPU.Enabled {
			return DenyResourceDisabled, false
		}
	case ResourceNetwork:
		if !g.env.Resources.Network.Enabled {
			return DenyResourceDisabled, false
		}
	default:
		return DenyInvalidRequest, false
	}
	if ok, reason := EvaluateGuards(g.env, guards); !ok {
		return reason, false
	}
	if err := g.leases.Validate(leaseID, now); err != nil {
		switch {
		case errors.Is(err, ErrLeaseRequired):
			return DenyLeaseRequired, false
		case errors.Is(err, ErrLeaseExpired):
			return DenyLeaseExpired, false
		default:
			return DenyLeaseUnknown, false
		}
	}
	return DenyNone, true
}

// Admit evaluates a donor work request (11 §3.3). On success the caller may
// issue gen_accept/stage_accept and must call Debit with measured resource
// time at each quantum boundary. If duty budget is temporarily unavailable
// but can fund the first quantum within WaitDeadline, the result is Queued
// with DutyAt. If any cap/toggle/guard/lease fails, work is denied.
func (g *Governor) Admit(req AdmissionRequest, limits AdmissionLimits, guards GuardState, now time.Time) AdmissionDecision {
	if req.Resource != ResourceCPU && req.Resource != ResourceGPU {
		return denyDecision(DenyInvalidRequest, MemoryEstimate{})
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if reason, ok := g.resourceGateLocked(req.Resource, req.LeaseID, guards, now); !ok {
		return denyDecision(reason, MemoryEstimate{})
	}
	if err := limits.Validate(); err != nil {
		return denyDecision(DenyInvalidRequest, MemoryEstimate{})
	}
	if req.ContextTokens == 0 || req.BatchTokens == 0 || req.MaxOutputTokens == 0 ||
		req.FirstQuantum <= 0 || req.WaitDeadline < 0 || req.BatchTokens > req.ContextTokens {
		return denyDecision(DenyInvalidRequest, MemoryEstimate{})
	}
	if req.ContextTokens > limits.MaxContextTokens {
		return denyDecision(DenyContextExceeded, MemoryEstimate{})
	}
	if req.BatchTokens > limits.MaxBatchTokens {
		return denyDecision(DenyBatchExceeded, MemoryEstimate{})
	}
	if req.MaxOutputTokens > limits.MaxOutputTokens {
		return denyDecision(DenyTokensExceeded, MemoryEstimate{})
	}
	if req.FirstQuantum > limits.MaxFirstQuantum {
		return denyDecision(DenyQuantumExceeded, MemoryEstimate{})
	}
	est, err := PeakMemory(req)
	if err != nil {
		return denyDecision(DenyInvalidRequest, MemoryEstimate{})
	}
	bucket := g.cpu
	if req.Resource == ResourceGPU {
		bucket = g.gpu
	}
	// The memory ceiling is the envelope limit, never more than the chosen
	// share of the machine's own RAM/VRAM (25% on maintainer nodes): a donor
	// only loads a slice that fits, never a whole model.
	memoryLimit := MemoryCeiling(g.env, req.Resource, CurrentMachineMemory())
	if memoryLimit == 0 || est.PeakBytes > memoryLimit {
		return denyDecision(DenyMemoryExceeded, est)
	}
	earliest, ok := bucket.EarliestFundTime(now, req.FirstQuantum)
	if !ok {
		return denyDecision(DenyDutyBudget, est)
	}
	wait := earliest.Sub(now)
	if wait < 0 {
		wait = 0
	}
	if wait > 0 {
		if wait > req.WaitDeadline {
			return AdmissionDecision{
				Reason: DenyDutyBudget,
				Memory: est,
				DutyAt: earliest,
				Wait:   wait,
			}
		}
		return AdmissionDecision{
			Queued: true,
			Reason: DenyDutyQueued,
			Memory: est,
			DutyAt: earliest,
			Wait:   wait,
		}
	}
	return AdmissionDecision{Admitted: true, Reason: DenyNone, Memory: est, DutyAt: now}
}

// GuardsAllowed checks Shared mode and the fail-closed guard conditions
// without requiring a resource toggle or lease (used to decide whether donor
// work must pause/stop).
func (g *Governor) GuardsAllowed(guards GuardState) (bool, DenyReason) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.env.Active() {
		return false, DenySharedModeOff
	}
	return EvaluateGuards(g.env, guards)
}

// NetworkWorkAllowed checks Shared mode, the Network resource toggle, guards
// and the lease before seeding/upload donor work continues.
func (g *Governor) NetworkWorkAllowed(leaseID string, guards GuardState, now time.Time) (bool, DenyReason) {
	g.mu.Lock()
	defer g.mu.Unlock()
	reason, ok := g.resourceGateLocked(ResourceNetwork, leaseID, guards, now)
	return ok, reason
}

// CanStartQuantum performs the per-quantum boundary check before the next CPU
// or GPU quantum starts: Shared mode, resource/memory toggles, guards, lease
// and strict duty budget for the estimated quantum. Measured actual time is
// then recorded via Debit after the quantum completes.
func (g *Governor) CanStartQuantum(leaseID string, resource ResourceKind, guards GuardState, now time.Time, quantum time.Duration) (bool, DenyReason) {
	if quantum <= 0 {
		return false, DenyInvalidRequest
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	reason, ok := g.resourceGateLocked(resource, leaseID, guards, now)
	if !ok {
		return false, reason
	}
	var bucket *DutyBucket
	switch resource {
	case ResourceCPU:
		bucket = g.cpu
	case ResourceGPU:
		bucket = g.gpu
	default:
		return false, DenyInvalidRequest
	}
	if !bucket.CanConsume(now, quantum) {
		return false, DenyDutyBudget
	}
	return true, DenyNone
}

// ValidateLease checks a lease for the resource monitor's process
// registration. It fails closed when Shared mode is off.
func (g *Governor) ValidateLease(id string, now time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.env.SharedMode {
		return ErrSharedModeOff
	}
	return g.leases.Validate(id, now)
}

// SetResourceMonitor attaches the GPU/VRAM resource monitor whose snapshot is
// included in GovernorSnapshot.
func (g *Governor) SetResourceMonitor(m *ResourceMonitor) {
	g.mu.Lock()
	g.monitor = m
	g.mu.Unlock()
}

// TrackProcess registers a Shared donor PID with the attached resource
// monitor. With no monitor attached (embedded test governor) it is a no-op.
func (g *Governor) TrackProcess(leaseID string, pid int) error {
	g.mu.Lock()
	m := g.monitor
	g.mu.Unlock()
	if m == nil {
		return nil
	}
	return m.TrackProcess(leaseID, pid)
}

// UntrackProcess removes a Shared donor PID from the attached resource
// monitor.
func (g *Governor) UntrackProcess(pid int) {
	g.mu.Lock()
	m := g.monitor
	g.mu.Unlock()
	if m != nil {
		m.UntrackProcess(pid)
	}
}

// GovernorSnapshot is metadata-only state for daemon status/UI (no prompts,
// answers, paths or content). Resources is present when a resource monitor is
// attached.
type GovernorSnapshot struct {
	Envelope     Envelope          `json:"envelope"`
	CPU          DutySnapshot      `json:"cpu"`
	GPU          DutySnapshot      `json:"gpu"`
	ActiveLeases int               `json:"activeLeases"`
	Resources    *ResourceSnapshot `json:"resources,omitempty"`
}

func (g *Governor) Snapshot(now time.Time) GovernorSnapshot {
	g.mu.Lock()
	snap := GovernorSnapshot{
		Envelope:     g.env,
		CPU:          g.cpu.Snapshot(now),
		GPU:          g.gpu.Snapshot(now),
		ActiveLeases: len(g.leases.Active(now)),
	}
	mon := g.monitor
	g.mu.Unlock()
	if mon != nil {
		rs := mon.Snapshot(now)
		snap.Resources = &rs
	}
	return snap
}

// NextQuantumAllowed is the per-quantum preemption/fail-closed check: if
// foreground/battery/metered guards trip, Shared mode turns off, resource
// toggles disable or the lease expires, the donor stops at the next quantum
// boundary.
func (g *Governor) NextQuantumAllowed(leaseID string, resource ResourceKind, guards GuardState, now time.Time) (bool, DenyReason) {
	g.mu.Lock()
	defer g.mu.Unlock()
	reason, ok := g.resourceGateLocked(resource, leaseID, guards, now)
	return ok, reason
}

// Debit records measured resource-time for a CPU/GPU bucket and reports
// tokens/window spend and any overshoot honestly.
func (g *Governor) Debit(resource ResourceKind, now time.Time, actual time.Duration) (DebitResult, error) {
	return g.DebitInterval(resource, now, actual, actual)
}

// DebitInterval records actual resource-time spent over wall. For CPU the
// caller passes measured process CPU time normalized to total-machine CPU
// capacity; GPU passes wall == actual busy time.
func (g *Governor) DebitInterval(resource ResourceKind, now time.Time, wall, actual time.Duration) (DebitResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch resource {
	case ResourceCPU:
		return g.cpu.DebitInterval(now, wall, actual), nil
	case ResourceGPU:
		return g.gpu.DebitInterval(now, wall, actual), nil
	default:
		return DebitResult{}, fmt.Errorf("unknown resource %q", resource)
	}
}

// DutySnapshot returns metadata-only budget state for CPU or GPU.
func (g *Governor) DutySnapshot(resource ResourceKind, now time.Time) (DutySnapshot, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch resource {
	case ResourceCPU:
		return g.cpu.Snapshot(now), nil
	case ResourceGPU:
		return g.gpu.Snapshot(now), nil
	default:
		return DutySnapshot{}, fmt.Errorf("unknown resource %q", resource)
	}
}

// CPU returns the CPU duty bucket (primitive access for scheduling loops).
func (g *Governor) CPU() *DutyBucket { return g.cpu }

// GPU returns the GPU duty bucket (primitive access for scheduling loops).
func (g *Governor) GPU() *DutyBucket { return g.gpu }
