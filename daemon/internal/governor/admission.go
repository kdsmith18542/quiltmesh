package governor

import (
	"errors"
	"fmt"
	"math/big"
	"time"
)

// ResourceKind identifies the donated compute resource being scheduled.
type ResourceKind string

const (
	ResourceCPU     ResourceKind = "cpu"
	ResourceGPU     ResourceKind = "gpu"
	ResourceNetwork ResourceKind = "network"
)

// DenyReason is a metadata-only, content-free admission/preemption reason.
type DenyReason string

const (
	DenyNone                   DenyReason = ""
	DenySharedModeOff          DenyReason = "shared_mode_off"
	DenyResourceDisabled       DenyReason = "resource_disabled"
	DenyMemoryResourceDisabled DenyReason = "memory_resource_disabled"
	DenyLeaseRequired          DenyReason = "lease_required"
	DenyLeaseExpired           DenyReason = "lease_expired"
	DenyLeaseUnknown           DenyReason = "lease_unknown"
	DenyIdleUnknown            DenyReason = "idle_unknown"
	DenyIdleNotMet             DenyReason = "idle_not_met"
	DenyPowerUnknown           DenyReason = "power_unknown"
	DenyOnBattery              DenyReason = "on_battery"
	DenyMetered                DenyReason = "metered"
	DenyMeteredUnknown         DenyReason = "metered_unknown"
	DenyPaused                 DenyReason = "paused"
	DenyForeground             DenyReason = "foreground"
	DenyInvalidRequest         DenyReason = "invalid_request"
	DenyContextExceeded        DenyReason = "context_exceeded"
	DenyBatchExceeded          DenyReason = "batch_exceeded"
	DenyTokensExceeded         DenyReason = "tokens_exceeded"
	DenyQuantumExceeded        DenyReason = "quantum_exceeded"
	DenyMemoryExceeded         DenyReason = "memory_exceeded"
	DenyDutyQueued             DenyReason = "duty_queued"
	DenyDutyBudget             DenyReason = "duty_budget"
	DenyVRAMExceeded           DenyReason = "vram_exceeded"
	DenyVRAMUnverified         DenyReason = "vram_unverified"
	DenyGPUMeterUnavailable    DenyReason = "gpu_meter_unavailable"
	DenyGuardsStale            DenyReason = "guards_stale"
	DenyGovernorUnavailable    DenyReason = "governor_unavailable"
)

// GuardState is the supervisor/OS input to fail-closed guards. Unknown idle,
// power or metered state fails closed when the corresponding guard is enabled.
type GuardState struct {
	IdleKnown    bool          `json:"idleKnown"`
	IdleFor      time.Duration `json:"idleFor"`
	PowerKnown   bool          `json:"powerKnown"`
	OnBattery    bool          `json:"onBattery"`
	MeteredKnown bool          `json:"meteredKnown"`
	Metered      bool          `json:"metered"`
	Foreground   bool          `json:"foreground"`
	// Paused is the person's own pause of all sharing.
	Paused bool `json:"paused,omitempty"`
}

// EvaluateGuards checks envelope guards before donor work. Unknown idle/power
// state fails closed; foreground/battery/metered pause work when guarded.
func EvaluateGuards(env Envelope, guards GuardState) (bool, DenyReason) {
	if !env.Active() {
		return false, DenySharedModeOff
	}
	if guards.Paused {
		return false, DenyPaused
	}
	if env.Guards.IdleOnly {
		if !guards.IdleKnown {
			return false, DenyIdleUnknown
		}
		threshold := time.Duration(env.Guards.IdleThresholdSec) * time.Second
		if guards.IdleFor < threshold {
			return false, DenyIdleNotMet
		}
	}
	if env.Guards.PauseOnBattery {
		if !guards.PowerKnown {
			return false, DenyPowerUnknown
		}
		if guards.OnBattery {
			return false, DenyOnBattery
		}
	}
	if env.Guards.PauseOnMetered {
		if !guards.MeteredKnown {
			return false, DenyMeteredUnknown
		}
		if guards.Metered {
			return false, DenyMetered
		}
	}
	if env.Guards.ForegroundEvict && guards.Foreground {
		return false, DenyForeground
	}
	return true, DenyNone
}

// KVConfig describes KV-cache dimensions for conservative memory accounting.
// Dtype accepts f32, f16, bf16, q8_0 (17/16 bytes/element) and q4_0 (9/16).
type KVConfig struct {
	Layers  uint64 `json:"layers"`
	KVHeads uint64 `json:"kvHeads"`
	HeadDim uint64 `json:"headDim"`
	Dtype   string `json:"dtype"`
}

func kvBytesPerElement(dtype string) (num, den uint64, err error) {
	switch dtype {
	case "f32":
		return 4, 1, nil
	case "f16", "bf16":
		return 2, 1, nil
	case "q8_0":
		return 17, 16, nil
	case "q4_0":
		return 9, 16, nil
	default:
		return 0, 0, fmt.Errorf("unsupported KV dtype %q", dtype)
	}
}

// KVCacheBytes returns conservative KV-cache bytes for contextTokens:
// layers * 2 (K and V) * kvHeads * headDim * contextTokens * dtype bytes,
// rounded up to a whole byte. Overflow returns an error (fail closed).
func KVCacheBytes(cfg KVConfig, contextTokens uint64) (uint64, error) {
	if cfg.Layers == 0 || cfg.KVHeads == 0 || cfg.HeadDim == 0 {
		return 0, errors.New("KV config layers, kvHeads and headDim must be positive")
	}
	num, den, err := kvBytesPerElement(cfg.Dtype)
	if err != nil {
		return 0, err
	}
	if contextTokens == 0 {
		return 0, nil
	}
	total := big.NewInt(1)
	for _, v := range []uint64{cfg.Layers, 2, cfg.KVHeads, cfg.HeadDim, contextTokens, num} {
		total.Mul(total, new(big.Int).SetUint64(v))
	}
	// ceil(total / den)
	total.Add(total, new(big.Int).SetUint64(den-1))
	total.Quo(total, new(big.Int).SetUint64(den))
	if !total.IsUint64() {
		return 0, errors.New("KV cache byte estimate overflow")
	}
	return total.Uint64(), nil
}

// MemoryEstimate is the conservative peak memory breakdown for a job.
type MemoryEstimate struct {
	WeightsBytes    uint64 `json:"weightsBytes"`
	KVCacheBytes    uint64 `json:"kvCacheBytes"`
	ActivationBytes uint64 `json:"activationBytes"`
	RuntimeBytes    uint64 `json:"runtimeBytes"`
	PeakBytes       uint64 `json:"peakBytes"`
}

func checkedAdd(a, b uint64) (uint64, error) {
	if a > ^uint64(0)-b {
		return 0, errors.New("memory estimate overflow")
	}
	return a + b, nil
}

// PeakMemory computes weights + KV(context,dtype) + activation peak + runtime
// overhead with checked 64-bit arithmetic (overflow fails closed).
func PeakMemory(req AdmissionRequest) (MemoryEstimate, error) {
	var est MemoryEstimate
	kv, err := KVCacheBytes(req.KV, req.ContextTokens)
	if err != nil {
		return MemoryEstimate{}, err
	}
	peak, err := checkedAdd(req.WeightsBytes, kv)
	if err != nil {
		return MemoryEstimate{}, err
	}
	peak, err = checkedAdd(peak, req.ActivationPeakBytes)
	if err != nil {
		return MemoryEstimate{}, err
	}
	peak, err = checkedAdd(peak, req.RuntimeOverheadBytes)
	if err != nil {
		return MemoryEstimate{}, err
	}
	est.WeightsBytes = req.WeightsBytes
	est.KVCacheBytes = kv
	est.ActivationBytes = req.ActivationPeakBytes
	est.RuntimeBytes = req.RuntimeOverheadBytes
	est.PeakBytes = peak
	return est, nil
}

// AdmissionLimits are the manifest/donor policy bounds for an offered job.
// All fields must be positive; zero bounds fail closed.
type AdmissionLimits struct {
	MaxContextTokens uint64        `json:"maxContextTokens"`
	MaxBatchTokens   uint64        `json:"maxBatchTokens"`
	MaxOutputTokens  uint64        `json:"maxOutputTokens"`
	MaxFirstQuantum  time.Duration `json:"maxFirstQuantum"`
}

func (l AdmissionLimits) Validate() error {
	if l.MaxContextTokens == 0 || l.MaxBatchTokens == 0 || l.MaxOutputTokens == 0 || l.MaxFirstQuantum <= 0 {
		return errors.New("admission limits must all be positive")
	}
	return nil
}

// ClampAdmissionRequest clamps context, batch, output tokens and first quantum
// to policy bounds before offering/admitting work. It returns clamped=true if
// any field was reduced. Governance never lets a peer raise a bound.
func ClampAdmissionRequest(req AdmissionRequest, limits AdmissionLimits) (AdmissionRequest, bool) {
	out := req
	clamped := false
	if limits.MaxContextTokens > 0 && out.ContextTokens > limits.MaxContextTokens {
		out.ContextTokens = limits.MaxContextTokens
		clamped = true
	}
	if limits.MaxBatchTokens > 0 && out.BatchTokens > limits.MaxBatchTokens {
		out.BatchTokens = limits.MaxBatchTokens
		clamped = true
	}
	if out.ContextTokens > 0 && out.BatchTokens > out.ContextTokens {
		out.BatchTokens = out.ContextTokens
		clamped = true
	}
	if limits.MaxOutputTokens > 0 && out.MaxOutputTokens > limits.MaxOutputTokens {
		out.MaxOutputTokens = limits.MaxOutputTokens
		clamped = true
	}
	if limits.MaxFirstQuantum > 0 && out.FirstQuantum > limits.MaxFirstQuantum {
		out.FirstQuantum = limits.MaxFirstQuantum
		clamped = true
	}
	return out, clamped
}

// AdmissionRequest is one donor work request (whole-model or stage slice).
type AdmissionRequest struct {
	Resource             ResourceKind  `json:"resource"`
	LeaseID              string        `json:"leaseId"`
	WeightsBytes         uint64        `json:"weightsBytes"`
	KV                   KVConfig      `json:"kv"`
	ContextTokens        uint64        `json:"contextTokens"`
	BatchTokens          uint64        `json:"batchTokens"`
	MaxOutputTokens      uint64        `json:"maxOutputTokens"`
	ActivationPeakBytes  uint64        `json:"activationPeakBytes"`
	RuntimeOverheadBytes uint64        `json:"runtimeOverheadBytes"`
	FirstQuantum         time.Duration `json:"firstQuantum"`
	WaitDeadline         time.Duration `json:"waitDeadline"`
}

// AdmissionDecision is a metadata-only admission/queue result.
type AdmissionDecision struct {
	Admitted bool           `json:"admitted"`
	Queued   bool           `json:"queued"`
	Reason   DenyReason     `json:"reason,omitempty"`
	Memory   MemoryEstimate `json:"memory"`
	DutyAt   time.Time      `json:"dutyAt,omitempty"`
	Wait     time.Duration  `json:"wait,omitempty"`
}

func denyDecision(reason DenyReason, est MemoryEstimate) AdmissionDecision {
	return AdmissionDecision{Reason: reason, Memory: est}
}
