package sharednode

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// timedLink records when gen_output frames are sent.
type timedLink struct {
	Link
	mu    sync.Mutex
	times []time.Time
}

func (l *timedLink) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg.Type == sharedproto.TypeGenOutput {
		l.mu.Lock()
		l.times = append(l.times, time.Now())
		l.mu.Unlock()
	}
	return l.Link.SendMessage(ctx, msg)
}

func seqTokens(n int) []uint64 {
	out := make([]uint64, n)
	for i := range out {
		out[i] = uint64(100 + i)
	}
	return out
}

type wholeRun struct {
	res      *WholeResponse
	err      error
	donorErr error
	sends    []time.Time
	receipt  *reciprocity.SignedReceipt
}

func runPaced(t *testing.T, session string, output []uint64, batch int, cadence time.Duration) wholeRun {
	t.Helper()
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, session, nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	_, reqKey, _ := ed25519.GenerateKey(nil)
	_, donorKey, _ := ed25519.GenerateKey(nil)
	link := &timedLink{Link: donorPeer}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var run wholeRun
	done := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(ctx, link, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return append([]uint64(nil), output...), nil
			}),
			MaxBatchTokens: batch, Cadence: cadence, DonorKey: donorKey,
		})
		done <- err
	}()
	run.res, run.err = RequestWhole(ctx, reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: session, RelayTicket: nodeTicket,
		PromptTokens: []uint64{1, 2, 3}, MaxTokens: 64, MaxContext: 1024, RequesterKey: reqKey,
		DonorID: identity.NodeID(donorKey.Public().(ed25519.PublicKey)),
	})
	run.donorErr = <-done
	link.mu.Lock()
	run.sends = append([]time.Time(nil), link.times...)
	link.mu.Unlock()
	if run.res != nil {
		run.receipt = run.res.Receipt
	}
	return run
}

func TestWholeOutputPaddedToBucketOnCadence(t *testing.T) {
	output := seqTokens(48)
	run := runPaced(t, "session-node-cad1", output, 8, 20*time.Millisecond)
	if run.err != nil || run.donorErr != nil {
		t.Fatalf("requester=%v donor=%v", run.err, run.donorErr)
	}
	if len(run.res.OutputTokens) != 48 {
		t.Fatalf("output tokens = %d, want 48", len(run.res.OutputTokens))
	}
	for i, tok := range run.res.OutputTokens {
		if tok != output[i] {
			t.Fatalf("output[%d] = %d, want %d", i, tok, output[i])
		}
	}
	// 48 tokens pad to the 64-token bucket: 8 frames of 8.
	if run.res.Batches != 8 || len(run.sends) != 8 {
		t.Fatalf("frames: requester %d, donor sent %d, want 8", run.res.Batches, len(run.sends))
	}
	for i := 1; i < len(run.sends); i++ {
		if gap := run.sends[i].Sub(run.sends[i-1]); gap < 18*time.Millisecond {
			t.Fatalf("frame %d sent %v after the previous one, want >= 18ms", i, gap)
		}
	}
	if run.receipt == nil || run.receipt.Receipt.Units != 48 || run.receipt.Receipt.OutHash != tokenDigest(output) {
		t.Fatalf("receipt must cover the 48 real tokens: %+v", run.receipt)
	}
}

func TestWholeOutputExactBucketNoPadding(t *testing.T) {
	run := runPaced(t, "session-node-cad2", seqTokens(8), 8, time.Millisecond)
	if run.err != nil || run.donorErr != nil {
		t.Fatalf("requester=%v donor=%v", run.err, run.donorErr)
	}
	if len(run.res.OutputTokens) != 8 || run.res.Batches != 1 {
		t.Fatalf("output %d tokens in %d frames, want 8 in 1", len(run.res.OutputTokens), run.res.Batches)
	}
}

func TestDonorCadenceHonoursCancel(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-cad3", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	link := &timedLink{Link: donorPeer}
	done := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(ctx, link, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return seqTokens(48), nil
			}),
			MaxBatchTokens: 8, Cadence: time.Second,
		})
		done <- err
	}()
	reqCtx, reqCancel := context.WithCancel(context.Background())
	defer reqCancel()
	go func() {
		_, _ = RequestWhole(reqCtx, reqPeer, WholeRequest{
			Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-cad3", RelayTicket: nodeTicket,
			PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024,
		})
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		link.mu.Lock()
		n := len(link.times)
		link.mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("donor never sent its first output frame")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelled := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("donor error after cancel = %v, want context.Canceled", err)
		}
		if took := time.Since(cancelled); took > 200*time.Millisecond {
			t.Fatalf("donor took %v to stop after cancel", took)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("donor kept waiting on its cadence after cancel")
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if len(link.times) != 1 {
		t.Fatalf("donor sent %d frames, want 1 before cancel", len(link.times))
	}
}

// scriptLink plays a donor that answers the offer and input, then sends the
// given output frames.
type scriptLink struct {
	frames []*sharedproto.Message
	step   int
}

func (l *scriptLink) SendMessage(context.Context, *sharedproto.Message) error { return nil }

func (l *scriptLink) RecvMessage(context.Context) (*sharedproto.Message, error) {
	l.step++
	if l.step == 1 {
		return &sharedproto.Message{Type: sharedproto.TypeGenAccept, Lease: "lease-node-pad1", MaxTokens: 64, ContextLen: 1024,
			Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}, DonorCapsClass: "cpu-small", ExpiresMs: 60000}, nil
	}
	i := l.step - 2
	if i >= len(l.frames) {
		return nil, errors.New("script exhausted")
	}
	return l.frames[i], nil
}

func outFrame(from uint64, tokens []uint64, done bool, outLen uint64, topk []sharedproto.TopKEntry) *sharedproto.Message {
	return &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: "lease-node-pad1",
		StepRange: sharedproto.StepRange{From: from, To: from + uint64(len(tokens))},
		Tokens:    tokens, Done: done, OutLen: outLen, TopK: topk}
}

func TestRequesterRejectsBadPadding(t *testing.T) {
	real3 := []uint64{7, 8, 9}
	cases := map[string][]*sharedproto.Message{
		// 3 real tokens pad to the 4-token bucket.
		"missing out_len":     {outFrame(0, append(real3, 0), true, 0, nil)},
		"non-zero padding":    {outFrame(0, []uint64{7, 8, 9, 5}, true, 3, nil)},
		"total is not bucket": {outFrame(0, append(append(real3, 0), 0, 0, 0, 0), true, 3, nil)},
		"top-k past out_len": {outFrame(0, append(real3, 0), true, 3,
			[]sharedproto.TopKEntry{{Step: 3, Tokens: []uint64{0}, Logprobs: []int64{0}}})},
	}
	for name, frames := range cases {
		res, err := RequestWhole(context.Background(), &scriptLink{frames: frames}, WholeRequest{
			Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-pad1", RelayTicket: nodeTicket,
			PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024,
		})
		if !errors.Is(err, ErrProtocol) || res != nil {
			t.Errorf("%s: res=%v err=%v, want ErrProtocol and no output", name, res, err)
		}
	}
	// The same script with a valid done frame is accepted and trimmed.
	res, err := RequestWhole(context.Background(), &scriptLink{frames: []*sharedproto.Message{
		outFrame(0, append(append([]uint64(nil), real3...), 0), true, 3, nil)}}, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-pad1", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024,
	})
	if err != nil || len(res.OutputTokens) != 3 {
		t.Fatalf("valid padded output: res=%+v err=%v", res, err)
	}
}
