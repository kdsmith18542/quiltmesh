package sharedflow

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	fMan     = "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fReq     = "req-0123456789abcdef"
	fLease   = "lease-0123456789abcdef"
	fLease2  = "lease-fedcba9876543210"
	fSession = "session-0123456789abcd"
	fStage   = "layer-0"
	fHash    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func tensorData() (sharedproto.TensorSpec, []byte, string) {
	spec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{2}}
	data := []byte{7, 8}
	return spec, data, sharedproto.HashBytes(data)
}

func TestWholeModelStateMachineAndIllegalTransitions(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	req, err := New(Config{Role: RoleRequester, Mode: ModeWhole, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	donor, err := New(Config{Role: RoleDonor, Mode: ModeWhole, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	sampling := sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7}
	offer := &sharedproto.Message{Type: sharedproto.TypeGenOffer, Man: fMan, Req: fReq, MaxTokens: 32, MaxContext: 1024,
		DeadlineMs: 1000, Session: fSession, RelayTicket: "relay-ticket-0123456789", Sampling: sampling}
	if err := req.Handle(offer); err != nil {
		t.Fatal(err)
	}
	if err := donor.Handle(offer); err != nil {
		t.Fatal(err)
	}
	if req.State().Phase != PhaseOffered || donor.State().Phase != PhaseOffered {
		t.Fatalf("offer states = %+v / %+v", req.State(), donor.State())
	}
	// Sending an offer is wrong direction for donor; wrong mode message rejected.
	if err := donor.Handle(offer); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("donor second offer error = %v", err)
	}
	stageMsg := &sharedproto.Message{Type: sharedproto.TypeStageOffer, Man: fMan, Stage: fStage, Req: fReq,
		MaxSteps: 4, DeadlineMs: 1000, InputSpecDigest: fHash, OutputSpecDigest: fHash,
		ContextLen: 16, Batch: 1, Session: fSession, RelayTicket: "relay-ticket-0123456789"}
	if err := req.Handle(stageMsg); !errors.Is(err, ErrWrongMode) {
		t.Fatalf("whole-mode stage offer error = %v", err)
	}

	accept := &sharedproto.Message{Type: sharedproto.TypeGenAccept, Lease: fLease, MaxTokens: 32, ContextLen: 1024,
		Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}, DonorCapsClass: "cpu-small",
		ExpiresMs: 2000, SamplingEcho: sampling}
	if err := donor.Handle(accept); err != nil {
		t.Fatal(err)
	}
	if err := req.Handle(accept); err != nil {
		t.Fatal(err)
	}
	if err := req.Handle(accept); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("duplicate accept error = %v", err)
	}
	input := &sharedproto.Message{Type: sharedproto.TypeGenInput, Lease: fLease, Tokens: []uint64{1, 2, 3}, TemplateHash: fHash}
	if err := req.Handle(input); err != nil {
		t.Fatal(err)
	}
	if err := donor.Handle(input); err != nil {
		t.Fatal(err)
	}
	// Lease mismatch and step gap fail closed.
	badLease := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: fLease2, StepRange: sharedproto.StepRange{From: 0, To: 1},
		Tokens: []uint64{10}}
	if err := donor.Handle(badLease); !errors.Is(err, ErrLeaseMismatch) {
		t.Fatalf("lease mismatch error = %v", err)
	}
	if err := req.Handle(badLease); !errors.Is(err, ErrLeaseMismatch) {
		t.Fatalf("requester lease mismatch error = %v", err)
	}
	out0 := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: fLease, StepRange: sharedproto.StepRange{From: 0, To: 2},
		Tokens: []uint64{0xCAFEBABE, 12}}
	if err := donor.Handle(out0); err != nil {
		t.Fatal(err)
	}
	if err := req.Handle(out0); err != nil {
		t.Fatal(err)
	}
	dup := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: fLease, StepRange: sharedproto.StepRange{From: 0, To: 1},
		Tokens: []uint64{13}}
	if err := donor.Handle(dup); !errors.Is(err, ErrStepGap) {
		t.Fatalf("duplicate step error = %v", err)
	}
	if err := req.Handle(dup); !errors.Is(err, ErrStepGap) {
		t.Fatalf("requester duplicate step error = %v", err)
	}
	out1 := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: fLease, StepRange: sharedproto.StepRange{From: 2, To: 3},
		Tokens: []uint64{14}, Done: true, OutLen: 3}
	if err := donor.Handle(out1); err != nil {
		t.Fatal(err)
	}
	if err := req.Handle(out1); err != nil {
		t.Fatal(err)
	}
	if req.State().Phase != PhaseCompleted || donor.State().Phase != PhaseCompleted || req.State().OutputTokens != 3 {
		t.Fatalf("final states = %+v / %+v", req.State(), donor.State())
	}
	// Signed receipt proposals may be exchanged only after completion (two
	// messages per party: outgoing proposal/receipt and incoming response).
	if err := req.Handle(&sharedproto.Message{Type: sharedproto.TypeReceipt, Data: []byte{1}}); err != nil {
		t.Fatalf("requester receipt: %v", err)
	}
	if err := req.Handle(&sharedproto.Message{Type: sharedproto.TypeReceipt, Data: []byte{2}}); err != nil {
		t.Fatalf("requester countersigned receipt: %v", err)
	}
	if err := req.Handle(&sharedproto.Message{Type: sharedproto.TypeReceipt, Data: []byte{3}}); !errors.Is(err, ErrAlreadyTerminal) {
		t.Fatalf("extra receipt message error = %v", err)
	}
	if err := donor.Handle(&sharedproto.Message{Type: sharedproto.TypeReceipt, Data: []byte{1}}); err != nil {
		t.Fatalf("donor receipt: %v", err)
	}
	if err := donor.Handle(&sharedproto.Message{Type: sharedproto.TypeReceipt, Data: []byte{2}}); err != nil {
		t.Fatalf("donor countersigned receipt: %v", err)
	}
	// Metadata-only snapshot must not retain output token values.
	snap := fmt.Sprintf("%+v", req.State())
	if strings.Contains(snap, "3405691582") || strings.Contains(strings.ToLower(snap), "cafebabe") {
		t.Fatalf("snapshot leaked token value: %s", snap)
	}
	if err := req.Handle(out1); !errors.Is(err, ErrAlreadyTerminal) {
		t.Fatalf("terminal transition error = %v", err)
	}

	// Cancel is terminal and ignores subsequent output.
	r2, _ := New(Config{Role: RoleRequester, Mode: ModeWhole, Now: clock})
	d2, _ := New(Config{Role: RoleDonor, Mode: ModeWhole, Now: clock})
	_ = r2.Handle(offer)
	_ = d2.Handle(offer)
	_ = d2.Handle(accept)
	_ = r2.Handle(accept)
	cancel := &sharedproto.Message{Type: sharedproto.TypeGenCancel, Lease: fLease, Reason: "user_cancel"}
	if err := r2.Handle(cancel); err != nil {
		t.Fatal(err)
	}
	if err := d2.Handle(cancel); err != nil {
		t.Fatal(err)
	}
	late := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: fLease, StepRange: sharedproto.StepRange{From: 0, To: 1}, Tokens: []uint64{1}}
	if err := r2.Handle(late); !errors.Is(err, ErrCancelled) {
		t.Fatalf("requester output after cancel = %v", err)
	}
	// Lease expiry fails closed.
	r3, _ := New(Config{Role: RoleRequester, Mode: ModeWhole, Now: clock})
	d3, _ := New(Config{Role: RoleDonor, Mode: ModeWhole, Now: clock})
	_ = r3.Handle(offer)
	_ = d3.Handle(offer)
	_ = d3.Handle(accept)
	_ = r3.Handle(accept)
	in3 := &sharedproto.Message{Type: sharedproto.TypeGenInput, Lease: fLease, Tokens: []uint64{1}, TemplateHash: fHash}
	_ = r3.Handle(in3)
	_ = d3.Handle(in3)
	now = now.Add(3 * time.Second)
	if err := r3.Handle(late); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expired lease error = %v", err)
	}
}

func TestStagePipelineChunksAndQueue(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	req, _ := New(Config{Role: RoleRequester, Mode: ModePipeline, Now: clock})
	donor, _ := New(Config{Role: RoleDonor, Mode: ModePipeline, Now: clock})
	offer := &sharedproto.Message{Type: sharedproto.TypeStageOffer, Man: fMan, Stage: fStage, Req: fReq,
		MaxSteps: 8, DeadlineMs: 1000, InputSpecDigest: fHash, OutputSpecDigest: fHash,
		ContextLen: 64, Batch: 2, Session: fSession, RelayTicket: "relay-ticket-0123456789"}
	if err := req.Handle(offer); err != nil {
		t.Fatal(err)
	}
	if err := donor.Handle(offer); err != nil {
		t.Fatal(err)
	}
	spec, data, hash := tensorData()
	accept := &sharedproto.Message{Type: sharedproto.TypeStageAccept, Lease: fLease, Stage: fStage, MaxBatch: 2,
		DeadlineMs: 1000, Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250},
		Tensor: spec, ExpiresMs: 2000}
	if err := donor.Handle(accept); err != nil {
		t.Fatal(err)
	}
	if err := req.Handle(accept); err != nil {
		t.Fatal(err)
	}
	in0 := &sharedproto.Message{Type: sharedproto.TypeStageInputChunk, Lease: fLease, Step: 0, Tensor: spec, Data: data,
		SHA256: hash, ChunkIndex: 0, Final: true}
	if err := req.Handle(in0); err != nil {
		t.Fatal(err)
	}
	if err := donor.Handle(in0); err != nil {
		t.Fatal(err)
	}
	outChunk := &sharedproto.Message{Type: sharedproto.TypeStageOutputChunk, Lease: fLease, Step: 0, Tensor: spec,
		Data: data, SHA256: hash, ChunkIndex: 0, Final: true}
	if err := donor.Handle(outChunk); err != nil {
		t.Fatal(err)
	}
	if err := req.Handle(outChunk); err != nil {
		t.Fatal(err)
	}
	badChunk := *outChunk
	badChunk.ChunkIndex = 0
	badChunk.Done = true
	badChunk.Final = false
	if err := donor.Handle(&badChunk); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("done before final chunk = %v", err)
	}
	// Gap in stage output step is rejected.
	badStep := *outChunk
	badStep.Step = 5
	badStep.ChunkIndex = 0
	badStep.Final = true
	if err := donor.Handle(&badStep); !errors.Is(err, ErrStepGap) {
		t.Fatalf("stage step gap = %v", err)
	}
	outDone := &sharedproto.Message{Type: sharedproto.TypeStageOutput, Lease: fLease, Step: 1, Tensor: spec, Data: data, SHA256: hash, Done: true}
	if err := donor.Handle(outDone); err != nil {
		t.Fatal(err)
	}
	if err := req.Handle(outDone); err != nil {
		t.Fatal(err)
	}
	if req.State().Phase != PhaseCompleted {
		t.Fatalf("stage completed phase = %+v", req.State())
	}

	// Queue state transitions and fixed metadata fields.
	qReq, _ := New(Config{Role: RoleRequester, Mode: ModeWhole, Now: clock})
	qDonor, _ := New(Config{Role: RoleDonor, Mode: ModeWhole, Now: clock})
	join := &sharedproto.Message{Type: sharedproto.TypeQueueJoin, Man: fMan, Req: fReq, DeadlineMs: 1000,
		MaxTokens: 10, Session: fSession}
	if err := qReq.Handle(join); err != nil {
		t.Fatal(err)
	}
	if err := qDonor.Handle(join); err != nil {
		t.Fatal(err)
	}
	pos := &sharedproto.Message{Type: sharedproto.TypeQueuePos, Req: fReq, Position: 3, ETAMs: 5000, ExpiresMs: 60000}
	if err := qDonor.Handle(pos); err != nil {
		t.Fatal(err)
	}
	if err := qReq.Handle(pos); err != nil {
		t.Fatal(err)
	}
	if qReq.State().QueuePosition != 3 || qReq.State().QueueETAMs != 5000 {
		t.Fatalf("queue state = %+v", qReq.State())
	}
	leave := &sharedproto.Message{Type: sharedproto.TypeQueueLeave, Req: fReq}
	if err := qReq.Handle(leave); err != nil {
		t.Fatal(err)
	}
	if err := qDonor.Handle(leave); err != nil {
		t.Fatal(err)
	}
	if qReq.State().Phase != PhaseIdle || qDonor.State().Phase != PhaseIdle {
		t.Fatalf("queue leave states = %+v / %+v", qReq.State(), qDonor.State())
	}
}

func TestP5PaddingAndFixedCadenceBatches(t *testing.T) {
	for _, tc := range []struct {
		n, want uint64
	}{{1, 16}, {16, 16}, {17, 32}, {100, 128}, {65536, 65536}} {
		got, err := PadPromptTokens(tc.n)
		if err != nil || got != tc.want {
			t.Fatalf("pad prompt %d = %d err=%v want %d", tc.n, got, err, tc.want)
		}
	}
	if _, err := PadPromptTokens(131073); !errors.Is(err, ErrPadOverflow) {
		t.Fatalf("overflow error = %v", err)
	}
	if _, err := PadOutputTokens(0); !errors.Is(err, ErrPadInvalid) {
		t.Fatalf("zero pad error = %v", err)
	}
	for _, tc := range []struct {
		n, want uint64
	}{{1, 256}, {256, 256}, {257, 1024}, {1000, 1024}, {16385, 32768}, {32769, 65536}, {1048576, 1048576}} {
		got, err := PadWireBytes(tc.n)
		if err != nil || got != tc.want {
			t.Fatalf("pad wire %d = %d err=%v want %d", tc.n, got, err, tc.want)
		}
	}
	if _, err := PadWireBytes(1048577); !errors.Is(err, ErrPadOverflow) {
		t.Fatalf("wire overflow error = %v", err)
	}
	padded, err := PadTokenPayload([]uint64{9, 8, 7})
	if err != nil || len(padded) != 4 || padded[0] != 9 || padded[1] != 8 || padded[2] != 7 || padded[3] != 0 {
		t.Fatalf("padded tokens = %v err=%v", padded, err)
	}
	batches, err := SplitTokenBatches([]uint64{1, 2, 3, 4, 5}, 2)
	if err != nil || len(batches) != 3 || len(batches[0]) != 2 || len(batches[2]) != 1 {
		t.Fatalf("batches = %v err=%v", batches, err)
	}
	if _, err := SplitTokenBatches(nil, 2); !errors.Is(err, ErrBatchInvalid) {
		t.Fatalf("empty batch error = %v", err)
	}
	start := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	times, err := CadenceTimes(start, 3, DefaultBatchCadence)
	if err != nil || len(times) != 3 || !times[1].Equal(start.Add(DefaultBatchCadence)) || !times[2].Equal(start.Add(2*DefaultBatchCadence)) {
		t.Fatalf("cadence = %v err=%v", times, err)
	}
	if _, err := CadenceTimes(time.Time{}, 1, DefaultBatchCadence); !errors.Is(err, ErrCadence) {
		t.Fatalf("zero start error = %v", err)
	}
	if _, _, err := SenderBatches([]uint64{1, 2, 3}, start, 2, DefaultBatchCadence); err != nil {
		t.Fatalf("sender batches: %v", err)
	}
}

func TestMachineAcceptsFillerOutput(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	sampling := sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7}
	setup := []*sharedproto.Message{
		{Type: sharedproto.TypeGenOffer, Man: fMan, Req: fReq, MaxTokens: 32, MaxContext: 1024,
			DeadlineMs: 1000, Session: fSession, RelayTicket: "relay-ticket-0123456789", Sampling: sampling},
		{Type: sharedproto.TypeGenAccept, Lease: fLease, MaxTokens: 32, ContextLen: 1024,
			Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}, DonorCapsClass: "cpu-small",
			ExpiresMs: 2000, SamplingEcho: sampling},
		{Type: sharedproto.TypeGenInput, Lease: fLease, Tokens: []uint64{1, 2, 3}, TemplateHash: fHash},
	}
	out := func(from, to uint64, done bool, toks ...uint64) *sharedproto.Message {
		m := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: fLease,
			StepRange: sharedproto.StepRange{From: from, To: to}, Tokens: toks, Done: done}
		if done {
			m.OutLen = to
		}
		return m
	}
	for _, role := range []Role{RoleRequester, RoleDonor} {
		m, err := New(Config{Role: role, Mode: ModeWhole, Now: clock})
		if err != nil {
			t.Fatal(err)
		}
		for _, msg := range setup {
			if err := m.Handle(msg); err != nil {
				t.Fatalf("%v %s: %v", role, msg.Type, err)
			}
		}
		if err := m.Handle(out(2, 2, false, 0, 0, 0, 0, 0, 0, 0, 0)); !errors.Is(err, ErrStepGap) {
			t.Fatalf("%v filler at wrong step: %v", role, err)
		}
		for _, msg := range []*sharedproto.Message{
			out(0, 2, false, 5, 6, 0, 0, 0, 0, 0, 0),
			out(2, 2, false, 0, 0, 0, 0, 0, 0, 0, 0),
			out(2, 3, true, 7, 0, 0, 0, 0, 0, 0, 0),
		} {
			if err := m.Handle(msg); err != nil {
				t.Fatalf("%v output %v: %v", role, msg.StepRange, err)
			}
		}
		st := m.State()
		if st.Phase != PhaseCompleted || st.OutputTokens != 3 || st.NextOutStep != 3 {
			t.Fatalf("%v state = %+v, want completed with 3 real tokens", role, st)
		}
	}
}
