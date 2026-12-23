// Package governor implements the Phase 2 resource-governor primitives from
// 11-resource-governor-design.md: the Shared mode envelope and lower-only web
// updates, duty token buckets with sliding-window bounds, admission/memory
// math, leases and fail-closed guards.
//
// Local inference is never governed by donation caps; callers only invoke
// these primitives for opt-in Shared mode contribution. This package is a
// pure library of primitives (no OS sandbox/cgroup/Job Object integration and
// no daemon wiring yet).
package governor

import (
	"errors"
	"fmt"
	"math"
)

const (
	EnvelopeVersion = 0

	// MaxDutyPct is the hard 10% volunteer network ceiling (06 #4/#33/#34).
	// CPU and GPU time follow the donor's chosen share instead (06 #60).
	MaxDutyPct = 10.0
	// MaxSharePct bounds the donor's chosen share of CPU time, GPU time,
	// RAM and VRAM (the donation slider, 06 #60).
	MaxSharePct = 100.0
	// MaxOperatorDutyPct is the maintainer (operator) node network ceiling.
	// Maintainer nodes are project-run bootstrap capacity (seeding, relay,
	// tracker) whose bandwidth is theirs to give; it still has a finite
	// 0-100% hard bound.
	MaxOperatorDutyPct = 100.0
	// MaxOperatorCPUDutyPct caps maintainer CPU inference so a maintainer
	// node stays a fallback/gap-filler, never a primary inference server.
	MaxOperatorCPUDutyPct = 25.0
	// MaxOperatorMemoryPct is the maintainer node memory ceiling.
	MaxOperatorMemoryPct = 25.0
	// MaxMonthlyUploadBytes is the 50 GiB volunteer monthly upload ceiling.
	MaxMonthlyUploadBytes uint64 = 50 << 30
	// MaxOperatorMonthlyUploadBytes bounds positive operator monthly caps;
	// zero means no monthly upload cap for an operator envelope.
	MaxOperatorMonthlyUploadBytes uint64 = 1 << 50
	// MaxDiskBytes is the default 50 GiB volunteer disk-cache ceiling.
	MaxDiskBytes uint64 = 50 << 30
	// MaxOperatorDiskBytes allows operator-owned storage profiles while
	// keeping a finite validation bound.
	MaxOperatorDiskBytes uint64 = 1 << 40
	maxLeaseMs                  = 60000
	maxIdleThresholdSec         = 86400
	maxDutyWindowMs             = 24 * 60 * 60 * 1000
)

// ErrNativeApprovalRequired indicates a change that a webview/UI must not be
// able to make (raising caps, enabling Shared mode/resource work, weakening
// guards); it requires the governor-owned native OS dialog path.
var ErrNativeApprovalRequired = errors.New("change requires governor native approval")

// Envelope is the versioned Shared mode governance envelope (11 §2).
type Envelope struct {
	V          int  `json:"v"`
	SharedMode bool `json:"sharedMode"`
	// ShareDownloads keeps the network resource on outside Shared mode, to
	// serve the user's own downloads and nothing else.
	ShareDownloads bool `json:"shareDownloads,omitempty"`
	// Operator marks an operator/boost node envelope governed by its own
	// explicit caps rather than the volunteer 10%/50 GiB profile. The profile
	// is set in the governor-owned state file at startup and cannot be changed
	// through UI or native updates.
	Operator bool `json:"operator,omitempty"`
	// SharePct is the volunteer's chosen share (0-100) of the machine's CPU
	// time, GPU time, RAM and VRAM (the donation slider, 06 #60). Zero
	// donates nothing. CPU and GPU duty never exceed it, and memory
	// ceilings are this share of the measured machine. Operator envelopes
	// use their fixed caps and ignore it. Network and disk have their own
	// limits.
	SharePct  float64   `json:"sharePct"`
	Resources Resources `json:"resources"`
	Guards    Guards    `json:"guards"`
	LeaseMs   int64     `json:"leaseMs"`
}

type Resources struct {
	CPU              DutyResource    `json:"cpu"`
	GPU              GPUResource     `json:"gpu"`
	RAM              MemoryResource  `json:"ram"`
	Disk             DiskResource    `json:"disk"`
	Network          NetworkResource `json:"network"`
	UploadBytesMonth uint64          `json:"uploadBytesMonth"`
}

type DutyResource struct {
	Enabled  bool    `json:"enabled"`
	DutyPct  float64 `json:"dutyPct"`
	WindowMs int64   `json:"windowMs"`
	BurstMs  int64   `json:"burstMs"`
}

type GPUResource struct {
	Enabled   bool    `json:"enabled"`
	DutyPct   float64 `json:"dutyPct"`
	WindowMs  int64   `json:"windowMs"`
	BurstMs   int64   `json:"burstMs"`
	VRAMBytes uint64  `json:"vramBytes"`
}

type MemoryResource struct {
	Enabled  bool   `json:"enabled"`
	MaxBytes uint64 `json:"maxBytes"`
}

type DiskResource struct {
	Enabled    bool   `json:"enabled"`
	MaxBytes   uint64 `json:"maxBytes"`
	MaxFreePct int    `json:"maxFreePct"`
}

type NetworkResource struct {
	Enabled          bool    `json:"enabled"`
	UpPct            float64 `json:"upPct"`
	DownPct          float64 `json:"downPct"`
	UpKbpsOverride   *int64  `json:"upKbpsOverride"`
	DownKbpsOverride *int64  `json:"downKbpsOverride"`
}

type Guards struct {
	IdleOnly         bool  `json:"idleOnly"`
	IdleThresholdSec int64 `json:"idleThresholdSec"`
	PauseOnBattery   bool  `json:"pauseOnBattery"`
	PauseOnMetered   bool  `json:"pauseOnMetered"`
	ForegroundEvict  bool  `json:"foregroundEvict"`
}

// Clone returns a deep copy, including optional network override pointers.
func (e Envelope) Clone() Envelope {
	out := e
	if e.Resources.Network.UpKbpsOverride != nil {
		v := *e.Resources.Network.UpKbpsOverride
		out.Resources.Network.UpKbpsOverride = &v
	}
	if e.Resources.Network.DownKbpsOverride != nil {
		v := *e.Resources.Network.DownKbpsOverride
		out.Resources.Network.DownKbpsOverride = &v
	}
	return out
}

// DefaultEnvelope returns the safe Local-inference default envelope: Shared
// mode off, every contribution resource off, the 10%/50 GiB ceilings,
// idle/battery/metered/foreground guards on, 2 s leases.
func DefaultEnvelope() Envelope {
	return Envelope{
		V:          EnvelopeVersion,
		SharedMode: false,
		Resources: Resources{
			CPU:  DutyResource{Enabled: false, DutyPct: 10, WindowMs: 10000, BurstMs: 250},
			GPU:  GPUResource{Enabled: false, DutyPct: 10, WindowMs: 10000, BurstMs: 250, VRAMBytes: 1 << 30},
			RAM:  MemoryResource{Enabled: false, MaxBytes: 2 << 30},
			Disk: DiskResource{Enabled: false, MaxBytes: 50 << 30, MaxFreePct: 10},
			Network: NetworkResource{
				Enabled: false,
				UpPct:   10,
				DownPct: 10,
			},
			UploadBytesMonth: MaxMonthlyUploadBytes,
		},
		Guards: Guards{
			IdleOnly:         true,
			IdleThresholdSec: 300,
			PauseOnBattery:   true,
			PauseOnMetered:   true,
			ForegroundEvict:  true,
		},
		LeaseMs: 2000,
	}
}

// Active reports whether anything may leave this PC: Shared mode, or sharing
// the user's own downloads, which is a separate switch (06 #47).
func (e Envelope) Active() bool {
	return e.SharedMode || (e.ShareDownloads && e.Resources.Network.Enabled)
}

// Normalized clears contribution toggles whenever Shared mode is off so
// leaving Shared mode stops all donated work immediately. Network stays only
// for the share-downloads switch.
func (e Envelope) Normalized() Envelope {
	if !e.SharedMode {
		e.Resources.CPU.Enabled = false
		e.Resources.GPU.Enabled = false
		e.Resources.RAM.Enabled = false
		e.Resources.Disk.Enabled = false
		e.Resources.Network.Enabled = e.Resources.Network.Enabled && e.ShareDownloads
	}
	return e
}

func finiteInRange(name string, v, lo, hi float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < lo || v > hi {
		return fmt.Errorf("%s must be between %g and %g", name, lo, hi)
	}
	return nil
}

func maxDutyPctFor(operator bool) float64 {
	if operator {
		return MaxOperatorDutyPct
	}
	return MaxDutyPct
}

// maxCPUDutyPctFor is the CPU duty setting's upper bound: 25% for
// maintainer nodes; for volunteers the setting may go to 100% but the
// effective duty never exceeds the chosen share (cpuDutyPct).
func maxCPUDutyPctFor(operator bool) float64 {
	if operator {
		return MaxOperatorCPUDutyPct
	}
	return MaxSharePct
}

// memoryPct is the share of the machine's own RAM/VRAM Shared work may use:
// the chosen share for volunteers, 25% for maintainer nodes.
func (e Envelope) memoryPct() float64 {
	if e.Operator {
		return MaxOperatorMemoryPct
	}
	return e.SharePct
}

// shareCapped limits a volunteer duty setting to the chosen share.
func (e Envelope) shareCapped(pct float64) float64 {
	if !e.Operator && pct > e.SharePct {
		return e.SharePct
	}
	return pct
}

// CPUDutyLimit is the effective CPU duty-bucket limit: the CPU setting,
// never above the volunteer's share.
func (e Envelope) CPUDutyLimit() DutyLimit {
	l := e.Resources.CPU.DutyLimitFor(e.Operator)
	l.DutyPct = e.shareCapped(l.DutyPct)
	return l
}

// CPUWorkerThreads returns how many inference threads a CPU worker should run
// on a machine where effectiveCPUs CPUs are available: the CPU share of them,
// rounded down, at least 1, or 0 when the envelope gives no CPU time. Running
// more threads than the CPU time allows makes each step wait for its slowest
// thread: 16 threads held to 11 CPUs ran 20 times slower than 11 threads.
func (e Envelope) CPUWorkerThreads(effectiveCPUs float64) int {
	pct := e.CPUDutyLimit().DutyPct
	if pct <= 0 || !(effectiveCPUs > 0) || math.IsInf(effectiveCPUs, 0) {
		return 0
	}
	n := int(math.Floor(effectiveCPUs*pct/100 + 1e-9))
	if n < 1 {
		n = 1
	}
	return n
}

// GPUDutyLimit is the effective GPU duty-bucket limit: the GPU setting,
// never above the volunteer's share.
func (e Envelope) GPUDutyLimit() DutyLimit {
	l := e.Resources.GPU.DutyLimitFor(e.Operator)
	l.DutyPct = e.shareCapped(l.DutyPct)
	return l
}

func validateDuty(name string, pct float64, windowMs, burstMs int64, maxPct float64) error {
	if err := finiteInRange(name+".dutyPct", pct, 0, maxPct); err != nil {
		return err
	}
	if windowMs <= 0 || windowMs > maxDutyWindowMs {
		return fmt.Errorf("%s.windowMs must be between 1 and %d", name, maxDutyWindowMs)
	}
	if burstMs < 0 || burstMs > maxDutyWindowMs {
		return fmt.Errorf("%s.burstMs must be between 0 and %d", name, maxDutyWindowMs)
	}
	return nil
}

// Validate checks the envelope's hard policy bounds. It does not require
// resources to be disabled while Shared mode is off; call Normalized() or the
// update functions for that invariant.
func (e Envelope) Validate() error {
	if e.V != EnvelopeVersion {
		return fmt.Errorf("unsupported governor envelope version %d", e.V)
	}
	if e.LeaseMs <= 0 || e.LeaseMs > maxLeaseMs {
		return fmt.Errorf("leaseMs must be between 1 and %d", maxLeaseMs)
	}
	if err := finiteInRange("sharePct", e.SharePct, 0, MaxSharePct); err != nil {
		return err
	}
	if err := validateDuty("cpu", e.Resources.CPU.DutyPct, e.Resources.CPU.WindowMs, e.Resources.CPU.BurstMs, maxCPUDutyPctFor(e.Operator)); err != nil {
		return err
	}
	// GPU donation is volunteer-only, under the chosen share; maintainer
	// nodes are CPU-only.
	if err := validateDuty("gpu", e.Resources.GPU.DutyPct, e.Resources.GPU.WindowMs, e.Resources.GPU.BurstMs, MaxSharePct); err != nil {
		return err
	}
	if e.Operator && e.Resources.GPU.Enabled {
		return errors.New("maintainer nodes are CPU-only: gpu must be disabled")
	}
	if e.Resources.GPU.VRAMBytes == 0 {
		return errors.New("gpu.vramBytes must be positive")
	}
	if e.Resources.RAM.MaxBytes == 0 {
		return errors.New("ram.maxBytes must be positive")
	}
	maxDisk := MaxDiskBytes
	if e.Operator {
		maxDisk = MaxOperatorDiskBytes
	}
	if e.Resources.Disk.MaxBytes == 0 || e.Resources.Disk.MaxBytes > maxDisk {
		return fmt.Errorf("disk.maxBytes must be between 1 and %d", maxDisk)
	}
	if e.Resources.Disk.MaxFreePct < 0 || e.Resources.Disk.MaxFreePct > 100 {
		return errors.New("disk.maxFreePct must be between 0 and 100")
	}
	maxNetPct := maxDutyPctFor(e.Operator)
	if err := finiteInRange("network.upPct", e.Resources.Network.UpPct, 0, maxNetPct); err != nil {
		return err
	}
	if err := finiteInRange("network.downPct", e.Resources.Network.DownPct, 0, maxNetPct); err != nil {
		return err
	}
	if o := e.Resources.Network.UpKbpsOverride; o != nil && *o <= 0 {
		return errors.New("network.upKbpsOverride must be positive or null")
	}
	if o := e.Resources.Network.DownKbpsOverride; o != nil && *o <= 0 {
		return errors.New("network.downKbpsOverride must be positive or null")
	}
	if e.Operator {
		if e.Resources.UploadBytesMonth > MaxOperatorMonthlyUploadBytes {
			return fmt.Errorf("uploadBytesMonth exceeds %d", MaxOperatorMonthlyUploadBytes)
		}
	} else if e.Resources.UploadBytesMonth > MaxMonthlyUploadBytes {
		return fmt.Errorf("uploadBytesMonth exceeds %d", MaxMonthlyUploadBytes)
	}
	if e.Guards.IdleThresholdSec < 0 || e.Guards.IdleThresholdSec > maxIdleThresholdSec {
		return fmt.Errorf("guards.idleThresholdSec must be between 0 and %d", maxIdleThresholdSec)
	}
	return nil
}

func requireNoIncreaseFloat(name string, cur, next float64) error {
	if next > cur {
		return fmt.Errorf("%w: %s cannot be raised from %g to %g", ErrNativeApprovalRequired, name, cur, next)
	}
	return nil
}

func requireNoIncreaseUint(name string, cur, next uint64) error {
	if next > cur {
		return fmt.Errorf("%w: %s cannot be raised from %d to %d", ErrNativeApprovalRequired, name, cur, next)
	}
	return nil
}

func requireNoIncreaseInt(name string, cur, next int64) error {
	if next > cur {
		return fmt.Errorf("%w: %s cannot be raised from %d to %d", ErrNativeApprovalRequired, name, cur, next)
	}
	return nil
}

// ApplyUIUpdate applies a lower-only update from the webview/UI: it may leave
// Shared mode, disable resources, lower caps, shorten leases, or strengthen
// guards. Enabling Shared mode/resources, raising any cap/limit or weakening a
// guard returns ErrNativeApprovalRequired (native governor dialog required).
func ApplyUIUpdate(cur, next Envelope) (Envelope, error) {
	if err := cur.Validate(); err != nil {
		return Envelope{}, fmt.Errorf("current envelope: %w", err)
	}
	if err := next.Validate(); err != nil {
		return Envelope{}, fmt.Errorf("requested envelope: %w", err)
	}
	cur = cur.Normalized()
	next = next.Normalized()
	if next.V != cur.V {
		return Envelope{}, errors.New("envelope version cannot change")
	}
	if next.Operator != cur.Operator {
		return Envelope{}, fmt.Errorf("%w: operator profile cannot change through UI", ErrNativeApprovalRequired)
	}
	if next.SharedMode && !cur.SharedMode {
		return Envelope{}, fmt.Errorf("%w: enabling Shared mode requires native confirmation", ErrNativeApprovalRequired)
	}

	if err := requireNoIncreaseFloat("sharePct", cur.SharePct, next.SharePct); err != nil {
		return Envelope{}, err
	}
	// Already-approved seeding may stay on as the user leaves Shared mode.
	if next.ShareDownloads && !cur.ShareDownloads && !cur.Resources.Network.Enabled {
		return Envelope{}, fmt.Errorf("%w: sharing downloads requires native confirmation", ErrNativeApprovalRequired)
	}
	// Resources: UI may switch a resource off, never on.
	for name, pair := range map[string][2]bool{
		"cpu":     {cur.Resources.CPU.Enabled, next.Resources.CPU.Enabled},
		"gpu":     {cur.Resources.GPU.Enabled, next.Resources.GPU.Enabled},
		"ram":     {cur.Resources.RAM.Enabled, next.Resources.RAM.Enabled},
		"disk":    {cur.Resources.Disk.Enabled, next.Resources.Disk.Enabled},
		"network": {cur.Resources.Network.Enabled, next.Resources.Network.Enabled},
	} {
		if pair[1] && !pair[0] {
			return Envelope{}, fmt.Errorf("%w: enabling %s contribution requires native confirmation", ErrNativeApprovalRequired, name)
		}
	}
	if err := requireNoIncreaseFloat("cpu.dutyPct", cur.Resources.CPU.DutyPct, next.Resources.CPU.DutyPct); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseInt("cpu.windowMs", cur.Resources.CPU.WindowMs, next.Resources.CPU.WindowMs); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseInt("cpu.burstMs", cur.Resources.CPU.BurstMs, next.Resources.CPU.BurstMs); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseFloat("gpu.dutyPct", cur.Resources.GPU.DutyPct, next.Resources.GPU.DutyPct); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseInt("gpu.windowMs", cur.Resources.GPU.WindowMs, next.Resources.GPU.WindowMs); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseInt("gpu.burstMs", cur.Resources.GPU.BurstMs, next.Resources.GPU.BurstMs); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseUint("gpu.vramBytes", cur.Resources.GPU.VRAMBytes, next.Resources.GPU.VRAMBytes); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseUint("ram.maxBytes", cur.Resources.RAM.MaxBytes, next.Resources.RAM.MaxBytes); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseUint("disk.maxBytes", cur.Resources.Disk.MaxBytes, next.Resources.Disk.MaxBytes); err != nil {
		return Envelope{}, err
	}
	if next.Resources.Disk.MaxFreePct < cur.Resources.Disk.MaxFreePct {
		return Envelope{}, fmt.Errorf("%w: disk.maxFreePct cannot be lowered below %d", ErrNativeApprovalRequired, cur.Resources.Disk.MaxFreePct)
	}
	if err := requireNoIncreaseFloat("network.upPct", cur.Resources.Network.UpPct, next.Resources.Network.UpPct); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseFloat("network.downPct", cur.Resources.Network.DownPct, next.Resources.Network.DownPct); err != nil {
		return Envelope{}, err
	}
	if err := compareOverride("network.upKbpsOverride", cur.Resources.Network.UpKbpsOverride, next.Resources.Network.UpKbpsOverride); err != nil {
		return Envelope{}, err
	}
	if err := compareOverride("network.downKbpsOverride", cur.Resources.Network.DownKbpsOverride, next.Resources.Network.DownKbpsOverride); err != nil {
		return Envelope{}, err
	}
	if err := requireNoIncreaseUint("uploadBytesMonth", cur.Resources.UploadBytesMonth, next.Resources.UploadBytesMonth); err != nil {
		return Envelope{}, err
	}
	// Guards: UI may strengthen them, never weaken them.
	if cur.Guards.IdleOnly && !next.Guards.IdleOnly {
		return Envelope{}, fmt.Errorf("%w: idleOnly cannot be disabled from the UI", ErrNativeApprovalRequired)
	}
	if next.Guards.IdleThresholdSec < cur.Guards.IdleThresholdSec {
		return Envelope{}, fmt.Errorf("%w: idleThresholdSec cannot be lowered from the UI", ErrNativeApprovalRequired)
	}
	if cur.Guards.PauseOnBattery && !next.Guards.PauseOnBattery {
		return Envelope{}, fmt.Errorf("%w: pauseOnBattery cannot be disabled from the UI", ErrNativeApprovalRequired)
	}
	if cur.Guards.PauseOnMetered && !next.Guards.PauseOnMetered {
		return Envelope{}, fmt.Errorf("%w: pauseOnMetered cannot be disabled from the UI", ErrNativeApprovalRequired)
	}
	if cur.Guards.ForegroundEvict && !next.Guards.ForegroundEvict {
		return Envelope{}, fmt.Errorf("%w: foregroundEvict cannot be disabled from the UI", ErrNativeApprovalRequired)
	}
	if next.LeaseMs > cur.LeaseMs {
		return Envelope{}, fmt.Errorf("%w: leaseMs cannot be raised from the UI", ErrNativeApprovalRequired)
	}
	return next, nil
}

func compareOverride(name string, cur, next *int64) error {
	if cur == nil && next == nil {
		return nil
	}
	if cur == nil || next == nil {
		return fmt.Errorf("%w: %s can only be changed via native approval", ErrNativeApprovalRequired, name)
	}
	if *next > *cur {
		return fmt.Errorf("%w: %s cannot be raised from %d to %d", ErrNativeApprovalRequired, name, *cur, *next)
	}
	return nil
}

// ApplyNativeUpdate applies a change approved through the governor-owned
// native OS dialog. Hard ceilings still apply via Validate.
func ApplyNativeUpdate(cur, next Envelope) (Envelope, error) {
	if err := cur.Validate(); err != nil {
		return Envelope{}, fmt.Errorf("current envelope: %w", err)
	}
	if err := next.Validate(); err != nil {
		return Envelope{}, fmt.Errorf("requested envelope: %w", err)
	}
	if next.V != cur.V {
		return Envelope{}, errors.New("envelope version cannot change")
	}
	if next.Operator != cur.Operator {
		return Envelope{}, errors.New("operator profile cannot change through updates")
	}
	return next.Normalized(), nil
}

// DutyLimit returns the volunteer DutyBucket limit for the CPU resource.
func (r DutyResource) DutyLimit() DutyLimit {
	return r.DutyLimitFor(false)
}

// DutyLimitFor returns the DutyBucket limit for the CPU resource profile.
func (r DutyResource) DutyLimitFor(operator bool) DutyLimit {
	return DutyLimit{DutyPct: r.DutyPct, WindowMs: r.WindowMs, BurstMs: r.BurstMs, Operator: operator}
}

// DutyLimit returns the volunteer DutyBucket limit for the GPU resource.
func (r GPUResource) DutyLimit() DutyLimit {
	return r.DutyLimitFor(false)
}

// DutyLimitFor returns the DutyBucket limit for the GPU resource profile.
// GPU work is never on the maintainer profile. Envelope.GPUDutyLimit applies
// the volunteer's share.
func (r GPUResource) DutyLimitFor(operator bool) DutyLimit {
	_ = operator
	return DutyLimit{DutyPct: r.DutyPct, WindowMs: r.WindowMs, BurstMs: r.BurstMs}
}
