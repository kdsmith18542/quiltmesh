package supervisor

import (
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
)

// LimitsFromEnvelope derives the daemon/background cgroup limits from the
// authoritative Shared-mode envelope. CPU.DutyPct is the S5 percent across
// all CPUs; RAM.MaxBytes, clamped to the memory share, is the hard
// memory allowance. A small floor keeps
// the control/sidecar process able to serve IPC even if a UI lowers a cap to
// an unusable value; the Local-inference executor runs in a separate uncapped
// cgroup and is not bounded by these donation caps.
func LimitsFromEnvelope(env governor.Envelope, fallback Limits) Limits {
	out := fallback
	// The daemon's own cgroup also carries seeding and IPC, so it follows
	// the CPU duty setting rather than the compute share.
	if env.Resources.CPU.DutyPct > 0 {
		out.CPUPct = env.Resources.CPU.DutyPct
	}
	if env.Resources.RAM.MaxBytes > 0 {
		out.MemoryBytes = env.Resources.RAM.MaxBytes
	}
	// The OS backstop follows the same rule as admission: never more than
	// the chosen share of the machine's own RAM (25% on maintainer nodes).
	if ceiling := governor.MemoryCeiling(env, governor.ResourceCPU, governor.CurrentMachineMemory()); ceiling > 0 && ceiling < out.MemoryBytes {
		out.MemoryBytes = ceiling
	}
	if out.CPUPct < 0.5 {
		out.CPUPct = 0.5
	}
	const minControlMemory = 64 << 20
	if out.MemoryBytes < minControlMemory {
		out.MemoryBytes = minControlMemory
	}
	return out
}
