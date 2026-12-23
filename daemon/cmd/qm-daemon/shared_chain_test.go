package main

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func testChainPlan() *sharedDonorPlan {
	return &sharedDonorPlan{
		Mode: "chain", ModelID: "m", Resource: governor.ResourceCPU,
		MaxContextTokens: 2048, MaxBatchTokens: 64, MaxOutputTokens: 128,
		WeightsBytes: 100, KV: governor.KVConfig{Layers: 16, KVHeads: 8, HeadDim: 64, Dtype: "f16"},
		Chain: &chainPlan{TotalWeights: 1600},
	}
}

// Admission counts the offered layers, not the whole model.
func TestChainRequestScalesToTheOfferedRange(t *testing.T) {
	offer := &sharedproto.Message{LayerStart: 4, LayerEnd: 12, ContextLen: 512, MaxSteps: 16}
	req, code := testChainPlan().chainRequest("lease-1", offer)
	if code != "" {
		t.Fatal(code)
	}
	if req.WeightsBytes != 800 || req.KV.Layers != 8 || req.ContextTokens != 512 || req.MaxOutputTokens != 16 ||
		req.BatchTokens != 64 || req.LeaseID != "lease-1" {
		t.Fatalf("%+v", req)
	}
}

func TestChainRequestRefusesWhatTheDonorDidNotOffer(t *testing.T) {
	good := sharedproto.Message{LayerStart: 0, LayerEnd: 8, ContextLen: 512, MaxSteps: 16}
	for name, c := range map[string]struct {
		change func(*sharedproto.Message)
		code   sharedproto.ErrorCode
	}{
		"long context":    {func(m *sharedproto.Message) { m.ContextLen = 4096 }, sharedproto.ErrCodeContextExceeded},
		"long reply":      {func(m *sharedproto.Message) { m.MaxSteps = 129 }, sharedproto.ErrCodeCap},
		"no reply":        {func(m *sharedproto.Message) { m.MaxSteps = 0 }, sharedproto.ErrCodeCap},
		"past the model":  {func(m *sharedproto.Message) { m.LayerEnd = 17 }, sharedproto.ErrCodeUnsupportedOp},
		"the whole model": {func(m *sharedproto.Message) { m.LayerEnd = 16 }, sharedproto.ErrCodeCap},
	} {
		offer := good
		c.change(&offer)
		if _, code := testChainPlan().chainRequest("lease-1", &offer); code != c.code {
			t.Errorf("%s: code %q, want %q", name, code, c.code)
		}
	}
}

func TestChainDonorNeedsNoMaintainerRole(t *testing.T) {
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.CPU.Enabled, env.Resources.RAM.Enabled = true, true
	env.Resources.RAM.MaxBytes = 1 << 34
	env.SharePct = 50
	plan := testChainPlan()
	plan.ActivationPeakBytes, plan.RuntimeOverheadBytes = 1<<20, 1<<20
	if _, ok := sharedDonorMemoryAllowance(env, plan.Resource); !ok {
		t.Skip("machine memory is unmeasured")
	}
	if !sharedDonorPlanAllowed(env, plan) {
		t.Fatal("a slice donor was refused like a whole-model donor")
	}
}

type staleGovernor struct {
	governor.Controller
	reports, stale atomic.Int32
}

func (g *staleGovernor) ReportGuards(governor.GuardState) error {
	g.reports.Add(1)
	return nil
}

func (g *staleGovernor) RenewLease(string, time.Time) (governor.Lease, error) {
	if g.reports.Swap(0) == 0 {
		g.stale.Add(1)
	}
	return governor.Lease{}, nil
}

func (g *staleGovernor) RevokeLease(string) {}

// The watchdog refuses to renew a lease once the guard reports go stale.
func TestChainLeaseReportsGuardsBeforeRenewing(t *testing.T) {
	gov := &staleGovernor{}
	lease := &chainLease{gov: gov, cancel: func() {}, guards: func() governor.GuardState { return governor.GuardState{} }}
	lease.hold("lease-1", governor.ResourceGPU)
	time.Sleep(time.Second)
	lease.release()
	if gov.stale.Load() != 0 {
		t.Fatalf("%d renewals without a fresh guard report", gov.stale.Load())
	}
}

func TestChainRequestRefusesLayersOutsideTheHeldRange(t *testing.T) {
	plan := testChainPlan()
	plan.Chain.HeldStart, plan.Chain.HeldEnd = 4, 12
	for _, c := range []struct {
		start, end uint64
		code       sharedproto.ErrorCode
	}{
		{4, 12, ""},
		{4, 8, ""},
		{2, 6, sharedproto.ErrCodeUnsupportedOp},
		{8, 16, sharedproto.ErrCodeUnsupportedOp},
	} {
		offer := &sharedproto.Message{LayerStart: c.start, LayerEnd: c.end, ContextLen: 512, MaxSteps: 16}
		if _, code := plan.chainRequest("lease-1", offer); code != c.code {
			t.Errorf("layers %d..%d: code %q, want %q", c.start, c.end, code, c.code)
		}
	}
}

// A share per layer undercounts the first and last stages, so any offer inside
// the held range is admitted for the whole range's tensors.
func TestChainRequestUsesRangeWeights(t *testing.T) {
	plan := testChainPlan()
	plan.Chain.HeldStart, plan.Chain.HeldEnd, plan.Chain.RangeWeights = 4, 12, 1000
	for _, end := range []uint64{12, 8} {
		offer := &sharedproto.Message{LayerStart: 4, LayerEnd: end, ContextLen: 512, MaxSteps: 16}
		req, code := plan.chainRequest("lease-1", offer)
		if code != "" || req.WeightsBytes != 1000 || req.KV.Layers != end-4 {
			t.Errorf("layers 4..%d: code %q, request %+v", end, code, req)
		}
	}
}
