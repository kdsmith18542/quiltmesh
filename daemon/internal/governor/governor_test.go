package governor

import (
	"errors"
	"testing"
	"time"
)

func TestLeaseManagerExpiryRenewAndFailClosed(t *testing.T) {
	if _, err := NewLeaseManager(0); err == nil {
		t.Fatal("accepted zero lease ttl")
	}
	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	m, err := NewLeaseManager(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if m.TTL() != 2*time.Second {
		t.Fatalf("ttl = %v", m.TTL())
	}
	lease, err := m.Grant(t0)
	if err != nil {
		t.Fatal(err)
	}
	if lease.ID == "" || !lease.GrantedAt.Equal(t0) || !lease.ExpiresAt.Equal(t0.Add(2*time.Second)) {
		t.Fatalf("lease = %+v", lease)
	}
	if err := m.Validate(lease.ID, t0); err != nil {
		t.Fatalf("fresh lease invalid: %v", err)
	}
	if err := m.Validate("", t0); !errors.Is(err, ErrLeaseRequired) {
		t.Fatalf("empty lease error = %v", err)
	}
	if err := m.Validate("lease-unknown", t0); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("unknown lease error = %v", err)
	}
	if err := m.Validate(lease.ID, t0.Add(1999*time.Millisecond)); err != nil {
		t.Fatalf("lease expired early: %v", err)
	}
	if err := m.Validate(lease.ID, t0.Add(2*time.Second)); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expiry boundary error = %v", err)
	}
	// Expired leases were pruned and cannot be renewed.
	if _, err := m.Renew(lease.ID, t0.Add(2*time.Second)); !errors.Is(err, ErrLeaseNotFound) && !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("renew expired error = %v", err)
	}
	if err := m.Validate(lease.ID, t0); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("pruned lease error = %v", err)
	}

	// Renew before expiry extends from renewal time.
	l2, _ := m.Grant(t0)
	renewed, err := m.Renew(l2.ID, t0.Add(time.Second))
	if err != nil || !renewed.ExpiresAt.Equal(t0.Add(3*time.Second)) {
		t.Fatalf("renewed = %+v err=%v", renewed, err)
	}
	if err := m.Validate(l2.ID, t0.Add(2500*time.Millisecond)); err != nil {
		t.Fatalf("renewed lease invalid at 2.5s: %v", err)
	}
	// Shorter TTL cuts existing leases to it, from their last renewal.
	if err := m.SetTTL(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(l2.ID, t0.Add(2*time.Second)); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("shortened lease error = %v", err)
	}
	if err := m.SetTTL(0); err == nil {
		t.Fatal("accepted zero ttl update")
	}

	// Active returns sorted, unexpired leases and prunes expired ones.
	l3, _ := m.Grant(t0)
	_, _ = m.Grant(t0)
	active := m.Active(t0.Add(500 * time.Millisecond))
	if len(active) != 2 || active[0].ID > active[1].ID || (active[0].ID != l3.ID && active[1].ID != l3.ID) {
		t.Fatalf("active = %+v", active)
	}
	if len(m.Active(t0.Add(2*time.Second))) != 0 {
		t.Fatal("active retained expired leases")
	}
	m.Revoke(l3.ID)
	if err := m.Validate(l3.ID, t0); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("revoked lease error = %v", err)
	}
	m.RevokeAll()
	if len(m.Active(t0)) != 0 {
		t.Fatal("revoke all left leases")
	}
}

func admissionSetup(t *testing.T) (*Governor, Envelope, time.Time, Lease, GuardState, AdmissionLimits, AdmissionRequest) {
	t.Helper()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	env := enabledEnvelope()
	gov, err := New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := gov.GrantLease(now)
	if err != nil {
		t.Fatal(err)
	}
	guards := GuardState{
		IdleKnown:  true,
		IdleFor:    10 * time.Minute,
		PowerKnown: true, MeteredKnown: true,
		OnBattery:  false,
		Metered:    false,
		Foreground: false,
	}
	limits := AdmissionLimits{
		MaxContextTokens: 4096,
		MaxBatchTokens:   512,
		MaxOutputTokens:  256,
		MaxFirstQuantum:  100 * time.Millisecond,
	}
	req := AdmissionRequest{
		Resource:             ResourceCPU,
		LeaseID:              lease.ID,
		WeightsBytes:         100 << 20,
		KV:                   KVConfig{Layers: 4, KVHeads: 2, HeadDim: 64, Dtype: "f16"},
		ContextTokens:        1024,
		BatchTokens:          128,
		MaxOutputTokens:      64,
		ActivationPeakBytes:  10 << 20,
		RuntimeOverheadBytes: 20 << 20,
		FirstQuantum:         50 * time.Millisecond,
		WaitDeadline:         2 * time.Second,
	}
	return gov, env, now, lease, guards, limits, req
}

func TestGovernorAdmissionMemoryBoundsAndPolicies(t *testing.T) {
	gov, _, now, _, guards, limits, req := admissionSetup(t)
	decision := gov.Admit(req, limits, guards, now)
	if !decision.Admitted || decision.Queued || decision.Reason != DenyNone {
		t.Fatalf("valid CPU admission = %+v", decision)
	}
	// Peak = 100 MiB weights + 2 MiB KV (4*2*2*64*1024*2) + 10 MiB + 20 MiB.
	if decision.Memory.PeakBytes != 132<<20 || decision.Memory.KVCacheBytes != 2<<20 || decision.Memory.WeightsBytes != 100<<20 {
		t.Fatalf("memory = %+v", decision.Memory)
	}
	if !decision.DutyAt.Equal(now) || decision.Wait != 0 {
		t.Fatalf("duty timing = %+v", decision)
	}
	if ok, reason := gov.NextQuantumAllowed(req.LeaseID, ResourceCPU, guards, now); !ok || reason != DenyNone {
		t.Fatalf("next quantum denied: %v %s", ok, reason)
	}

	// Policy bounds: each excess is declined with a distinct reason.
	overContext := req
	overContext.ContextTokens = limits.MaxContextTokens + 1
	if d := gov.Admit(overContext, limits, guards, now); d.Admitted || d.Reason != DenyContextExceeded {
		t.Fatalf("context excess = %+v", d)
	}
	overBatch := req
	overBatch.BatchTokens = limits.MaxBatchTokens + 1
	if d := gov.Admit(overBatch, limits, guards, now); d.Admitted || d.Reason != DenyBatchExceeded {
		t.Fatalf("batch excess = %+v", d)
	}
	overTokens := req
	overTokens.MaxOutputTokens = limits.MaxOutputTokens + 1
	if d := gov.Admit(overTokens, limits, guards, now); d.Admitted || d.Reason != DenyTokensExceeded {
		t.Fatalf("output tokens excess = %+v", d)
	}
	overQuantum := req
	overQuantum.FirstQuantum = limits.MaxFirstQuantum + time.Millisecond
	if d := gov.Admit(overQuantum, limits, guards, now); d.Admitted || d.Reason != DenyQuantumExceeded {
		t.Fatalf("quantum excess = %+v", d)
	}
	// Clamping protects offer admission paths and yields a valid admitted request.
	clamped, didClamp := ClampAdmissionRequest(overContext, limits)
	if !didClamp || clamped.ContextTokens != limits.MaxContextTokens {
		t.Fatalf("clamp = %+v %v", clamped, didClamp)
	}

	// Invalid requests fail closed.
	invalid := []AdmissionRequest{
		func() AdmissionRequest { r := req; r.ContextTokens = 0; return r }(),
		func() AdmissionRequest { r := req; r.BatchTokens = 0; return r }(),
		func() AdmissionRequest { r := req; r.MaxOutputTokens = 0; return r }(),
		func() AdmissionRequest { r := req; r.FirstQuantum = 0; return r }(),
		func() AdmissionRequest { r := req; r.WaitDeadline = -1; return r }(),
		func() AdmissionRequest { r := req; r.BatchTokens = r.ContextTokens + 1; return r }(),
		func() AdmissionRequest { r := req; r.KV.Dtype = "int4"; return r }(),
		func() AdmissionRequest { r := req; r.WeightsBytes = ^uint64(0); return r }(),
		func() AdmissionRequest { r := req; r.Resource = "tpu"; return r }(),
	}
	for i, r := range invalid {
		if d := gov.Admit(r, limits, guards, now); d.Admitted || d.Reason != DenyInvalidRequest {
			t.Fatalf("invalid %d = %+v", i, d)
		}
	}
	badLimits := limits
	badLimits.MaxFirstQuantum = 0
	if d := gov.Admit(req, badLimits, guards, now); d.Admitted || d.Reason != DenyInvalidRequest {
		t.Fatalf("bad limits = %+v", d)
	}

	// CPU peak memory over RAM cap is declined.
	tooBigRAM := req
	tooBigRAM.WeightsBytes = 2 << 30
	if d := gov.Admit(tooBigRAM, limits, guards, now); d.Admitted || d.Reason != DenyMemoryExceeded || d.Memory.PeakBytes <= 2<<30 {
		t.Fatalf("ram over cap = %+v", d)
	}
	// GPU uses VRAM cap, not RAM cap: 1.5 GiB exceeds default 1 GiB VRAM.
	gpuReq := req
	gpuReq.Resource = ResourceGPU
	gpuReq.WeightsBytes = 1500 << 20
	if d := gov.Admit(gpuReq, limits, guards, now); d.Admitted || d.Reason != DenyMemoryExceeded {
		t.Fatalf("gpu over vram = %+v", d)
	}
	// A GPU request within VRAM is admitted and uses the GPU bucket.
	gpuOK := req
	gpuOK.Resource = ResourceGPU
	if d := gov.Admit(gpuOK, limits, guards, now); !d.Admitted {
		t.Fatalf("gpu within vram = %+v", d)
	}
	if res, err := gov.Debit(ResourceGPU, now, 50*time.Millisecond); err != nil || res.Tokens != 200*time.Millisecond {
		t.Fatalf("gpu debit = %+v err=%v", res, err)
	}
	// CPU bucket remains untouched by GPU debit.
	cpuSnap, err := gov.DutySnapshot(ResourceCPU, now)
	if err != nil || cpuSnap.Tokens != 250*time.Millisecond {
		t.Fatalf("cpu snapshot = %+v err=%v", cpuSnap, err)
	}
	if _, err := gov.Debit("tpu", now, time.Millisecond); err == nil {
		t.Fatal("unknown resource debit accepted")
	}
	if _, err := gov.DutySnapshot("tpu", now); err == nil {
		t.Fatal("unknown resource snapshot accepted")
	}
}

func TestGovernorDutyQueueAndQueueExpiry(t *testing.T) {
	gov, _, now, _, guards, limits, req := admissionSetup(t)
	// Consume the CPU burst; next admission needs ~1s of refill.
	if res, err := gov.Debit(ResourceCPU, now, 250*time.Millisecond); err != nil || res.Tokens != 0 {
		t.Fatalf("debit = %+v err=%v", res, err)
	}
	// WaitDeadline 0 -> decline (cannot fund now).
	noWait := req
	noWait.WaitDeadline = 0
	if d := gov.Admit(noWait, limits, guards, now); d.Admitted || d.Queued || d.Reason != DenyDutyBudget {
		t.Fatalf("no-wait admission = %+v", d)
	}
	// Deadline too short (50ms refill < wait ~500ms for 50ms quantum).
	short := req
	short.WaitDeadline = 50 * time.Millisecond
	if d := gov.Admit(short, limits, guards, now); d.Admitted || d.Queued || d.Reason != DenyDutyBudget {
		t.Fatalf("short-deadline admission = %+v", d)
	}
	// Enough deadline: queued with earliest time = now + 500ms.
	queued := gov.Admit(req, limits, guards, now)
	if queued.Admitted || !queued.Queued || queued.Reason != DenyDutyQueued ||
		!queued.DutyAt.Equal(now.Add(500*time.Millisecond)) || queued.Wait != 500*time.Millisecond {
		t.Fatalf("queued admission = %+v", queued)
	}
	if queued.Memory.PeakBytes != 132<<20 {
		t.Fatalf("queued memory = %+v", queued.Memory)
	}
	// At the queued time the first quantum is fundable and admission succeeds.
	at := now.Add(500 * time.Millisecond)
	if d := gov.Admit(req, limits, guards, at); !d.Admitted {
		t.Fatalf("admission at queued time = %+v", d)
	}
	// Quantum larger than burst can never be funded.
	hugeQuantum := req
	hugeQuantum.FirstQuantum = 300 * time.Millisecond
	hugeLimits := limits
	hugeLimits.MaxFirstQuantum = time.Second
	if d := gov.Admit(hugeQuantum, hugeLimits, guards, now); d.Admitted || d.Queued || d.Reason != DenyDutyBudget {
		t.Fatalf("huge quantum admission = %+v", d)
	}
}

func TestGovernorGuardsResourceTogglesAndPreemption(t *testing.T) {
	gov, _, now, lease, guards, limits, req := admissionSetup(t)
	if ok, reason := gov.NextQuantumAllowed(lease.ID, ResourceCPU, guards, now); !ok || reason != DenyNone {
		t.Fatalf("baseline next quantum = %v %s", ok, reason)
	}
	guardCases := []struct {
		name   string
		mut    func(*GuardState)
		reason DenyReason
	}{
		{"foreground", func(g *GuardState) { g.Foreground = true }, DenyForeground},
		{"on battery", func(g *GuardState) { g.OnBattery = true }, DenyOnBattery},
		{"power unknown", func(g *GuardState) { g.PowerKnown = false }, DenyPowerUnknown},
		{"metered", func(g *GuardState) { g.Metered = true }, DenyMetered},
		{"metered unknown", func(g *GuardState) { g.MeteredKnown = false }, DenyMeteredUnknown},
		{"idle unknown", func(g *GuardState) { g.IdleKnown = false }, DenyIdleUnknown},
		{"idle not met", func(g *GuardState) { g.IdleFor = time.Minute }, DenyIdleNotMet},
	}
	for _, tc := range guardCases {
		t.Run("guard "+tc.name, func(t *testing.T) {
			g := guards
			tc.mut(&g)
			if ok, reason := gov.NextQuantumAllowed(lease.ID, ResourceCPU, g, now); ok || reason != tc.reason {
				t.Fatalf("next quantum = %v %s want false %s", ok, reason, tc.reason)
			}
			if d := gov.Admit(req, limits, g, now); d.Admitted || d.Reason != tc.reason {
				t.Fatalf("admit = %+v", d)
			}
		})
	}

	// Missing/unknown/expired lease fails closed in admission and next-quantum checks.
	noLease := req
	noLease.LeaseID = ""
	if d := gov.Admit(noLease, limits, guards, now); d.Admitted || d.Reason != DenyLeaseRequired {
		t.Fatalf("missing lease = %+v", d)
	}
	unknownLease := req
	unknownLease.LeaseID = "lease-nope"
	if d := gov.Admit(unknownLease, limits, guards, now); d.Admitted || d.Reason != DenyLeaseUnknown {
		t.Fatalf("unknown lease = %+v", d)
	}
	if ok, reason := gov.NextQuantumAllowed(lease.ID, ResourceCPU, guards, now.Add(2*time.Second)); ok || reason != DenyLeaseExpired {
		t.Fatalf("expired lease next quantum = %v %s", ok, reason)
	}
	if _, err := gov.RenewLease(lease.ID, now.Add(2*time.Second)); err == nil {
		t.Fatal("renewed expired lease")
	}
	if _, err := gov.RenewLease("lease-nope", now); err == nil {
		t.Fatal("renewed unknown lease")
	}

	// Use a fresh lease for the remaining checks because the expired one was
	// pruned above.
	lease2, err := gov.GrantLease(now)
	if err != nil {
		t.Fatal(err)
	}
	// Disabling a resource blocks that resource only.
	next := gov.Envelope()
	next.Resources.GPU.Enabled = false
	if _, err := gov.ApplyUIUpdate(next, now); err != nil {
		t.Fatal(err)
	}
	gpuReq := req
	gpuReq.Resource = ResourceGPU
	gpuReq.LeaseID = lease2.ID
	if d := gov.Admit(gpuReq, limits, guards, now); d.Admitted || d.Reason != DenyResourceDisabled {
		t.Fatalf("disabled GPU admit = %+v", d)
	}
	if ok, reason := gov.NextQuantumAllowed(lease2.ID, ResourceGPU, guards, now); ok || reason != DenyResourceDisabled {
		t.Fatalf("disabled GPU next = %v %s", ok, reason)
	}
	if ok, reason := gov.NextQuantumAllowed(lease2.ID, ResourceCPU, guards, now); !ok || reason != DenyNone {
		t.Fatalf("CPU should remain allowed: %v %s", ok, reason)
	}
	req.LeaseID = lease2.ID

	// Disabling RAM blocks CPU work (memory resource disabled).
	noRAM := gov.Envelope()
	noRAM.Resources.RAM.Enabled = false
	if _, err := gov.ApplyUIUpdate(noRAM, now); err != nil {
		t.Fatal(err)
	}
	if d := gov.Admit(req, limits, guards, now); d.Admitted || d.Reason != DenyMemoryResourceDisabled {
		t.Fatalf("RAM disabled admit = %+v", d)
	}

	// Leaving Shared mode revokes leases immediately and blocks work.
	left := gov.Envelope()
	left.SharedMode = false
	left.Resources.CPU.Enabled = true // must normalize off
	out, err := gov.ApplyUIUpdate(left, now)
	if err != nil || out.SharedMode || out.Resources.CPU.Enabled || out.Resources.RAM.Enabled || out.Resources.GPU.Enabled {
		t.Fatalf("leave Shared = %+v err=%v", out, err)
	}
	if leases := gov.Leases(now); len(leases) != 0 {
		t.Fatalf("leases survived Shared off: %+v", leases)
	}
	if _, err := gov.GrantLease(now); !errors.Is(err, ErrSharedModeOff) {
		t.Fatalf("grant lease in Local = %v", err)
	}
	if d := gov.Admit(req, limits, guards, now); d.Admitted || d.Reason != DenySharedModeOff {
		t.Fatalf("admit in Local = %+v", d)
	}
	if ok, reason := gov.NextQuantumAllowed(lease2.ID, ResourceCPU, guards, now); ok || reason != DenySharedModeOff {
		t.Fatalf("next in Local = %v %s", ok, reason)
	}
}

func TestGovernorNativeUpdateAndLeaseTTLReset(t *testing.T) {
	gov, _, now, lease, guards, limits, req := admissionSetup(t)
	// UI can lower CPU cap; bucket reflects it and leases remain valid.
	lower := gov.Envelope()
	lower.Resources.CPU.DutyPct = 5
	out, err := gov.ApplyUIUpdate(lower, now)
	if err != nil || out.Resources.CPU.DutyPct != 5 {
		t.Fatalf("UI lower = %+v err=%v", out, err)
	}
	snap, err := gov.DutySnapshot(ResourceCPU, now)
	if err != nil || snap.DutyPct != 5 || snap.WindowBudget != 500*time.Millisecond {
		t.Fatalf("CPU snapshot after lower = %+v err=%v", snap, err)
	}
	if ok, reason := gov.NextQuantumAllowed(lease.ID, ResourceCPU, guards, now); !ok {
		t.Fatalf("lease invalid after UI lower: %s", reason)
	}
	// UI cannot raise the cap or enable Shared mode from Local.
	raise := out
	raise.Resources.CPU.DutyPct = 10
	if _, err := gov.ApplyUIUpdate(raise, now); !errors.Is(err, ErrNativeApprovalRequired) {
		t.Fatalf("UI raise error = %v", err)
	}
	// Native approval can raise within hard ceilings.
	out, err = gov.ApplyNativeUpdate(raise, now)
	if err != nil || out.Resources.CPU.DutyPct != 10 {
		t.Fatalf("native raise = %+v err=%v", out, err)
	}
	// Lowering lease TTL shortens an existing lease.
	shortTTL := gov.Envelope()
	shortTTL.LeaseMs = 1000
	if _, err := gov.ApplyUIUpdate(shortTTL, now); err != nil {
		t.Fatal(err)
	}
	if ok, reason := gov.NextQuantumAllowed(lease.ID, ResourceCPU, guards, now.Add(1001*time.Millisecond)); ok || reason != DenyLeaseExpired {
		t.Fatalf("shortened TTL lease = %v %s", ok, reason)
	}
	// Fresh lease has the shortened TTL.
	fresh, err := gov.GrantLease(now)
	if err != nil || !fresh.ExpiresAt.Equal(now.Add(time.Second)) {
		t.Fatalf("fresh lease = %+v err=%v", fresh, err)
	}
	// Admit still uses the new cap (tokens were clamped); valid request admitted.
	if d := gov.Admit(reqWithLease(req, fresh.ID), limits, guards, now); !d.Admitted {
		t.Fatalf("admit after native update = %+v", d)
	}
	// Invalid envelope update rejected.
	bad := gov.Envelope()
	bad.Resources.CPU.DutyPct = 101
	if _, err := gov.ApplyNativeUpdate(bad, now); err == nil {
		t.Fatal("accepted over-ceiling native envelope")
	}
	if _, err := gov.ApplyUIUpdate(bad, now); err == nil {
		t.Fatal("accepted invalid UI envelope")
	}
	if _, err := New(bad, now); err == nil {
		t.Fatal("accepted invalid New envelope")
	}
	if _, err := New(DefaultEnvelope(), now); err != nil {
		t.Fatalf("default New failed: %v", err)
	}
}

func reqWithLease(r AdmissionRequest, id string) AdmissionRequest {
	r.LeaseID = id
	return r
}

func TestNetworkGateQuantumBudgetAndSnapshot(t *testing.T) {
	gov, _, now, lease, guards, _, _ := admissionSetup(t)
	// Network work requires Shared mode, Network.Enabled, guards and lease.
	if ok, reason := gov.NetworkWorkAllowed(lease.ID, guards, now); !ok || reason != DenyNone {
		t.Fatalf("network allowed = %v %s", ok, reason)
	}
	if ok, reason := gov.NetworkWorkAllowed("", guards, now); ok || reason != DenyLeaseRequired {
		t.Fatalf("network missing lease = %v %s", ok, reason)
	}
	fg := guards
	fg.Foreground = true
	if ok, reason := gov.NetworkWorkAllowed(lease.ID, fg, now); ok || reason != DenyForeground {
		t.Fatalf("network foreground = %v %s", ok, reason)
	}
	off := gov.Envelope()
	off.Resources.Network.Enabled = false
	if _, err := gov.ApplyUIUpdate(off, now); err != nil {
		t.Fatal(err)
	}
	if ok, reason := gov.NetworkWorkAllowed(lease.ID, guards, now); ok || reason != DenyResourceDisabled {
		t.Fatalf("network disabled = %v %s", ok, reason)
	}

	// CanStartQuantum checks gates + strict duty budget without debiting; Debit
	// afterwards records measured spend and blocks the next quantum.
	if ok, reason := gov.CanStartQuantum(lease.ID, ResourceCPU, guards, now, 50*time.Millisecond); !ok || reason != DenyNone {
		t.Fatalf("quantum start = %v %s", ok, reason)
	}
	if ok, reason := gov.CanStartQuantum(lease.ID, ResourceCPU, guards, now, 0); ok || reason != DenyInvalidRequest {
		t.Fatalf("zero quantum = %v %s", ok, reason)
	}
	if _, err := gov.Debit(ResourceCPU, now, 250*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if ok, reason := gov.CanStartQuantum(lease.ID, ResourceCPU, guards, now, 50*time.Millisecond); ok || reason != DenyDutyBudget {
		t.Fatalf("exhausted quantum = %v %s", ok, reason)
	}
	if ok, reason := gov.CanStartQuantum(lease.ID, ResourceNetwork, guards, now, 1*time.Millisecond); ok || reason != DenyResourceDisabled {
		t.Fatalf("network quantum = %v %s", ok, reason)
	}

	snap := gov.Snapshot(now)
	if !snap.Envelope.SharedMode || snap.ActiveLeases != 1 || snap.CPU.WindowSpent != 250*time.Millisecond ||
		snap.Envelope.Resources.Network.Enabled {
		t.Fatalf("snapshot = %+v", snap)
	}
}

// A share changed in the middle of a reply must not end the reply.
func TestSettingsChangeKeepsARenewedLease(t *testing.T) {
	now := time.Now()
	env := DefaultEnvelope()
	env.SharedMode = true
	env.Resources.CPU.Enabled = true
	g, err := New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	l, err := g.GrantLease(now)
	if err != nil {
		t.Fatal(err)
	}
	ttl := time.Duration(env.LeaseMs) * time.Millisecond
	for range 10 {
		now = now.Add(ttl / 2)
		if _, err := g.RenewLease(l.ID, now); err != nil {
			t.Fatal(err)
		}
	}
	next := g.Envelope()
	next.Resources.CPU.DutyPct /= 2
	if _, err := g.ApplyNativeUpdate(next, now); err != nil {
		t.Fatal(err)
	}
	if _, err := g.RenewLease(l.ID, now.Add(ttl/2)); err != nil {
		t.Fatalf("lease lost to a changed share: %v", err)
	}
}

func TestShorterTTLCutsLeasesFromTheirLastRenewal(t *testing.T) {
	now := time.Now()
	m, err := NewLeaseManager(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	l, err := m.Grant(now)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := m.Renew(l.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := m.SetTTL(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(l.ID, now.Add(900*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(l.ID, now.Add(time.Second)); err == nil {
		t.Fatal("lease outlived the shorter TTL")
	}
}
