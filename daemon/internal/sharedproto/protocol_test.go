package sharedproto

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
)

const (
	testMan     = "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testReq     = "req-0123456789abcdef"
	testLease   = "lease-0123456789abcdef"
	testSession = "session-0123456789abcd"
	testStage   = "layer-0"
	testHash    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func sampleTensor() (TensorSpec, []byte, string) {
	spec := TensorSpec{Name: "hidden.0", DType: "f16", Shape: []uint64{2, 2}}
	data := make([]byte, 8) // 2*2*2 bytes
	for i := range data {
		data[i] = byte(i + 1)
	}
	return spec, data, HashBytes(data)
}

func validMessages() []*Message {
	spec, data, hash := sampleTensor()
	return []*Message{
		{Type: TypeGenOffer, Man: testMan, Req: testReq, MaxTokens: 128, MaxContext: 4096, DeadlineMs: 1000,
			Session: testSession, RelayTicket: "relay-ticket-0123456789", Sampling: Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7}},
		{Type: TypeGenAccept, Lease: testLease, MaxTokens: 128, ContextLen: 4096,
			Budget: Budget{WindowMs: 10000, MaxBurstMs: 250}, DonorCapsClass: "cpu-small",
			ExpiresMs: 2000, SamplingEcho: Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7}},
		{Type: TypeGenDecline, Reason: string(ErrCodeBusy)},
		{Type: TypeGenInput, Lease: testLease, Tokens: []uint64{1, 2, 3}, TemplateHash: testHash, Sampling: Sampling{Seed: 7}},
		{Type: TypeGenInputChunk, Lease: testLease, Tokens: []uint64{4, 5}, TemplateHash: testHash, Sampling: Sampling{Seed: 7}, ChunkIndex: 1, Final: true},
		{Type: TypeGenOutput, Lease: testLease, StepRange: StepRange{From: 0, To: 2}, Tokens: []uint64{10, 11},
			TopK: []TopKEntry{{Step: 0, Tokens: []uint64{10, 11}, Logprobs: []int64{-100, -200}}}, Done: true, OutLen: 2, ReceiptDigest: testHash},
		{Type: TypeGenCancel, Lease: testLease, Reason: "user_cancel"},
		{Type: TypeGenError, Lease: testLease, Code: ErrCodeCap, DetailMeta: map[string]uint64{"retry_after_ms": 1000, "queue_position": 3}},
		{Type: TypeStageOffer, Man: testMan, Stage: testStage, Req: testReq, MaxSteps: 64, DeadlineMs: 1000,
			InputSpecDigest: testHash, OutputSpecDigest: testHash, ContextLen: 1024, Batch: 4,
			Session: testSession, RelayTicket: "relay-ticket-0123456789", CheckpointRef: "ckpt:layer-0/1"},
		{Type: TypeStageAccept, Lease: testLease, Stage: testStage, MaxBatch: 4, DeadlineMs: 1000,
			Budget: Budget{WindowMs: 10000, MaxBurstMs: 250}, Tensor: TensorSpec{Name: "out", DType: "f16", Shape: []uint64{1, 1}}, ExpiresMs: 2000},
		{Type: TypeStageDecline, Reason: string(ErrCodeUnsupportedModel)},
		{Type: TypeStageInput, Lease: testLease, Step: 0, Tensor: spec, Data: data, SHA256: hash, Routing: []uint64{1, 2}},
		{Type: TypeStageInputChunk, Lease: testLease, Step: 0, Tensor: spec, Data: data, SHA256: hash, ChunkIndex: 0, Final: true},
		{Type: TypeStageOutput, Lease: testLease, Step: 0, Tensor: spec, Data: data, SHA256: hash,
			TopK: []TopKEntry{{Step: 0, Tokens: []uint64{1}, Logprobs: []int64{-10}}}, Done: true},
		{Type: TypeStageOutputChunk, Lease: testLease, Step: 0, Tensor: spec, Data: data, SHA256: hash, ChunkIndex: 0, Final: false},
		{Type: TypeStageCancel, Lease: testLease, Reason: "cap"},
		{Type: TypeStageError, Lease: testLease, Code: ErrCodeBadTensor},
		{Type: TypeQueueJoin, Man: testMan, Req: testReq, Stage: testStage, DeadlineMs: 1000,
			PriorityProof: []byte{1, 2, 3}, MaxTokens: 128, Session: testSession},
		{Type: TypeQueuePos, Req: testReq, Position: 2, ETAMs: 1000, ExpiresMs: 5000},
		{Type: TypeQueueLeave, Req: testReq},
		{Type: TypeHave, Man: testMan, Tiles: []string{"tile:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},
			Caps: []string{"cpu-small", "gpu-10pct"}, RelayTicket: "relay-ticket-0123456789"},
		{Type: TypeStageHave, Man: testMan, Stages: []string{"layer-0", "layer-1"},
			Caps: []string{"cpu-small"}, RelayTicket: "relay-ticket-0123456789"},
		{Type: TypeReceipt, Data: bytes.Repeat([]byte{0xab}, 512)},
	}
}

func TestAllMessageTypesRoundTrip(t *testing.T) {
	for _, m := range validMessages() {
		raw, err := Encode(m)
		if err != nil {
			t.Fatalf("encode %s: %v", m.Type, err)
		}
		got, err := Decode(raw)
		if err != nil {
			t.Fatalf("decode %s: %v", m.Type, err)
		}
		raw2, err := Encode(got)
		if err != nil || !bytes.Equal(raw, raw2) {
			t.Fatalf("non-deterministic roundtrip %s: %x vs %x err=%v", m.Type, raw, raw2, err)
		}
	}
}

func TestDecodeRejectsUnknownFieldsAndContentSmuggling(t *testing.T) {
	raw, err := Encode(&Message{Type: TypeQueueLeave, Req: testReq})
	if err != nil {
		t.Fatal(err)
	}
	m, err := cbor.DecodeMap(raw)
	if err != nil {
		t.Fatal(err)
	}
	const canary = "QM-SHAREDPROTO-CANARY-77ce"
	m["prompt"] = canary
	m["answer"] = canary
	bad, err := cbor.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(bad); err == nil {
		t.Fatal("accepted unknown prompt/answer fields")
	} else if strings.Contains(err.Error(), canary) || strings.Contains(err.Error(), "QM-SHAREDPROTO") {
		t.Fatalf("decode error echoed content canary: %v", err)
	}
	// Error values also never echo malformed field values.
	badReq := Message{Type: TypeQueueLeave, Req: "QM-SHAREDPROTO-CANARY!"}
	if err := Validate(&badReq); err == nil {
		t.Fatal("accepted invalid request id")
	} else if strings.Contains(err.Error(), "QM-SHAREDPROTO") {
		t.Fatalf("validation error echoed value: %v", err)
	}
	// Unknown type/version and malformed CBOR fail closed.
	for _, raw := range [][]byte{
		{0xff},
		mustMap(t, map[string]any{"v": uint64(1), "t": string(TypeQueueLeave), "req": testReq}),
		mustMap(t, map[string]any{"v": uint64(0), "t": "gen_prompt", "man": testMan}),
		mustMap(t, map[string]any{"v": uint64(0), "t": string(TypeQueueLeave)}),
	} {
		if _, err := Decode(raw); err == nil {
			t.Fatalf("accepted malformed frame %x", raw)
		}
	}
}

func mustMap(t *testing.T, m map[string]any) []byte {
	t.Helper()
	raw, err := cbor.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestValidationBoundsAndFrameLimits(t *testing.T) {
	base := &Message{Type: TypeGenOffer, Man: testMan, Req: testReq, MaxTokens: 10, MaxContext: 100,
		DeadlineMs: 100, Session: testSession, RelayTicket: "relay-ticket", Sampling: Sampling{TopPMilli: 1000}}
	if err := Validate(base); err != nil {
		t.Fatalf("base invalid: %v", err)
	}
	cases := []struct {
		name string
		mod  func(*Message)
	}{
		{"bad man", func(m *Message) { m.Man = "man:zz" }},
		{"bad req", func(m *Message) { m.Req = "short" }},
		{"missing ticket", func(m *Message) { m.RelayTicket = "" }},
		{"deadline huge", func(m *Message) { m.DeadlineMs = MaxDeadlineMs + 1 }},
		{"temp range", func(m *Message) { m.Sampling.TemperatureMilli = 10001 }},
		{"ctx zero", func(m *Message) { m.MaxContext = 0 }},
	}
	for _, tc := range cases {
		m := *base
		tc.mod(&m)
		if err := Validate(&m); err == nil {
			t.Fatalf("accepted %s", tc.name)
		}
	}
	// Stage data must match declared dtype/shape/hash.
	spec, data, hash := sampleTensor()
	stage := &Message{Type: TypeStageInput, Lease: testLease, Step: 0, Tensor: spec, Data: data, SHA256: hash}
	if err := Validate(stage); err != nil {
		t.Fatalf("valid stage input: %v", err)
	}
	badLen := *stage
	badLen.Data = data[:7]
	badLen.SHA256 = HashBytes(badLen.Data)
	if err := Validate(&badLen); err == nil {
		t.Fatal("accepted wrong tensor length")
	}
	badHash := *stage
	badHash.SHA256 = HashBytes([]byte("different"))
	if err := Validate(&badHash); err == nil {
		t.Fatal("accepted wrong tensor hash")
	}
	badDtype := *stage
	badDtype.Tensor.DType = "i128"
	if err := Validate(&badDtype); err == nil {
		t.Fatal("accepted unsupported dtype")
	}
	// Oversized control/data frames fail on encode and decode.
	huge := &Message{Type: TypeStageInput, Lease: testLease, Step: 0,
		Tensor: TensorSpec{Name: "t", DType: "u8", Shape: []uint64{MaxDataFrameBytes + 1}},
		Data:   make([]byte, MaxDataFrameBytes+1)}
	huge.SHA256 = HashBytes(huge.Data)
	if _, err := Encode(huge); err == nil {
		t.Fatal("encoded oversized stage frame")
	}
	// Queue priority proof and detail_meta bounds.
	q := &Message{Type: TypeQueueJoin, Man: testMan, Req: testReq, DeadlineMs: 1000, MaxTokens: 10,
		Session: testSession, PriorityProof: make([]byte, 513)}
	if err := Validate(q); err == nil {
		t.Fatal("accepted oversized priority proof")
	}
	errMsg := &Message{Type: TypeGenError, Code: ErrCodeCap, DetailMeta: map[string]uint64{"prompt": 1}}
	if err := Validate(errMsg); err == nil {
		t.Fatal("accepted non-allowlisted detail_meta field")
	}
	if !errors.Is(cbor.ErrNonCanonical, cbor.ErrNonCanonical) {
		t.Fatal("sanity")
	}
}

func TestErrorResponsesAndKindHelpers(t *testing.T) {
	if _, err := Decode([]byte{0x18, 0x01}); err == nil {
		t.Fatal("accepted non-canonical frame")
	}
	if HashBytes([]byte("abc")) != "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("unexpected hash %s", HashBytes([]byte("abc")))
	}
	if err := Validate(&Message{Type: TypeGenOffer}); err == nil {
		t.Fatal("accepted empty gen_offer")
	}
}

func TestStageChunkValidationAndCompleteTensorBounds(t *testing.T) {
	// 200000 i64 elements = 1.6 MiB: too large for one frame, valid chunked.
	spec := TensorSpec{Name: "hidden.big", DType: "i64", Shape: []uint64{200000}}
	chunk := make([]byte, 4096)
	msg := &Message{
		Type: TypeStageInputChunk, Lease: testLease, Step: 0, Tensor: spec,
		Data: chunk, SHA256: HashBytes(chunk), ChunkIndex: 0, Final: false,
	}
	if err := Validate(msg); err != nil {
		t.Fatalf("valid stage input chunk rejected: %v", err)
	}
	// A partial chunk is valid, but oversized chunks and bad hashes fail.
	tooBig := *msg
	tooBig.Data = make([]byte, MaxStageChunkBytes+1)
	tooBig.SHA256 = HashBytes(tooBig.Data)
	if err := Validate(&tooBig); err == nil {
		t.Fatal("accepted oversized stage chunk")
	}
	badHash := *msg
	badHash.SHA256 = HashBytes([]byte("other"))
	if err := Validate(&badHash); err == nil {
		t.Fatal("accepted stage chunk hash mismatch")
	}
	// Complete reassembled tensors up to MaxStageTensorBytes validate, while
	// tensors declared beyond the chunked limit fail closed.
	full := make([]byte, 200000*8)
	if err := ValidateStageTensorData(spec, full); err != nil {
		t.Fatalf("valid large stage tensor rejected: %v", err)
	}
	if err := ValidateTensorData(spec, full); err == nil {
		t.Fatal("single-frame validator accepted >1 MiB tensor")
	}
	// Chunked validation supports tensors beyond the old 16 MiB cap up to
	// MaxStageTensorBytes (256 MiB).
	over16 := TensorSpec{Name: "hidden.over16", DType: "i64", Shape: []uint64{2_200_000}}
	over16Data := make([]byte, 2_200_000*8)
	if len(over16Data) <= 16<<20 {
		t.Fatal("test tensor is not larger than 16 MiB")
	}
	if err := ValidateStageTensorData(over16, over16Data); err != nil {
		t.Fatalf("valid >16 MiB stage tensor rejected: %v", err)
	}
	// Tensors beyond the old 64 MiB cap validate as chunk streams up to the
	// 256 MiB hard cap; tensors beyond the hard cap still fail closed.
	over64 := TensorSpec{Name: "hidden.over64", DType: "u8", Shape: []uint64{65 << 20}}
	over64Msg := &Message{
		Type: TypeStageOutputChunk, Lease: testLease, Step: 0, Tensor: over64,
		Data: chunk, SHA256: HashBytes(chunk), ChunkIndex: 0, Final: false, Done: false,
	}
	if err := Validate(over64Msg); err != nil {
		t.Fatalf("valid >64 MiB chunk rejected: %v", err)
	}
	huge := TensorSpec{Name: "hidden.huge", DType: "u8", Shape: []uint64{(MaxStageTensorBytes + 1)}}
	hugeMsg := &Message{
		Type: TypeStageOutputChunk, Lease: testLease, Step: 0, Tensor: huge,
		Data: chunk, SHA256: HashBytes(chunk), ChunkIndex: 0, Final: true, Done: true,
	}
	if err := Validate(hugeMsg); err == nil {
		t.Fatal("accepted chunk for tensor beyond MaxStageTensorBytes")
	}
	// Invalid resume boundaries fail closed; valid boundaries round-trip.
	for name, msg := range map[string]*Message{
		"tensor index too large": {Type: TypeStageOffer, Man: testMan, Stage: "layer-0", Req: "req-00000001", MaxSteps: 1, DeadlineMs: 1000, InputSpecDigest: testHash, OutputSpecDigest: testHash, ContextLen: 16, Batch: 1, Session: testSession, RelayTicket: "relay-ticket-000001", ResumeTensor: MaxStageTensors},
		"unaligned offset":       {Type: TypeStageOffer, Man: testMan, Stage: "layer-0", Req: "req-00000001", MaxSteps: 1, DeadlineMs: 1000, InputSpecDigest: testHash, OutputSpecDigest: testHash, ContextLen: 16, Batch: 1, Session: testSession, RelayTicket: "relay-ticket-000001", ResumeOffset: 17},
		"offset too large":       {Type: TypeStageOffer, Man: testMan, Stage: "layer-0", Req: "req-00000001", MaxSteps: 1, DeadlineMs: 1000, InputSpecDigest: testHash, OutputSpecDigest: testHash, ContextLen: 16, Batch: 1, Session: testSession, RelayTicket: "relay-ticket-000001", ResumeOffset: MaxStageTensorBytes + MaxStageChunkBytes},
	} {
		if err := Validate(msg); err == nil {
			t.Fatalf("accepted resume offer %s", name)
		}
	}
	resumeOffer := &Message{Type: TypeStageOffer, Man: testMan, Stage: "layer-0", Req: "req-00000001", MaxSteps: 1, DeadlineMs: 1000, InputSpecDigest: testHash, OutputSpecDigest: testHash, ContextLen: 16, Batch: 1, Session: testSession, RelayTicket: "relay-ticket-000001", ResumeTensor: 2, ResumeOffset: 2 * MaxStageChunkBytes, Compression: "zstd"}
	rawResume, err := Encode(resumeOffer)
	if err != nil {
		t.Fatalf("encode resume offer: %v", err)
	}
	decodedResume, err := Decode(rawResume)
	if err != nil || decodedResume.ResumeTensor != 2 || decodedResume.ResumeOffset != 2*MaxStageChunkBytes || decodedResume.Compression != "zstd" {
		t.Fatalf("resume offer round trip = %+v err=%v", decodedResume, err)
	}
	badComp := *resumeOffer
	badComp.Compression = "gzip"
	if err := Validate(&badComp); err == nil {
		t.Fatal("accepted unsupported stage_offer compression")
	}
	// Compressed single-frame payloads may be smaller than the declared tensor
	// but never larger.
	compSpec := TensorSpec{Name: "comp.state", DType: "u8", Shape: []uint64{16}}
	compMsg := &Message{Type: TypeStageOutput, Lease: testLease, Step: 0, Tensor: compSpec, Compression: "zstd", Data: []byte{1, 2, 3}, SHA256: HashBytes([]byte{1, 2, 3})}
	if err := Validate(compMsg); err != nil {
		t.Fatalf("valid compressed frame rejected: %v", err)
	}
	compMsg.Data = make([]byte, 17)
	compMsg.SHA256 = HashBytes(compMsg.Data)
	if err := Validate(compMsg); err == nil {
		t.Fatal("accepted compressed frame larger than declared tensor")
	}
	// Single frames still require exact full tensor data length.
	singleSpec, singleData, singleHash := sampleTensor()
	short := &Message{Type: TypeStageInput, Lease: testLease, Step: 0, Tensor: singleSpec,
		Data: singleData[:4], SHA256: HashBytes(singleData[:4])}
	if err := Validate(short); err == nil {
		t.Fatal("accepted short single-frame stage tensor")
	}
	valid := &Message{Type: TypeStageInput, Lease: testLease, Step: 0, Tensor: singleSpec,
		Data: singleData, SHA256: singleHash}
	if err := Validate(valid); err != nil {
		t.Fatalf("valid single stage input rejected: %v", err)
	}
}

func TestStageTensorPositionValidationAndRoundTrip(t *testing.T) {
	spec := TensorSpec{Name: "a", DType: "i64", Shape: []uint64{2}}
	data := make([]byte, 16)
	msg := &Message{
		Type: TypeStageInput, Lease: testLease, Step: 0, Tensor: spec, Data: data,
		SHA256: HashBytes(data), TensorIndex: 1, TensorCount: 2,
	}
	if err := Validate(msg); err != nil {
		t.Fatalf("valid multi-tensor position rejected: %v", err)
	}
	raw, err := Encode(msg)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := Decode(raw)
	if err != nil || dec.TensorIndex != 1 || dec.TensorCount != 2 {
		t.Fatalf("multi-tensor roundtrip = %+v err=%v", dec, err)
	}
	for name, mutate := range map[string]func(*Message){
		"index missing count": func(m *Message) { m.TensorIndex = 1; m.TensorCount = 0 },
		"index out of range":  func(m *Message) { m.TensorIndex = 2; m.TensorCount = 2 },
		"count too large":     func(m *Message) { m.TensorIndex = 0; m.TensorCount = MaxStageTensors + 1 },
	} {
		bad := *msg
		mutate(&bad)
		if err := Validate(&bad); err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
}

func TestGenOutputOutLen(t *testing.T) {
	done := &Message{Type: TypeGenOutput, Lease: testLease, StepRange: StepRange{From: 0, To: 4},
		Tokens: []uint64{5, 6, 0, 0}, Done: true, OutLen: 2}
	raw, err := Encode(done)
	if err != nil {
		t.Fatalf("encode done frame with out_len: %v", err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatalf("decode done frame with out_len: %v", err)
	}
	if got.OutLen != 2 {
		t.Fatalf("out_len round trip = %d, want 2", got.OutLen)
	}
	for name, m := range map[string]*Message{
		"out_len on non-done frame": {Type: TypeGenOutput, Lease: testLease, StepRange: StepRange{From: 0, To: 2},
			Tokens: []uint64{5, 6}, OutLen: 2},
		"done frame without out_len": {Type: TypeGenOutput, Lease: testLease, StepRange: StepRange{From: 0, To: 2},
			Tokens: []uint64{5, 6}, Done: true},
		"out_len past the last step": {Type: TypeGenOutput, Lease: testLease, StepRange: StepRange{From: 0, To: 2},
			Tokens: []uint64{5, 6}, Done: true, OutLen: 3},
	} {
		if err := Validate(m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestGenOutputFillerFrame(t *testing.T) {
	frame := func(from, to uint64, toks ...uint64) *Message {
		return &Message{Type: TypeGenOutput, Lease: testLease, StepRange: StepRange{From: from, To: to}, Tokens: toks}
	}
	filler := frame(3, 3, 0, 0, 0, 0, 0, 0, 0, 0)
	raw, err := Encode(filler)
	if err != nil {
		t.Fatalf("encode filler frame: %v", err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatalf("decode filler frame: %v", err)
	}
	if got.StepRange != (StepRange{From: 3, To: 3}) || len(got.Tokens) != 8 {
		t.Fatalf("filler round trip = %+v", got)
	}
	if err := Validate(frame(3, 5, 7, 8, 0, 0, 0, 0, 0, 0)); err != nil {
		t.Fatalf("partly filled frame rejected: %v", err)
	}
	for name, m := range map[string]*Message{
		"non-zero filler on empty range":   frame(3, 3, 0, 5, 0, 0, 0, 0, 0, 0),
		"non-zero slot past the real tail": frame(3, 5, 7, 8, 0, 9, 0, 0, 0, 0),
		"fewer slots than real tokens":     frame(3, 5, 7),
		"backwards range":                  frame(4, 3, 0, 0, 0, 0, 0, 0, 0, 0),
	} {
		if err := Validate(m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
