package sharedproto

import (
	"reflect"
	"strings"
	"testing"
)

func chainMessages() []*Message {
	sha := HashBytes(nil)
	key := func(link string, send bool) ChainKey {
		return ChainKey{Link: link, Send: send, PublicKey: make32(1), Signature: append(make32(2), make32(3)...)}
	}
	end := func(link string) ChainEnd {
		return ChainEnd{Link: link, Session: "session-" + link + "-x", RelayTicket: "ticket",
			PeerID: "ed25519:abc", PeerKey: make32(4), PeerSignature: append(make32(5), make32(6)...)}
	}
	return []*Message{
		{Type: TypeStageOffer, Man: "man:" + strings.Repeat("a", 64), Stage: "chain", Req: "request-1",
			MaxSteps: 16, DeadlineMs: 1000, InputSpecDigest: sha, OutputSpecDigest: sha, ContextLen: 64, Batch: 1,
			Session: "session-ctl", RelayTicket: "ticket", Chain: "chain-000001", StageIndex: 1, StageCount: 3,
			LayerStart: 5, LayerEnd: 11, ChainSplits: []uint64{5, 11}, Sampling: Sampling{TemperatureMilli: 700, TopPMilli: 950, TopK: 40, Seed: 9}},
		{Type: TypeStageAccept, Lease: "lease-0001", Stage: "chain", MaxBatch: 1, DeadlineMs: 1000,
			Budget: Budget{WindowMs: 10, MaxBurstMs: 5}, ExpiresMs: 1000,
			Tensor:   TensorSpec{Name: "tokens", DType: "i64", Shape: []uint64{64}},
			LinkKeys: []ChainKey{key("0-1", false), key("1-2", true)}},
		{Type: TypeChainLink, Lease: "lease-0001", Chain: "chain-000001", Links: []ChainEnd{end("0-1"), end("1-2")}},
		{Type: TypeChainReady, Lease: "lease-0001", Chain: "chain-000001"},
		{Type: TypeChainClose, Lease: "lease-0001", Chain: "chain-000001"},
		{Type: TypeChainClosed, Lease: "lease-0001", Chain: "chain-000001", InputDigest: sha, OutputDigest: sha},
	}
}

func make32(b byte) []byte {
	out := make([]byte, 32)
	out[0] = b
	return out
}

func TestChainMessagesRoundTrip(t *testing.T) {
	for _, m := range chainMessages() {
		raw, err := Encode(m)
		if err != nil {
			t.Fatalf("%s: encode: %v", m.Type, err)
		}
		got, err := Decode(raw)
		if err != nil {
			t.Fatalf("%s: decode: %v", m.Type, err)
		}
		if !reflect.DeepEqual(got, m) {
			t.Errorf("%s:\n got %+v\nwant %+v", m.Type, got, m)
		}
	}
}

func TestChainMessagesAreBounded(t *testing.T) {
	ms := chainMessages()
	offer, accept, link := ms[0], ms[1], ms[2]
	for name, bad := range map[string]func() *Message{
		"index past count":       func() *Message { m := *offer; m.StageIndex = 3; return &m },
		"one stage":              func() *Message { m := *offer; m.StageCount, m.StageIndex = 1, 0; return &m },
		"nine stages":            func() *Message { m := *offer; m.StageCount = 9; return &m },
		"empty layers":           func() *Message { m := *offer; m.LayerEnd = m.LayerStart; return &m },
		"layers without a chain": func() *Message { m := *offer; m.Chain = ""; return &m },
		"three keys": func() *Message {
			m := *accept
			m.LinkKeys = append([]ChainKey{accept.LinkKeys[0]}, accept.LinkKeys...)
			return &m
		},
		"missing split":   func() *Message { m := *offer; m.ChainSplits = []uint64{5}; return &m },
		"split elsewhere": func() *Message { m := *offer; m.ChainSplits = []uint64{4, 11}; return &m },
		"falling splits":  func() *Message { m := *offer; m.ChainSplits = []uint64{5, 3}; return &m },
		"one link":        func() *Message { m := *link; m.Links = link.Links[:1]; return &m },
		"same link twice": func() *Message {
			m := *link
			m.Links = []ChainEnd{link.Links[0], link.Links[0]}
			return &m
		},
	} {
		if Validate(bad()) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOnlyTheFirstDonorIsGivenTheChatKey(t *testing.T) {
	later := *chainMessages()[0]
	first := later
	first.StageIndex, first.LayerStart, first.LayerEnd = 0, 0, 5
	for name, c := range map[string]struct {
		offer Message
		keep  bool
		key   []byte
		ok    bool
	}{
		"first, not kept":        {first, false, nil, true},
		"later, not kept":        {later, false, nil, true},
		"first, kept":            {first, true, make32(7), true},
		"later, kept":            {later, true, nil, true},
		"later with the key":     {later, true, make32(7), false},
		"first without a key":    {first, true, nil, false},
		"first with a short key": {first, true, make32(7)[:16], false},
		"a key but not kept":     {first, false, make32(7), false},
	} {
		m := c.offer
		m.Keep, m.ChatKey = c.keep, c.key
		raw, err := Encode(&m)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil {
			continue
		}
		if got, err := Decode(raw); err != nil || !reflect.DeepEqual(got, &m) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}
