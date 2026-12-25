package sharedflow

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func chainPair(t *testing.T, now *time.Time) (*Machine, *Machine) {
	t.Helper()
	mk := func(r Role) *Machine {
		m, err := New(Config{Role: r, Mode: ModePipeline, Now: func() time.Time { return *now }})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	return mk(RoleRequester), mk(RoleDonor)
}

func chainMsgs() map[string]*sharedproto.Message {
	sha := sharedproto.HashBytes(nil)
	b := make([]byte, 32)
	b[0] = 1
	sig := make([]byte, 64)
	spec := sharedproto.TensorSpec{Name: "tokens", DType: "i64", Shape: []uint64{1}}
	data := make([]byte, 8)
	end := func(l string) sharedproto.ChainEnd {
		return sharedproto.ChainEnd{Link: l, Session: "session-" + l + "-x", RelayTicket: "t", PeerID: "ed25519:abc", PeerKey: b, PeerSignature: sig}
	}
	key := func(l string) sharedproto.ChainKey {
		return sharedproto.ChainKey{Link: l, PublicKey: b, Signature: sig}
	}
	const lease, chain = "lease-0001", "chain-000001"
	return map[string]*sharedproto.Message{
		"offer": {Type: sharedproto.TypeStageOffer, Man: "man:" + strings.Repeat("a", 64), Stage: "chain", Req: "request-1",
			MaxSteps: 4, DeadlineMs: 1000, InputSpecDigest: sha, OutputSpecDigest: sha, ContextLen: 64, Batch: 1,
			Session: "session-ctl", RelayTicket: "t", Chain: chain, StageCount: 2, LayerEnd: 1, ChainSplits: []uint64{1}},
		"accept": {Type: sharedproto.TypeStageAccept, Lease: lease, Stage: "chain", MaxBatch: 1, DeadlineMs: 1000,
			Budget: sharedproto.Budget{WindowMs: 10, MaxBurstMs: 5}, ExpiresMs: 60000, Tensor: spec,
			LinkKeys: []sharedproto.ChainKey{key("0-1"), key("1-0")}},
		"link":   {Type: sharedproto.TypeChainLink, Lease: lease, Chain: chain, Links: []sharedproto.ChainEnd{end("0-1"), end("1-0")}},
		"ready":  {Type: sharedproto.TypeChainReady, Lease: lease, Chain: chain},
		"input":  {Type: sharedproto.TypeStageInput, Lease: lease, Tensor: spec, Data: data, SHA256: sharedproto.HashBytes(data)},
		"out0":   {Type: sharedproto.TypeStageOutput, Lease: lease, Tensor: spec, Data: data, SHA256: sharedproto.HashBytes(data)},
		"out1":   {Type: sharedproto.TypeStageOutput, Lease: lease, Step: 1, Tensor: spec, Data: data, SHA256: sharedproto.HashBytes(data)},
		"close":  {Type: sharedproto.TypeChainClose, Lease: lease, Chain: chain},
		"closed": {Type: sharedproto.TypeChainClosed, Lease: lease, Chain: chain, InputDigest: sha, OutputDigest: sha},
	}
}

func apply(t *testing.T, req, don *Machine, names ...string) {
	t.Helper()
	for _, n := range names {
		for _, m := range []*Machine{req, don} {
			if err := m.Handle(chainMsgs()[n]); err != nil {
				t.Fatalf("%s (%s): %v", n, m.State().Role, err)
			}
		}
	}
}

func TestChainFlowRunsToCompletion(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, names := range [][]string{
		{"offer", "accept", "link", "ready", "input", "out0", "out1", "closed"}, // first donor
		{"offer", "accept", "link", "ready", "close", "closed"},                 // later donor
	} {
		req, don := chainPair(t, &now)
		apply(t, req, don, names...)
		if req.State().Phase != PhaseCompleted || don.State().Phase != PhaseCompleted {
			t.Errorf("%v ended %s/%s", names, req.State().Phase, don.State().Phase)
		}
	}
}

func TestChainFlowRefusesStepsOutOfOrder(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		done []string
		bad  string
	}{
		{[]string{"offer", "accept"}, "input"},
		{[]string{"offer", "accept"}, "ready"},
		{[]string{"offer", "accept"}, "closed"},
		{[]string{"offer", "accept", "link"}, "input"},
		{[]string{"offer", "accept", "link", "ready"}, "link"},
	} {
		req, don := chainPair(t, &now)
		apply(t, req, don, tc.done...)
		if err := don.Handle(chainMsgs()[tc.bad]); !errors.Is(err, ErrInvalidState) {
			t.Errorf("%s after %v: %v", tc.bad, tc.done, err)
		}
	}
}

// Loading a model takes longer than a lease, so linking has its own window.
func TestChainFlowLeaseCoversSetup(t *testing.T) {
	now := time.Unix(1000, 0)
	req, don := chainPair(t, &now)
	apply(t, req, don, "offer", "accept", "link")
	now = now.Add(2 * time.Minute)
	apply(t, req, don, "ready")
	now = now.Add(61 * time.Second)
	if err := don.Handle(chainMsgs()["input"]); !errors.Is(err, ErrLeaseExpired) {
		t.Errorf("lease did not restart at ready: %v", err)
	}
}

// A donor that used all its time to load still has to say that it failed.
func TestChainFlowLeavesTimeToReportAFailedSetup(t *testing.T) {
	now := time.Unix(1000, 0)
	req, don := chainPair(t, &now)
	apply(t, req, don, "offer", "accept", "link")
	now = now.Add(ChainSetupTimeout + 20*time.Second)
	failed := &sharedproto.Message{Type: sharedproto.TypeStageError, Lease: chainMsgs()["link"].Lease, Code: sharedproto.ErrCodeStageFailed}
	for _, m := range []*Machine{don, req} {
		if err := m.Handle(failed); err != nil {
			t.Errorf("%s refused the report: %v", m.State().Role, err)
		}
	}
}

// The requester may end the filler of a chain just as the donor closes it. The
// receipt still follows.
func TestChainFlowAcceptsOneCrossingClose(t *testing.T) {
	now := time.Unix(1000, 0)
	req, don := chainPair(t, &now)
	apply(t, req, don, "offer", "accept", "link", "ready", "input", "out0", "closed", "close")
	for _, m := range []*Machine{req, don} {
		if err := m.Handle(chainMsgs()["close"]); !errors.Is(err, ErrAlreadyTerminal) {
			t.Errorf("a second close: %v", err)
		}
		if err := m.Handle(&sharedproto.Message{Type: sharedproto.TypeReceipt, Data: []byte{1}}); err != nil {
			t.Errorf("receipt: %v", err)
		}
		if err := m.Handle(chainMsgs()["out1"]); err == nil {
			t.Error("output after the close")
		}
	}
}
