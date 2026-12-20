package main

import (
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// P4 finding 3: the lease a donor grants on the wire has no renewal message,
// so it must cover the whole generation, not the local governor lease (2 s by
// default, renewed by the executor while it runs). A CPU generation longer
// than the governor lease must still be able to send its output.
func TestSharedGrantExpiresCoversGenerationNotGovernorLease(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.CPU.Enabled = true
	gov, err := governor.New(env, now)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := gov.GrantLease(now)
	if err != nil {
		t.Fatal(err)
	}
	if ttl := lease.ExpiresAt.Sub(now); ttl != 2*time.Second {
		t.Fatalf("precondition: governor lease ttl = %v, want default 2s", ttl)
	}
	expiresMs := sharedGrantExpiresMs()
	if expiresMs == 0 || expiresMs > sharedproto.MaxDeadlineMs {
		t.Fatalf("grant expires_ms = %d out of protocol range", expiresMs)
	}

	const (
		man     = "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		req     = "req-0123456789abcdef"
		session = "session-0123456789abcd"
		hash    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	clock := now
	nowFn := func() time.Time { return clock }
	requester, err := sharedflow.New(sharedflow.Config{Role: sharedflow.RoleRequester, Mode: sharedflow.ModeWhole, Now: nowFn})
	if err != nil {
		t.Fatal(err)
	}
	donor, err := sharedflow.New(sharedflow.Config{Role: sharedflow.RoleDonor, Mode: sharedflow.ModeWhole, Now: nowFn})
	if err != nil {
		t.Fatal(err)
	}
	sampling := sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7}
	msgs := []*sharedproto.Message{
		{Type: sharedproto.TypeGenOffer, Man: man, Req: req, MaxTokens: 32, MaxContext: 1024, DeadlineMs: 1000,
			Session: session, RelayTicket: "relay-ticket-0123456789", Sampling: sampling},
		{Type: sharedproto.TypeGenAccept, Lease: lease.ID, MaxTokens: 32, ContextLen: 1024,
			Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}, DonorCapsClass: "cpu-small",
			ExpiresMs: expiresMs, SamplingEcho: sampling},
		{Type: sharedproto.TypeGenInput, Lease: lease.ID, Tokens: []uint64{1, 2, 3}, TemplateHash: hash},
	}
	for _, msg := range msgs {
		for _, m := range []*sharedflow.Machine{requester, donor} {
			if err := m.Handle(msg); err != nil {
				t.Fatalf("%s: %v", msg.Type, err)
			}
		}
	}
	// Prompt processing plus generation on CPU outlasts the governor lease.
	clock = now.Add(5 * time.Second)
	out := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: lease.ID,
		StepRange: sharedproto.StepRange{From: 0, To: 1}, Tokens: []uint64{10}, Done: true, OutLen: 1}
	for _, m := range []*sharedflow.Machine{donor, requester} {
		if err := m.Handle(out); err != nil {
			t.Fatalf("output after 5s of generation: %v", err)
		}
	}
}

// The steady stream can run up to Fmax beats after the input, so the wire
// lease and the peer's default lease cap must cover it.
func TestSharedGrantExpiresCoversStream(t *testing.T) {
	if got := sharedGrantExpiresMs(); got < 90000 {
		t.Fatalf("grant expires_ms = %d, want >= 90000", got)
	}
	const (
		man     = "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		req     = "req-0123456789abcdef"
		lease   = "lease-0123456789abcdef"
		session = "session-0123456789abcd"
		hash    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := now
	requester, err := sharedflow.New(sharedflow.Config{Role: sharedflow.RoleRequester, Mode: sharedflow.ModeWhole,
		Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	sampling := sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7}
	for _, msg := range []*sharedproto.Message{
		{Type: sharedproto.TypeGenOffer, Man: man, Req: req, MaxTokens: 32, MaxContext: 1024, DeadlineMs: 60000,
			Session: session, RelayTicket: "relay-ticket-0123456789", Sampling: sampling},
		{Type: sharedproto.TypeGenAccept, Lease: lease, MaxTokens: 32, ContextLen: 1024,
			Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}, DonorCapsClass: "cpu-small",
			ExpiresMs: sharedGrantExpiresMs(), SamplingEcho: sampling},
		{Type: sharedproto.TypeGenInput, Lease: lease, Tokens: []uint64{1, 2, 3}, TemplateHash: hash},
	} {
		if err := requester.Handle(msg); err != nil {
			t.Fatalf("%s: %v", msg.Type, err)
		}
	}
	clock = now.Add(85 * time.Second)
	out := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: lease,
		StepRange: sharedproto.StepRange{From: 0, To: 1}, Tokens: []uint64{10}, Done: true, OutLen: 1}
	if err := requester.Handle(out); err != nil {
		t.Fatalf("output 85 s after accept: %v", err)
	}
}
