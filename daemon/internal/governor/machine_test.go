package governor

import (
	"os"
	"testing"
	"time"
)

// Tests run against fixed machine totals so results do not depend on the
// test host's RAM or GPU.
func TestMain(m *testing.M) {
	restore := OverrideMachineMemory(MachineMemory{RAMBytes: 64 << 30, VRAMBytes: 16 << 30})
	code := m.Run()
	restore()
	os.Exit(code)
}

func TestMemoryCeilingIsTenPercentOfMachine(t *testing.T) {
	env := DefaultEnvelope()
	env.SharePct = 10
	env.SharedMode = true
	env.Resources.RAM.MaxBytes = 32 << 30
	env.Resources.GPU.VRAMBytes = 8 << 30
	machine := MachineMemory{RAMBytes: 16 << 30, VRAMBytes: 4 << 30}

	// Envelope limits above 10% are clamped to 10% of the machine.
	if got, want := MemoryCeiling(env, ResourceCPU, machine), uint64(16<<30)/10; got != want {
		t.Fatalf("cpu ceiling = %d, want %d", got, want)
	}
	if got, want := MemoryCeiling(env, ResourceGPU, machine), uint64(4<<30)/10; got != want {
		t.Fatalf("gpu ceiling = %d, want %d", got, want)
	}
	// A lower envelope limit wins.
	env.Resources.RAM.MaxBytes = 100 << 20
	if got := MemoryCeiling(env, ResourceCPU, machine); got != 100<<20 {
		t.Fatalf("cpu ceiling with lower envelope = %d", got)
	}
	// Unmeasured totals fail closed.
	if got := MemoryCeiling(env, ResourceGPU, MachineMemory{RAMBytes: 16 << 30}); got != 0 {
		t.Fatalf("unmeasured VRAM ceiling = %d, want 0", got)
	}
	// Maintainer nodes: 25% of RAM, never GPU.
	env.Operator = true
	env.Resources.RAM.MaxBytes = 32 << 30
	if got, want := MemoryCeiling(env, ResourceCPU, machine), uint64(16<<30)/4; got != want {
		t.Fatalf("maintainer cpu ceiling = %d, want %d", got, want)
	}
	if got := MemoryCeiling(env, ResourceGPU, machine); got != 0 {
		t.Fatalf("maintainer gpu ceiling = %d, want 0", got)
	}
}

// A donor cannot load a whole model that needs more than 10% of the
// machine's memory, even when the envelope's byte limit would allow it.
func TestAdmitDeniesWorkAboveTenPercentOfMachine(t *testing.T) {
	restore := OverrideMachineMemory(MachineMemory{RAMBytes: 8 << 30, VRAMBytes: 4 << 30})
	defer restore()
	now := time.Now()
	env := DefaultEnvelope()
	env.SharePct = 10
	env.SharedMode = true
	env.Resources.CPU.Enabled = true
	env.Resources.RAM.Enabled = true
	env.Resources.RAM.MaxBytes = 4 << 30 // envelope says 4 GiB (50% of this machine)
	g, err := New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := g.GrantLease(now)
	if err != nil {
		t.Fatal(err)
	}
	guards := GuardState{IdleKnown: true, IdleFor: time.Hour, PowerKnown: true, MeteredKnown: true}
	limits := AdmissionLimits{MaxContextTokens: 512, MaxBatchTokens: 64, MaxOutputTokens: 16, MaxFirstQuantum: 50 * time.Millisecond}
	req := AdmissionRequest{
		Resource: ResourceCPU, LeaseID: lease.ID, ContextTokens: 256, BatchTokens: 32, MaxOutputTokens: 8,
		KV:           KVConfig{Layers: 4, KVHeads: 2, HeadDim: 64, Dtype: "f16"},
		FirstQuantum: 10 * time.Millisecond,
	}
	// ~1 GiB of weights: within the envelope, above 10% of 8 GiB.
	req.WeightsBytes = 1 << 30
	if d := g.Admit(req, limits, guards, now); d.Admitted || d.Reason != DenyMemoryExceeded {
		t.Fatalf("1 GiB slice on an 8 GiB machine: %+v", d)
	}
	// A 200 MiB slice fits inside 10%.
	req.WeightsBytes = 200 << 20
	if d := g.Admit(req, limits, guards, now); !d.Admitted {
		t.Fatalf("200 MiB slice denied: %+v", d)
	}
}
