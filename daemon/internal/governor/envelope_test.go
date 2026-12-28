package governor

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func i64(v int64) *int64 { return &v }

func enabledEnvelope() Envelope {
	e := DefaultEnvelope()
	e.SharedMode = true
	e.SharePct = 10
	e.Resources.CPU.Enabled = true
	e.Resources.GPU.Enabled = true
	e.Resources.RAM.Enabled = true
	e.Resources.Disk.Enabled = true
	e.Resources.Network.Enabled = true
	return e
}

func TestEnvelopeDefaultAndValidation(t *testing.T) {
	e := DefaultEnvelope()
	if err := e.Validate(); err != nil {
		t.Fatalf("default envelope invalid: %v", err)
	}
	if e.SharedMode || e.Resources.CPU.Enabled || e.Resources.GPU.Enabled || e.Resources.RAM.Enabled || e.Resources.Disk.Enabled || e.Resources.Network.Enabled {
		t.Fatalf("default envelope must be Local inference with all contribution toggles off: %+v", e)
	}
	if e.V != EnvelopeVersion || e.LeaseMs != 2000 || e.Resources.UploadBytesMonth != DefaultMonthlyUploadBytes ||
		!e.Guards.IdleOnly || !e.Guards.PauseOnBattery || !e.Guards.PauseOnMetered || !e.Guards.ForegroundEvict ||
		e.Resources.CPU.DutyPct != 10 || e.Resources.CPU.WindowMs != 10000 || e.Resources.CPU.BurstMs != 250 {
		t.Fatalf("unexpected defaults: %+v", e)
	}
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Envelope
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded != e {
		t.Fatalf("JSON roundtrip mismatch: %+v vs %+v", decoded, e)
	}
	for _, want := range []string{`"uploadBytesMonth":53687091200`, `"windowMs":10000`, `"leaseMs":2000`, `"upKbpsOverride":null`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("JSON missing %s: %s", want, raw)
		}
	}

	// Toggles are cleared when Shared mode is off.
	on := enabledEnvelope()
	on.SharedMode = false
	norm := on.Normalized()
	if norm.Resources.CPU.Enabled || norm.Resources.GPU.Enabled || norm.Resources.RAM.Enabled ||
		norm.Resources.Disk.Enabled || norm.Resources.Network.Enabled {
		t.Fatalf("Normalized kept contribution enabled with Shared off: %+v", norm)
	}
	if got := on.Normalized(); got.SharedMode {
		t.Fatal("Normalized changed SharedMode")
	}
	if err := on.Validate(); err != nil {
		t.Fatalf("Validate should allow toggles before Normalized: %v", err)
	}
}

func TestEnvelopeValidationRejectsBadValues(t *testing.T) {
	base := DefaultEnvelope()
	cases := []struct {
		name string
		mut  func(*Envelope)
	}{
		{"bad version", func(e *Envelope) { e.V = 1 }},
		{"zero lease", func(e *Envelope) { e.LeaseMs = 0 }},
		{"huge lease", func(e *Envelope) { e.LeaseMs = maxLeaseMs + 1 }},
		{"cpu pct too high", func(e *Envelope) { e.Resources.CPU.DutyPct = 100.1 }},
		{"share too high", func(e *Envelope) { e.SharePct = 100.1 }},
		{"share negative", func(e *Envelope) { e.SharePct = -1 }},
		{"share NaN", func(e *Envelope) { e.SharePct = math.NaN() }},
		{"cpu pct negative", func(e *Envelope) { e.Resources.CPU.DutyPct = -1 }},
		{"cpu pct NaN", func(e *Envelope) { e.Resources.CPU.DutyPct = math.NaN() }},
		{"cpu window zero", func(e *Envelope) { e.Resources.CPU.WindowMs = 0 }},
		{"cpu window overflow", func(e *Envelope) { e.Resources.CPU.WindowMs = maxDutyWindowMs + 1 }},
		{"cpu burst negative", func(e *Envelope) { e.Resources.CPU.BurstMs = -1 }},
		{"cpu burst overflow", func(e *Envelope) { e.Resources.CPU.BurstMs = maxDutyWindowMs + 1 }},
		{"gpu pct too high", func(e *Envelope) { e.Resources.GPU.DutyPct = 101 }},
		{"gpu window zero", func(e *Envelope) { e.Resources.GPU.WindowMs = 0 }},
		{"gpu burst negative", func(e *Envelope) { e.Resources.GPU.BurstMs = -1 }},
		{"gpu vram zero", func(e *Envelope) { e.Resources.GPU.VRAMBytes = 0 }},
		{"ram zero", func(e *Envelope) { e.Resources.RAM.MaxBytes = 0 }},
		{"disk zero", func(e *Envelope) { e.Resources.Disk.MaxBytes = 0 }},
		{"disk over max", func(e *Envelope) { e.Resources.Disk.MaxBytes = MaxDiskBytes + 1 }},
		{"disk free pct", func(e *Envelope) { e.Resources.Disk.MaxFreePct = 101 }},
		{"network up pct high", func(e *Envelope) { e.Resources.Network.UpPct = 100.5 }},
		{"network down pct negative", func(e *Envelope) { e.Resources.Network.DownPct = -0.1 }},
		{"network down NaN", func(e *Envelope) { e.Resources.Network.DownPct = math.NaN() }},
		{"up override zero", func(e *Envelope) { e.Resources.Network.UpKbpsOverride = i64(0) }},
		{"down override negative", func(e *Envelope) { e.Resources.Network.DownKbpsOverride = i64(-5) }},
		{"upload over max", func(e *Envelope) { e.Resources.UploadBytesMonth = MaxMonthlyUploadBytes + 1 }},
		{"idle threshold negative", func(e *Envelope) { e.Guards.IdleThresholdSec = -1 }},
		{"idle threshold huge", func(e *Envelope) { e.Guards.IdleThresholdSec = maxIdleThresholdSec + 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := base
			tc.mut(&e)
			if err := e.Validate(); err == nil {
				t.Fatalf("accepted invalid envelope: %+v", e)
			}
		})
	}
	// Effective bursts may be larger than windowMs and are clamped by the B
	// formula, so validation only rejects negative burst values.
	ok := base
	ok.Resources.CPU.BurstMs = 999999
	if err := ok.Validate(); err != nil {
		t.Fatalf("rejected non-negative burstMs: %v", err)
	}
}

func TestApplyUIUpdateLowerOnly(t *testing.T) {
	cur := enabledEnvelope()
	cur.Resources.CPU.DutyPct = 8
	cur.Resources.GPU.DutyPct = 8
	cur.Resources.UploadBytesMonth = 10 << 30
	cur.Resources.Disk.MaxBytes = 10 << 30
	cur.Resources.Network.UpPct = 8
	cur.Resources.Network.DownPct = 8
	cur.Resources.Network.UpKbpsOverride = i64(500)
	cur.Resources.Network.DownKbpsOverride = i64(500)
	if err := cur.Validate(); err != nil {
		t.Fatalf("test envelope invalid: %v", err)
	}

	lower := cur
	lower.Resources.CPU.DutyPct = 5
	lower.Resources.CPU.WindowMs = 5000
	lower.Resources.CPU.BurstMs = 100
	lower.Resources.GPU.DutyPct = 5
	lower.Resources.GPU.WindowMs = 5000
	lower.Resources.GPU.BurstMs = 100
	lower.Resources.GPU.VRAMBytes = 512 << 20
	lower.Resources.RAM.MaxBytes = 1 << 30
	lower.Resources.Disk.MaxBytes = 5 << 30
	lower.Resources.Disk.MaxFreePct = 20
	lower.Resources.Network.UpPct = 4
	lower.Resources.Network.DownPct = 4
	lower.Resources.Network.UpKbpsOverride = i64(250)
	lower.Resources.Network.DownKbpsOverride = i64(250)
	lower.Resources.UploadBytesMonth = 5 << 30
	lower.Resources.Disk.Enabled = false
	lower.Resources.Network.Enabled = false
	lower.Guards.IdleThresholdSec = 600
	lower.LeaseMs = 1000
	out, err := ApplyUIUpdate(cur, lower)
	if err != nil {
		t.Fatalf("lower update rejected: %v", err)
	}
	if out != lower {
		t.Fatalf("out = %+v want %+v", out, lower)
	}
	if err := out.Validate(); err != nil {
		t.Fatal(err)
	}

	// Leaving Shared mode is allowed and clears all contribution toggles.
	left := cur
	left.SharedMode = false
	left.Resources.CPU.Enabled = true // stale toggles must be normalized off
	left.Resources.GPU.Enabled = true
	left.Resources.RAM.Enabled = true
	left.Resources.Disk.Enabled = true
	left.Resources.Network.Enabled = true
	out, err = ApplyUIUpdate(cur, left)
	if err != nil {
		t.Fatalf("leaving Shared mode rejected: %v", err)
	}
	if out.SharedMode || out.Resources.CPU.Enabled || out.Resources.GPU.Enabled || out.Resources.RAM.Enabled ||
		out.Resources.Disk.Enabled || out.Resources.Network.Enabled {
		t.Fatalf("leaving Shared mode left toggles on: %+v", out)
	}

	// Enabling Shared mode from Local requires native approval.
	if _, err := ApplyUIUpdate(DefaultEnvelope(), cur); !errors.Is(err, ErrNativeApprovalRequired) {
		t.Fatalf("enable Shared error = %v", err)
	}

	// Enabling a disabled resource requires native approval.
	curOffCPU := cur
	curOffCPU.Resources.CPU.Enabled = false
	nextOnCPU := curOffCPU
	nextOnCPU.Resources.CPU.Enabled = true
	if _, err := ApplyUIUpdate(curOffCPU, nextOnCPU); !errors.Is(err, ErrNativeApprovalRequired) {
		t.Fatalf("enable resource error = %v", err)
	}

	raiseCases := map[string]func(*Envelope){
		"cpu duty":              func(e *Envelope) { e.Resources.CPU.DutyPct = 9 },
		"cpu window":            func(e *Envelope) { e.Resources.CPU.WindowMs = 12000 },
		"cpu burst":             func(e *Envelope) { e.Resources.CPU.BurstMs = 300 },
		"gpu duty":              func(e *Envelope) { e.Resources.GPU.DutyPct = 9 },
		"gpu window":            func(e *Envelope) { e.Resources.GPU.WindowMs = 12000 },
		"gpu burst":             func(e *Envelope) { e.Resources.GPU.BurstMs = 300 },
		"gpu vram":              func(e *Envelope) { e.Resources.GPU.VRAMBytes = cur.Resources.GPU.VRAMBytes + 1 },
		"ram":                   func(e *Envelope) { e.Resources.RAM.MaxBytes = cur.Resources.RAM.MaxBytes + 1 },
		"disk max":              func(e *Envelope) { e.Resources.Disk.MaxBytes = cur.Resources.Disk.MaxBytes + 1 },
		"disk free floor":       func(e *Envelope) { e.Resources.Disk.MaxFreePct = 5 },
		"network up pct":        func(e *Envelope) { e.Resources.Network.UpPct = 9 },
		"network down pct":      func(e *Envelope) { e.Resources.Network.DownPct = 9 },
		"network up override":   func(e *Envelope) { e.Resources.Network.UpKbpsOverride = i64(600) },
		"network down override": func(e *Envelope) { e.Resources.Network.DownKbpsOverride = i64(600) },
		"network override added": func(e *Envelope) {
			c := *e
			c.Resources.Network.UpKbpsOverride = nil
			*e = c
		},
		"upload monthly":       func(e *Envelope) { e.Resources.UploadBytesMonth = cur.Resources.UploadBytesMonth + 1 },
		"guard idle off":       func(e *Envelope) { e.Guards.IdleOnly = false },
		"guard idle lower":     func(e *Envelope) { e.Guards.IdleThresholdSec = 100 },
		"guard battery off":    func(e *Envelope) { e.Guards.PauseOnBattery = false },
		"guard metered off":    func(e *Envelope) { e.Guards.PauseOnMetered = false },
		"guard foreground off": func(e *Envelope) { e.Guards.ForegroundEvict = false },
		"lease raised":         func(e *Envelope) { e.LeaseMs = 3000 },
	}
	for name, mut := range raiseCases {
		t.Run(name, func(t *testing.T) {
			next := cur
			mut(&next)
			if _, err := ApplyUIUpdate(cur, next); !errors.Is(err, ErrNativeApprovalRequired) {
				t.Fatalf("raise/weaken error = %v (want ErrNativeApprovalRequired)", err)
			}
		})
	}
	// Removing an existing speed override (raising the cap) requires native approval.
	curNoOverride := cur
	curNoOverride.Resources.Network.UpKbpsOverride = nil
	curNoOverride.Resources.Network.DownKbpsOverride = nil
	if _, err := ApplyUIUpdate(curNoOverride, cur); !errors.Is(err, ErrNativeApprovalRequired) {
		t.Fatalf("adding override from UI error = %v", err)
	}
	nextNoOverride := cur
	nextNoOverride.Resources.Network.UpKbpsOverride = nil
	if _, err := ApplyUIUpdate(cur, nextNoOverride); !errors.Is(err, ErrNativeApprovalRequired) {
		t.Fatalf("removing override from UI error = %v", err)
	}

	// Guard strengthening and disabling a resource without changing caps work.
	strengthen := cur
	strengthen.Guards.IdleOnly = true
	strengthen.Guards.IdleThresholdSec = 1000
	strengthen.Guards.PauseOnBattery = true
	strengthen.Guards.PauseOnMetered = true
	strengthen.Guards.ForegroundEvict = true
	if _, err := ApplyUIUpdate(cur, strengthen); err != nil {
		t.Fatalf("stricter guards rejected: %v", err)
	}
	disableGPU := cur
	disableGPU.Resources.GPU.Enabled = false
	if out, err := ApplyUIUpdate(cur, disableGPU); err != nil || out.Resources.GPU.Enabled {
		t.Fatalf("disable GPU failed: out=%+v err=%v", out, err)
	}
}

func TestApplyNativeUpdateCanEnableAndRaiseWithinCeilings(t *testing.T) {
	cur := DefaultEnvelope()
	next := enabledEnvelope()
	next.Resources.CPU.DutyPct = 10
	next.Resources.GPU.DutyPct = 10
	out, err := ApplyNativeUpdate(cur, next)
	if err != nil {
		t.Fatalf("native enable rejected: %v", err)
	}
	if !out.SharedMode || !out.Resources.CPU.Enabled || !out.Resources.GPU.Enabled || !out.Resources.RAM.Enabled ||
		!out.Resources.Disk.Enabled || !out.Resources.Network.Enabled {
		t.Fatalf("native enable lost toggles: %+v", out)
	}
	// Native path still enforces hard policy ceilings.
	tooHigh := next
	tooHigh.Resources.CPU.DutyPct = 101
	if _, err := ApplyNativeUpdate(cur, tooHigh); err == nil || errors.Is(err, ErrNativeApprovalRequired) {
		t.Fatalf("over-ceiling native update error = %v", err)
	}
	overUpload := next
	overUpload.Resources.UploadBytesMonth = MaxMonthlyUploadBytes + 1
	if _, err := ApplyNativeUpdate(cur, overUpload); err == nil {
		t.Fatal("accepted upload above hard ceiling")
	}
	// Native update to Shared off normalizes toggles.
	off := next
	off.SharedMode = false
	out, err = ApplyNativeUpdate(cur, off)
	if err != nil {
		t.Fatal(err)
	}
	if out.Resources.CPU.Enabled || out.Resources.GPU.Enabled || out.Resources.RAM.Enabled || out.Resources.Disk.Enabled || out.Resources.Network.Enabled {
		t.Fatalf("native Shared-off kept toggles: %+v", out)
	}
	if _, err := ApplyNativeUpdate(cur, func() Envelope { v := cur; v.V = 1; return v }()); err == nil {
		t.Fatal("accepted version change")
	}
}

func TestOperatorEnvelopeProfileCapsAndImmutability(t *testing.T) {
	op := DefaultEnvelope()
	op.Operator = true
	op.SharedMode = true
	op.Resources.CPU.DutyPct = MaxOperatorCPUDutyPct
	op.Resources.GPU.DutyPct = 0
	op.Resources.Disk.MaxBytes = 500 << 30
	op.Resources.Network.Enabled = true
	op.Resources.Network.UpPct = 100
	op.Resources.Network.DownPct = 100
	op.Resources.Network.UpKbpsOverride = i64(400000)
	op.Resources.Network.DownKbpsOverride = i64(400000)
	op.Resources.UploadBytesMonth = 0 // operator unlimited monthly upload
	op.Guards = Guards{IdleOnly: false, IdleThresholdSec: 300, PauseOnBattery: false, PauseOnMetered: false, ForegroundEvict: false}
	if err := op.Validate(); err != nil {
		t.Fatalf("operator envelope rejected: %v", err)
	}
	raw, err := json.Marshal(op)
	if err != nil || !strings.Contains(string(raw), `"operator":true`) {
		t.Fatalf("operator JSON = %s err=%v", raw, err)
	}
	var decoded Envelope
	if err := json.Unmarshal(raw, &decoded); err != nil || !decoded.Operator || decoded.Resources.UploadBytesMonth != 0 {
		t.Fatalf("operator roundtrip = %+v err=%v", decoded, err)
	}
	// Operator ceilings are finite and still validated.
	for name, mutate := range map[string]func(*Envelope){
		"cpu duty over 25":  func(e *Envelope) { e.Resources.CPU.DutyPct = MaxOperatorCPUDutyPct + 0.1 },
		"gpu duty over 100": func(e *Envelope) { e.Resources.GPU.DutyPct = MaxSharePct + 0.1 },
		"gpu enabled":       func(e *Envelope) { e.Resources.GPU.Enabled = true },
		"network pct over":  func(e *Envelope) { e.Resources.Network.UpPct = 100.1 },
		"disk over":         func(e *Envelope) { e.Resources.Disk.MaxBytes = MaxOperatorDiskBytes + 1 },
		"monthly over":      func(e *Envelope) { e.Resources.UploadBytesMonth = MaxOperatorMonthlyUploadBytes + 1 },
	} {
		bad := op
		mutate(&bad)
		if err := bad.Validate(); err == nil {
			t.Fatalf("accepted invalid operator envelope %s: %+v", name, bad)
		}
	}
	// The same high caps remain rejected for volunteer envelopes.
	vol := op
	vol.Operator = false
	if err := vol.Validate(); err == nil {
		t.Fatal("volunteer envelope accepted operator duty caps")
	}
	// Profile changes are not allowed through UI or native update paths.
	changed := op
	changed.Operator = false
	changed.Resources.CPU.DutyPct = 10
	changed.Resources.GPU.DutyPct = 10
	changed.Resources.Network.UpPct = 10
	changed.Resources.Network.DownPct = 10
	changed.Resources.Disk.MaxBytes = 50 << 30
	changed.Resources.UploadBytesMonth = MaxMonthlyUploadBytes
	if _, err := ApplyUIUpdate(op, changed); !errors.Is(err, ErrNativeApprovalRequired) {
		t.Fatalf("UI operator profile change error = %v", err)
	}
	if _, err := ApplyNativeUpdate(op, changed); err == nil {
		t.Fatal("native update changed operator profile")
	}
	// Maintainer DutyBucket accepts the 25% CPU profile but not 100%; a
	// volunteer bucket goes to 100% (the envelope caps it at the share).
	now := time.Unix(1700000000, 0)
	if _, err := NewDutyBucket(DutyLimit{DutyPct: MaxOperatorCPUDutyPct, WindowMs: 1000, BurstMs: 100, Operator: true}, now); err != nil {
		t.Fatalf("operator duty bucket rejected: %v", err)
	}
	if _, err := NewDutyBucket(DutyLimit{DutyPct: 100, WindowMs: 1000, BurstMs: 100, Operator: true}, now); err == nil {
		t.Fatal("operator duty bucket accepted 100%")
	}
	if _, err := NewDutyBucket(DutyLimit{DutyPct: 100, WindowMs: 1000, BurstMs: 100}, now); err != nil {
		t.Fatalf("volunteer duty bucket rejected 100%%: %v", err)
	}
	if _, err := NewDutyBucket(DutyLimit{DutyPct: 100.1, WindowMs: 1000, BurstMs: 100}, now); err == nil {
		t.Fatal("volunteer duty bucket accepted 100.1%")
	}
}

// The donation slider (06 #60): a volunteer's duty and memory follow the
// chosen share, zero donates nothing, and only native approval raises it.
func TestSharePctSetsVolunteerCeilings(t *testing.T) {
	machine := MachineMemory{RAMBytes: 16 << 30, VRAMBytes: 8 << 30}
	e := enabledEnvelope()
	e.Resources.CPU.DutyPct = 100
	e.Resources.GPU.DutyPct = 100
	e.Resources.RAM.MaxBytes = 64 << 30
	e.Resources.GPU.VRAMBytes = 64 << 30
	for _, share := range []float64{0, 10, 50, 100} {
		e.SharePct = share
		if err := e.Validate(); err != nil {
			t.Fatalf("share %g invalid: %v", share, err)
		}
		if got := e.CPUDutyLimit().DutyPct; got != share {
			t.Fatalf("share %g: cpu duty %g", share, got)
		}
		if got := e.GPUDutyLimit().DutyPct; got != share {
			t.Fatalf("share %g: gpu duty %g", share, got)
		}
		if got, want := MemoryCeiling(e, ResourceGPU, machine), uint64(float64(8<<30)*share/100); got != want {
			t.Fatalf("share %g: vram ceiling %d, want %d", share, got, want)
		}
		if got, want := MemoryCeiling(e, ResourceCPU, machine), uint64(float64(16<<30)*share/100); got != want {
			t.Fatalf("share %g: ram ceiling %d, want %d", share, got, want)
		}
	}
	// A lower duty setting or byte limit still wins over the share.
	e.SharePct = 50
	e.Resources.GPU.DutyPct = 20
	e.Resources.GPU.VRAMBytes = 1 << 30
	if got := e.GPUDutyLimit().DutyPct; got != 20 {
		t.Fatalf("gpu duty under share = %g", got)
	}
	if got := MemoryCeiling(e, ResourceGPU, machine); got != 1<<30 {
		t.Fatalf("vram byte limit under share = %d", got)
	}
	// The UI may lower the share but not raise it.
	cur := e
	lower := e
	lower.SharePct = 20
	if _, err := ApplyUIUpdate(cur, lower); err != nil {
		t.Fatalf("UI lower share: %v", err)
	}
	higher := e
	higher.SharePct = 80
	if _, err := ApplyUIUpdate(cur, higher); !errors.Is(err, ErrNativeApprovalRequired) {
		t.Fatalf("UI raise share error = %v", err)
	}
	if out, err := ApplyNativeUpdate(cur, higher); err != nil || out.SharePct != 80 {
		t.Fatalf("native raise share = %+v err=%v", out.SharePct, err)
	}
	// Operator envelopes keep their fixed caps whatever the share says.
	op := e
	op.Operator = true
	op.SharePct = 0
	op.Resources.GPU.Enabled = false
	op.Resources.CPU.DutyPct = MaxOperatorCPUDutyPct
	if got := op.CPUDutyLimit().DutyPct; got != MaxOperatorCPUDutyPct {
		t.Fatalf("operator cpu duty = %g", got)
	}
	if got, want := MemoryCeiling(op, ResourceCPU, machine), uint64(float64(16<<30)*MaxOperatorMemoryPct/100); got > want {
		t.Fatalf("operator ram ceiling %d above %d", got, want)
	}
}

func TestCPUWorkerThreadsFollowsShare(t *testing.T) {
	for _, c := range []struct {
		share, duty float64
		cpus        float64
		want        int
	}{
		{50, 50, 11, 5},
		{50, 50, 32, 16},
		{100, 100, 11, 11},
		{100, 100, 10.5, 10},
		{10, 10, 4, 1},   // under one CPU still runs one thread
		{20, 100, 8, 1},  // the share caps the duty setting
		{100, 25, 16, 4}, // the duty setting caps the share
		{0, 100, 16, 0},  // no share, no CPU worker
		{50, 50, 0, 0},
	} {
		e := enabledEnvelope()
		e.SharePct = c.share
		e.Resources.CPU.DutyPct = c.duty
		if got := e.CPUWorkerThreads(c.cpus); got != c.want {
			t.Errorf("share %v duty %v on %v CPUs: %d threads, want %d", c.share, c.duty, c.cpus, got, c.want)
		}
	}
}
