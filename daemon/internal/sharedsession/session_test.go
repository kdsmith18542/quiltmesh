package sharedsession

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	sMan     = "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sReq     = "req-0123456789abcdef"
	sLease   = "lease-0123456789abcdef"
	sSession = "session-0123456789abcd"
	sTicket  = "relay-ticket-0123456789"
	sHash    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type pair struct {
	req, donor *Session
	now        *time.Time
}

func newPair(t *testing.T, mode sharedflow.Mode) pair {
	t.Helper()
	nowTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return nowTime }
	rk, err := relaywire.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	dk, err := relaywire.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	ri, err := relaywire.NewIntroduce(sSession, sTicket, rk, nowTime)
	if err != nil {
		t.Fatal(err)
	}
	di, err := relaywire.NewIntroduce(sSession, sTicket, dk, nowTime)
	if err != nil {
		t.Fatal(err)
	}
	path := relaywire.Path{RelayURL: "https://relay.example:443", RelayTicket: sTicket}
	rt, err := relaywire.Establish(relaywire.EstablishConfig{
		Role: relaywire.RoleRequester, OwnKey: rk, OwnIntroduce: ri, PeerIntroduce: di,
		Path: path, Now: clock, TTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	dt, err := relaywire.Establish(relaywire.EstablishConfig{
		Role: relaywire.RoleDonor, OwnKey: dk, OwnIntroduce: di, PeerIntroduce: ri,
		Path: path, Now: clock, TTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	rm, _ := sharedflow.New(sharedflow.Config{Role: sharedflow.RoleRequester, Mode: mode, Now: clock})
	dm, _ := sharedflow.New(sharedflow.Config{Role: sharedflow.RoleDonor, Mode: mode, Now: clock})
	req, err := New(Config{Role: sharedflow.RoleRequester, Mode: mode, Machine: rm, Transport: rt, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	donor, err := New(Config{Role: sharedflow.RoleDonor, Mode: mode, Machine: dm, Transport: dt, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	return pair{req: req, donor: donor, now: &nowTime}
}

func exchange(t *testing.T, from, to *Session, msg *sharedproto.Message) *sharedproto.Message {
	t.Helper()
	frame, err := from.Send(msg)
	if err != nil {
		t.Fatalf("send %s: %v", msg.Type, err)
	}
	got, err := to.Receive(frame)
	if err != nil {
		t.Fatalf("receive %s: %v", msg.Type, err)
	}
	if got.Type != msg.Type {
		t.Fatalf("received type %s, want %s", got.Type, msg.Type)
	}
	return got
}

func TestP4P5EncryptedWholeSessionFlowAndCanaryPrivacy(t *testing.T) {
	p := newPair(t, sharedflow.ModeWhole)
	offer := &sharedproto.Message{Type: sharedproto.TypeGenOffer, Man: sMan, Req: sReq, MaxTokens: 32, MaxContext: 1024,
		DeadlineMs: 1000, Session: sSession, RelayTicket: sTicket,
		Sampling: sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7}}
	exchange(t, p.req, p.donor, offer)
	accept := &sharedproto.Message{Type: sharedproto.TypeGenAccept, Lease: sLease, MaxTokens: 32, ContextLen: 1024,
		Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}, DonorCapsClass: "cpu-small",
		ExpiresMs: 2000, SamplingEcho: offer.Sampling}
	exchange(t, p.donor, p.req, accept)
	const canaryToken = uint64(0xC0FFEE)
	input := &sharedproto.Message{Type: sharedproto.TypeGenInput, Lease: sLease, Tokens: []uint64{1, canaryToken}, TemplateHash: sHash}
	frameIn, err := p.req.Send(input)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(frameIn, []byte("c0ffee")) || bytes.Contains(frameIn, []byte{0xC0, 0xFF, 0xEE}) {
		t.Fatal("encrypted input frame leaked token canary")
	}
	if _, err := p.donor.Receive(frameIn); err != nil {
		t.Fatal(err)
	}
	out0 := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: sLease, StepRange: sharedproto.StepRange{From: 0, To: 2}, Tokens: []uint64{10, 11}}
	exchange(t, p.donor, p.req, out0)
	outDone := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: sLease, StepRange: sharedproto.StepRange{From: 2, To: 3}, Tokens: []uint64{12}, Done: true, OutLen: 3}
	exchange(t, p.donor, p.req, outDone)
	if p.req.State().Phase != sharedflow.PhaseCompleted || p.donor.State().Phase != sharedflow.PhaseCompleted {
		t.Fatalf("states = %+v / %+v", p.req.State(), p.donor.State())
	}
	// Replay/tamper/wrong-kind fail closed through the composed session.
	if _, err := p.donor.Receive(frameIn); !errors.Is(err, relaywire.ErrSequence) {
		t.Fatalf("replayed frame error = %v", err)
	}
	tampered := append([]byte(nil), frameIn...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := p.donor.Receive(tampered); err == nil {
		t.Fatal("accepted tampered composed frame")
	}
}

func TestP4P5EncryptedPipelineSessionFlow(t *testing.T) {
	p := newPair(t, sharedflow.ModePipeline)
	offer := &sharedproto.Message{Type: sharedproto.TypeStageOffer, Man: sMan, Stage: "layer-0", Req: sReq,
		MaxSteps: 4, DeadlineMs: 1000, InputSpecDigest: sHash, OutputSpecDigest: sHash,
		ContextLen: 64, Batch: 2, Session: sSession, RelayTicket: sTicket}
	exchange(t, p.req, p.donor, offer)
	spec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{2}}
	data := []byte{7, 8}
	hash := sharedproto.HashBytes(data)
	accept := &sharedproto.Message{Type: sharedproto.TypeStageAccept, Lease: sLease, Stage: "layer-0", MaxBatch: 2,
		DeadlineMs: 1000, Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250},
		Tensor: spec, ExpiresMs: 2000}
	exchange(t, p.donor, p.req, accept)
	in := &sharedproto.Message{Type: sharedproto.TypeStageInput, Lease: sLease, Step: 0, Tensor: spec, Data: data, SHA256: hash}
	exchange(t, p.req, p.donor, in)
	out := &sharedproto.Message{Type: sharedproto.TypeStageOutput, Lease: sLease, Step: 0, Tensor: spec, Data: data, SHA256: hash, Done: true}
	exchange(t, p.donor, p.req, out)
	if p.req.State().Phase != sharedflow.PhaseCompleted || p.donor.State().Phase != sharedflow.PhaseCompleted {
		t.Fatalf("pipeline states = %+v / %+v", p.req.State(), p.donor.State())
	}
	// Direct-path relay configuration is refused before session creation.
	now := p.now.UTC()
	rk, _ := relaywire.GenerateKey()
	dk, _ := relaywire.GenerateKey()
	ri, _ := relaywire.NewIntroduce(sSession, sTicket, rk, now)
	di, _ := relaywire.NewIntroduce(sSession, sTicket, dk, now)
	if _, err := relaywire.Establish(relaywire.EstablishConfig{
		Role: relaywire.RoleRequester, OwnKey: rk, OwnIntroduce: ri, PeerIntroduce: di,
		Path: relaywire.Path{RelayURL: "https://relay.example", RelayTicket: sTicket, Direct: true}, TTL: time.Hour,
	}); !errors.Is(err, relaywire.ErrDirectForbidden) {
		t.Fatalf("direct path error = %v", err)
	}
	if _, err := New(Config{}); err == nil {
		t.Fatal("empty session config accepted")
	}
	// Metadata-only state does not retain token values.
	snap := strings.ToLower(p.req.State().Manifest + p.req.State().Lease)
	if strings.Contains(snap, "qm-") {
		t.Fatal("unexpected content in session state")
	}
}

func TestSendPadsToMessageFloor(t *testing.T) {
	p := newPair(t, sharedflow.ModeWhole)
	exchange(t, p.req, p.donor, &sharedproto.Message{Type: sharedproto.TypeGenOffer, Man: sMan, Req: sReq, MaxTokens: 32,
		MaxContext: 1024, DeadlineMs: 1000, Session: sSession, RelayTicket: sTicket})
	exchange(t, p.donor, p.req, &sharedproto.Message{Type: sharedproto.TypeGenAccept, Lease: sLease, MaxTokens: 32,
		ContextLen: 1024, Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}, DonorCapsClass: "cpu-small",
		ExpiresMs: 2000})
	exchange(t, p.req, p.donor, &sharedproto.Message{Type: sharedproto.TypeGenInput, Lease: sLease, Tokens: []uint64{1}, TemplateHash: sHash})
	plain, err := p.donor.Send(&sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: sLease,
		StepRange: sharedproto.StepRange{From: 0, To: 1}, Tokens: []uint64{0}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.req.Receive(plain); err != nil {
		t.Fatal(err)
	}
	floored, err := p.donor.Send(&sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: sLease,
		StepRange: sharedproto.StepRange{From: 1, To: 2}, Tokens: []uint64{0}, PadTo: 2000})
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) >= 1024 || len(floored) <= 2000 {
		t.Fatalf("frame sizes: plain %d (want < 1024), floored %d (want > 2000)", len(plain), len(floored))
	}
	got, err := p.req.Receive(floored)
	if err != nil || got.PadTo != 0 || len(got.Tokens) != 1 {
		t.Fatalf("receive floored = %+v, %v", got, err)
	}
}
