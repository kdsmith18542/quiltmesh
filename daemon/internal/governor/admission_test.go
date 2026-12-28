package governor

import (
	"math"
	"testing"
	"time"
)

func TestKVCacheBytesAndPeakMemory(t *testing.T) {
	// layers 2 * (K and V) 2 * kvHeads 4 * headDim 8 * tokens 100 = 12800 elements.
	cfg := KVConfig{Layers: 2, KVHeads: 4, HeadDim: 8, Dtype: "f16"}
	cases := map[string]uint64{
		"f32":  51200,
		"f16":  25600,
		"bf16": 25600,
		"q8_0": 13600, // 12800 * 17/16
		"q4_0": 7200,  // 12800 * 9/16
	}
	for dtype, want := range cases {
		c := cfg
		c.Dtype = dtype
		got, err := KVCacheBytes(c, 100)
		if err != nil || got != want {
			t.Fatalf("%s KV bytes = %d err=%v want %d", dtype, got, err, want)
		}
	}
	if got, err := KVCacheBytes(cfg, 0); err != nil || got != 0 {
		t.Fatalf("zero context KV = %d err=%v", got, err)
	}
	for _, bad := range []KVConfig{
		{Layers: 0, KVHeads: 4, HeadDim: 8, Dtype: "f16"},
		{Layers: 2, KVHeads: 0, HeadDim: 8, Dtype: "f16"},
		{Layers: 2, KVHeads: 4, HeadDim: 0, Dtype: "f16"},
		{Layers: 2, KVHeads: 4, HeadDim: 8, Dtype: "int4"},
	} {
		if _, err := KVCacheBytes(bad, 100); err == nil {
			t.Fatalf("accepted invalid KV config %+v", bad)
		}
	}
	if _, err := KVCacheBytes(KVConfig{Layers: math.MaxUint64, KVHeads: 4, HeadDim: 8, Dtype: "f32"}, 100); err == nil {
		t.Fatal("accepted KV overflow")
	}

	req := AdmissionRequest{
		Resource:             ResourceCPU,
		WeightsBytes:         1_000_000,
		KV:                   cfg,
		ContextTokens:        100,
		BatchTokens:          10,
		MaxOutputTokens:      10,
		ActivationPeakBytes:  2_000_000,
		RuntimeOverheadBytes: 3_000_000,
	}
	est, err := PeakMemory(req)
	if err != nil {
		t.Fatal(err)
	}
	if est.WeightsBytes != 1_000_000 || est.KVCacheBytes != 25600 || est.ActivationBytes != 2_000_000 ||
		est.RuntimeBytes != 3_000_000 || est.PeakBytes != 1_000_000+25600+2_000_000+3_000_000 {
		t.Fatalf("estimate = %+v", est)
	}
	over := req
	over.RuntimeOverheadBytes = math.MaxUint64
	if _, err := PeakMemory(over); err == nil {
		t.Fatal("accepted peak memory overflow")
	}
}

func TestClampAdmissionRequestNeverRaisesBounds(t *testing.T) {
	limits := AdmissionLimits{
		MaxContextTokens: 2048,
		MaxBatchTokens:   256,
		MaxOutputTokens:  128,
		MaxFirstQuantum:  100 * time.Millisecond,
	}
	req := AdmissionRequest{
		ContextTokens:   8192,
		BatchTokens:     1024,
		MaxOutputTokens: 512,
		FirstQuantum:    500 * time.Millisecond,
	}
	out, clamped := ClampAdmissionRequest(req, limits)
	if !clamped || out.ContextTokens != 2048 || out.BatchTokens != 256 || out.MaxOutputTokens != 128 ||
		out.FirstQuantum != 100*time.Millisecond {
		t.Fatalf("clamped = %+v clamped=%v", out, clamped)
	}
	// Batch is also clamped to the (possibly clamped) context.
	out, clamped = ClampAdmissionRequest(AdmissionRequest{ContextTokens: 100, BatchTokens: 200, MaxOutputTokens: 1, FirstQuantum: time.Millisecond}, limits)
	if !clamped || out.ContextTokens != 100 || out.BatchTokens != 100 || out.MaxOutputTokens != 1 {
		t.Fatalf("batch clamp = %+v clamped=%v", out, clamped)
	}
	small := AdmissionRequest{ContextTokens: 512, BatchTokens: 64, MaxOutputTokens: 32, FirstQuantum: 10 * time.Millisecond}
	if out, clamped := ClampAdmissionRequest(small, limits); clamped || out != small {
		t.Fatalf("already-within request clamped: %+v %v", out, clamped)
	}
	if err := (AdmissionLimits{}).Validate(); err == nil {
		t.Fatal("accepted zero admission limits")
	}
}

func TestEvaluateGuardsFailClosed(t *testing.T) {
	env := enabledEnvelope()
	base := GuardState{
		IdleKnown:  true,
		IdleFor:    10 * time.Minute,
		PowerKnown: true, MeteredKnown: true,
		OnBattery: false,
	}
	if ok, reason := EvaluateGuards(env, base); !ok || reason != DenyNone {
		t.Fatalf("baseline guards denied: %v %s", ok, reason)
	}
	cases := []struct {
		name   string
		mut    func(*GuardState)
		reason DenyReason
	}{
		{"idle unknown", func(g *GuardState) { g.IdleKnown = false }, DenyIdleUnknown},
		{"idle too short", func(g *GuardState) { g.IdleFor = 2 * time.Minute }, DenyIdleNotMet},
		{"power unknown", func(g *GuardState) { g.PowerKnown = false }, DenyPowerUnknown},
		{"on battery", func(g *GuardState) { g.OnBattery = true }, DenyOnBattery},
		{"metered", func(g *GuardState) { g.Metered = true }, DenyMetered},
		{"metered unknown", func(g *GuardState) { g.MeteredKnown = false }, DenyMeteredUnknown},
		{"paused", func(g *GuardState) { g.Paused = true }, DenyPaused},
		{"foreground", func(g *GuardState) { g.Foreground = true }, DenyForeground},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := base
			tc.mut(&g)
			if ok, reason := EvaluateGuards(env, g); ok || reason != tc.reason {
				t.Fatalf("guards = %v %s want false %s", ok, reason, tc.reason)
			}
		})
	}
	// Disabling each guard removes only that pause condition.
	noIdle := env
	noIdle.Guards.IdleOnly = false
	g := base
	g.IdleKnown = false
	if ok, reason := EvaluateGuards(noIdle, g); !ok {
		t.Fatalf("idleOnly=false still blocked: %s", reason)
	}
	noBattery := env
	noBattery.Guards.PauseOnBattery = false
	g = base
	g.PowerKnown = false
	g.OnBattery = true
	if ok, reason := EvaluateGuards(noBattery, g); !ok {
		t.Fatalf("pauseOnBattery=false still blocked: %s", reason)
	}
	noMetered := env
	noMetered.Guards.PauseOnMetered = false
	g = base
	g.Metered = true
	if ok, reason := EvaluateGuards(noMetered, g); !ok {
		t.Fatalf("pauseOnMetered=false still blocked: %s", reason)
	}
	g = base
	g.MeteredKnown = false
	if ok, reason := EvaluateGuards(noMetered, g); !ok {
		t.Fatalf("pauseOnMetered=false blocked unknown state: %s", reason)
	}
	noForeground := env
	noForeground.Guards.ForegroundEvict = false
	g = base
	g.Foreground = true
	if ok, reason := EvaluateGuards(noForeground, g); !ok {
		t.Fatalf("foregroundEvict=false still blocked: %s", reason)
	}
	local := env
	local.SharedMode = false
	if ok, reason := EvaluateGuards(local, base); ok || reason != DenySharedModeOff {
		t.Fatalf("Local shared guard = %v %s", ok, reason)
	}
}

// "Always share" lets donated work go on while the PC is in use. The chosen
// share still limits it, and battery power still pauses it.
func TestAlwaysShareWhileInUse(t *testing.T) {
	now := time.Now()
	inUse := GuardState{IdleKnown: true, PowerKnown: true, MeteredKnown: true, Foreground: true}
	idle := GuardState{IdleKnown: true, IdleFor: time.Hour, PowerKnown: true, MeteredKnown: true}
	battery := inUse
	battery.OnBattery = true
	for _, tc := range []struct {
		name     string
		always   bool
		share    float64
		resource ResourceKind
		guards   GuardState
		want     DenyReason
	}{
		{"idle only, network", false, 10, ResourceNetwork, inUse, DenyIdleNotMet},
		{"always, network", true, 50, ResourceNetwork, inUse, DenyNone},
		{"idle only, CPU", false, 50, ResourceCPU, inUse, DenyIdleNotMet},
		{"idle only, CPU when idle", false, 50, ResourceCPU, idle, DenyNone},
		{"always, CPU", true, 50, ResourceCPU, inUse, DenyNone},
		{"always, GPU", true, 50, ResourceGPU, inUse, DenyNone},
		{"always, on battery", true, 10, ResourceNetwork, battery, DenyOnBattery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := DefaultEnvelope()
			env.SharedMode, env.SharePct = true, tc.share
			env.Resources.CPU.Enabled, env.Resources.GPU.Enabled = true, true
			env.Resources.RAM.Enabled, env.Resources.Network.Enabled = true, true
			env.Guards.IdleOnly, env.Guards.ForegroundEvict = !tc.always, !tc.always
			g, err := New(env, now)
			if err != nil {
				t.Fatal(err)
			}
			lease, err := g.GrantLease(now)
			if err != nil {
				t.Fatal(err)
			}
			ok, reason := g.NextQuantumAllowed(lease.ID, tc.resource, tc.guards, now)
			if ok != (tc.want == DenyNone) || reason != tc.want {
				t.Fatalf("allowed = %v %q, want %q", ok, reason, tc.want)
			}
		})
	}
}
