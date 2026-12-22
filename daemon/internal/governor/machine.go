package governor

import (
	"context"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

// MachineMemory is the machine's own total RAM and VRAM. Shared work may
// only use a share of it (the chosen share for volunteers,
// MaxOperatorMemoryPct for maintainer nodes), whatever the envelope's byte
// limits say. Zero means the total could not be measured, and Shared work on
// that resource fails closed.
type MachineMemory struct {
	RAMBytes  uint64 `json:"ramBytes"`
	VRAMBytes uint64 `json:"vramBytes"`
}

var (
	machineMu       sync.Mutex
	machineProbed   bool
	machineCached   MachineMemory
	machineOverride *MachineMemory
)

func probeMachineMemory() MachineMemory {
	m := MachineMemory{RAMBytes: hardware.SampleSystem("").RAMTotalBytes}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if sample, err := hardware.DefaultGPUSampler().Sample(ctx); err == nil && sample.Available {
		m.VRAMBytes = sample.VRAMTotalBytes
	}
	return m
}

// CurrentMachineMemory returns the machine's total RAM/VRAM, probed once per
// process.
func CurrentMachineMemory() MachineMemory {
	machineMu.Lock()
	defer machineMu.Unlock()
	if machineOverride != nil {
		return *machineOverride
	}
	if !machineProbed {
		machineCached = probeMachineMemory()
		machineProbed = true
	}
	return machineCached
}

// OverrideMachineMemory pins the machine totals (tests and lab harnesses
// only) and returns a function restoring the previous state.
func OverrideMachineMemory(m MachineMemory) (restore func()) {
	machineMu.Lock()
	prev := machineOverride
	v := m
	machineOverride = &v
	machineMu.Unlock()
	return func() {
		machineMu.Lock()
		machineOverride = prev
		machineMu.Unlock()
	}
}

func pctOf(total uint64, pct float64) uint64 {
	if total == 0 || pct <= 0 {
		return 0
	}
	return uint64(float64(total) * pct / 100.0)
}

// MemoryCeiling is the most memory Shared work on resource may use: the
// envelope's byte limit, but never more than the machine share (the chosen
// share for volunteers, 06 #60; 25% for maintainer nodes). It returns 0 when
// the resource is unusable (unknown resource, maintainer GPU, zero share, or
// unmeasured machine total).
func MemoryCeiling(env Envelope, resource ResourceKind, machine MachineMemory) uint64 {
	var envLimit, total uint64
	switch resource {
	case ResourceCPU:
		envLimit, total = env.Resources.RAM.MaxBytes, machine.RAMBytes
	case ResourceGPU:
		if env.Operator {
			return 0
		}
		envLimit, total = env.Resources.GPU.VRAMBytes, machine.VRAMBytes
	default:
		return 0
	}
	share := pctOf(total, env.memoryPct())
	if share < envLimit {
		return share
	}
	return envLimit
}
