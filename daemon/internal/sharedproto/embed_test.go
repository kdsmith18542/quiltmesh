package sharedproto

import (
	"strings"
	"testing"
)

func embedOffer() *Message {
	return &Message{
		Type:       TypeEmbedOffer,
		Man:        "man:" + strings.Repeat("ab", 32),
		Req:        "req-0001",
		Session:    "session-0000000001",
		RelayTicket: "ticket-1",
		MaxContext: 4096,
		DeadlineMs: 10000,
	}
}

func TestEmbedOfferRejectsSamplingAndTokenStream(t *testing.T) {
	ok := embedOffer()
	if err := Validate(ok); err != nil {
		t.Fatalf("valid embed_offer rejected: %v", err)
	}
	withSampling := embedOffer()
	withSampling.Sampling = Sampling{TemperatureMilli: 1000}
	if err := Validate(withSampling); err == nil {
		t.Fatal("embed_offer accepted sampling")
	}
	withTokens := embedOffer()
	withTokens.Tokens = []uint64{1, 2, 3}
	if err := Validate(withTokens); err == nil {
		t.Fatal("embed_offer accepted token stream")
	}
	withMaxTokens := embedOffer()
	withMaxTokens.MaxTokens = 128
	if err := Validate(withMaxTokens); err == nil {
		t.Fatal("embed_offer accepted max_tokens")
	}
}

func TestEmbedInputOutputRejectWrongFields(t *testing.T) {
	in := &Message{
		Type: TypeEmbedInput, Lease: "lease-000000000000000000000001",
		TemplateHash: "sha256:" + strings.Repeat("cd", 32), Tokens: []uint64{1, 2},
	}
	if err := Validate(in); err != nil {
		t.Fatalf("valid embed_input rejected: %v", err)
	}
	badIn := *in
	badIn.Sampling = Sampling{Seed: 1}
	if err := Validate(&badIn); err == nil {
		t.Fatal("embed_input accepted sampling")
	}
	out := &Message{
		Type: TypeEmbedOutput, Lease: "lease-000000000000000000000001",
		Done: true, OutLen: 768,
	}
	if err := Validate(out); err != nil {
		t.Fatalf("valid embed_output rejected: %v", err)
	}
	badOut := *out
	badOut.Tokens = []uint64{9}
	if err := Validate(&badOut); err == nil {
		t.Fatal("embed_output accepted tokens")
	}
	badDone := *out
	badDone.OutLen = 0
	if err := Validate(&badDone); err == nil {
		t.Fatal("embed_output done without out_len accepted")
	}
}

func TestEmbedRoundTrip(t *testing.T) {
	m := embedOffer()
	raw, err := Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != TypeEmbedOffer || got.Man != m.Man || got.MaxContext != m.MaxContext {
		t.Fatalf("round-trip mismatch %+v", got)
	}
	if err := Validate(got); err != nil {
		t.Fatal(err)
	}
}

