package sharednode

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http/httptest"
	"strings"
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
	// Frames follow a fixed schedule from the first one: frame i never goes
	// out before first + i*cadence (a late send shortens only the next gap).
	for i := 1; i < len(run.sends); i++ {
		if at := run.sends[i].Sub(run.sends[0]); at < time.Duration(i)*20*time.Millisecond-time.Millisecond {
			t.Fatalf("frame %d sent %v after the first, want >= %v", i, at, time.Duration(i)*20*time.Millisecond)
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

// padLink records each gen_output frame's PadTo and encoded size.
type padLink struct {
	Link
	mu      sync.Mutex
	padTo   []int
	encoded []int
}

func (l *padLink) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg.Type == sharedproto.TypeGenOutput {
		raw, err := sharedproto.Encode(msg)
		if err != nil {
			return err
		}
		l.mu.Lock()
		l.padTo = append(l.padTo, msg.PadTo)
		l.encoded = append(l.encoded, len(raw))
		l.mu.Unlock()
	}
	return l.Link.SendMessage(ctx, msg)
}

func TestWholeOutputFramesShareOneWireFloor(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-cad4", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	output := []uint64{151000, 151001, 151002, 151003, 151004}
	var topk []sharedproto.TopKEntry
	for i := range output {
		topk = append(topk, sharedproto.TopKEntry{Step: uint64(i), Tokens: []uint64{output[i], 150000},
			Logprobs: []int64{-1000, -900000}})
	}
	link := &padLink{Link: donorPeer}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(ctx, link, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenLogprobExecutorFunc(func(context.Context, string, []uint64, uint64) (TokenLogprobOutput, error) {
				return TokenLogprobOutput{Tokens: append([]uint64(nil), output...), TopK: topk}, nil
			}),
			MaxBatchTokens: 2, Cadence: time.Millisecond,
		})
		done <- err
	}()
	res, err := RequestWhole(ctx, reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-cad4", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024,
	})
	if derr := <-done; err != nil || derr != nil {
		t.Fatalf("requester=%v donor=%v", err, derr)
	}
	if len(res.OutputTokens) != 5 || len(res.TopK) != 5 {
		t.Fatalf("output %v topk %d", res.OutputTokens, len(res.TopK))
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	// 5 tokens pad to 8: frames 1-2 carry top-k, frame 3 is half real,
	// frame 4 is padding only. All must share one floor that fits the largest.
	if len(link.padTo) != 4 {
		t.Fatalf("sent %d output frames, want 4", len(link.padTo))
	}
	largest := 0
	for _, n := range link.encoded {
		if n > largest {
			largest = n
		}
	}
	for i, p := range link.padTo {
		if p != link.padTo[0] || p < largest {
			t.Fatalf("frame %d PadTo %d (frames %v, encoded %v): want one floor >= %d", i, p, link.padTo, link.encoded, largest)
		}
	}
	if link.encoded[3] >= link.encoded[0] {
		t.Fatalf("test needs a padding frame smaller than a real one: %v", link.encoded)
	}
}

// runPadded serves one whole-model request and returns the donor's
// per-frame PadTo values.
func runPadded(t *testing.T, session string, out TokenLogprobOutput, batch int) (*WholeResponse, []int) {
	t.Helper()
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, session, nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	link := &padLink{Link: donorPeer}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(ctx, link, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenLogprobExecutorFunc(func(context.Context, string, []uint64, uint64) (TokenLogprobOutput, error) {
				return out, nil
			}),
			MaxBatchTokens: batch, Cadence: time.Millisecond,
		})
		done <- err
	}()
	res, err := RequestWhole(ctx, reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: session, RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 4096, MaxContext: 8192,
	})
	if derr := <-done; err != nil || derr != nil {
		t.Fatalf("requester=%v donor=%v", err, derr)
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	return res, append([]int(nil), link.padTo...)
}

func logprobOutput(n, k int) TokenLogprobOutput {
	var out TokenLogprobOutput
	for i := 0; i < n; i++ {
		out.Tokens = append(out.Tokens, uint64(151000+i))
		e := sharedproto.TopKEntry{Step: uint64(i)}
		for j := 0; j < k; j++ {
			e.Tokens = append(e.Tokens, uint64(150000+j))
			e.Logprobs = append(e.Logprobs, int64(-100000*j))
		}
		out.TopK = append(out.TopK, e)
	}
	return out
}

func TestOutputWireFloorIndependentOfLengthWithinBucket(t *testing.T) {
	// 33 and 60 tokens share the 64 bucket: one frame of batch 64 each.
	_, short := runPadded(t, "session-node-cad5", logprobOutput(33, 8), 64)
	_, long := runPadded(t, "session-node-cad6", logprobOutput(60, 8), 64)
	if len(short) != 1 || len(long) != 1 || short[0] != long[0] {
		t.Fatalf("PadTo for 33 tokens %v, for 60 tokens %v: want one equal floor", short, long)
	}
}

func TestOutputFrameCountBoundedForSmallBatch(t *testing.T) {
	// 300 tokens pad to 512; batch 1 would take 512 frames (25 s at 50 ms).
	res, pads := runPadded(t, "session-node-cad7", TokenLogprobOutput{Tokens: seqTokens(300)}, 1)
	if len(res.OutputTokens) != 300 {
		t.Fatalf("output tokens = %d, want 300", len(res.OutputTokens))
	}
	if len(pads) > maxPacedFrames {
		t.Fatalf("sent %d output frames, want at most %d", len(pads), maxPacedFrames)
	}
}

func TestDonorCancelTellsRequester(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-cad8", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	donorCtx, cancelDonor := context.WithCancel(context.Background())
	defer cancelDonor()
	link := &timedLink{Link: donorPeer}
	go func() {
		_, _ = ServeWholeDonor(donorCtx, link, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return seqTokens(48), nil
			}),
			MaxBatchTokens: 8, Cadence: time.Second,
		})
	}()
	go func() {
		for {
			link.mu.Lock()
			n := len(link.times)
			link.mu.Unlock()
			if n > 0 {
				cancelDonor()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	_, err := RequestWhole(ctx, reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-cad8", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024,
	})
	if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), string(sharedproto.ErrCodeCancelled)) {
		t.Fatalf("requester error = %v, want a cancelled gen_error", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("requester learned of the cancel after %v", took)
	}
}

func TestRequesterCancelStopsPacedDonor(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-cad9", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	link := &timedLink{Link: donorPeer}
	donorDone := make(chan error, 1)
	go func() {
		// 48 tokens pad to 64: 64 frames of 1 at 200 ms is about 12.6 s.
		_, err := ServeWholeDonor(context.Background(), link, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return seqTokens(48), nil
			}),
			MaxBatchTokens: 1, Cadence: 200 * time.Millisecond,
		})
		donorDone <- err
	}()
	reqCtx, cancelReq := context.WithCancel(context.Background())
	go func() {
		for {
			link.mu.Lock()
			n := len(link.times)
			link.mu.Unlock()
			if n > 0 {
				cancelReq()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	_, err := RequestWhole(reqCtx, reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-cad9", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024,
	})
	if err == nil {
		t.Fatal("cancelled requester returned output")
	}
	select {
	case derr := <-donorDone:
		if derr == nil {
			t.Fatal("donor finished normally after the requester cancelled")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("donor kept sending after the requester cancelled")
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if len(link.times) > 10 {
		t.Fatalf("donor sent %d frames after the cancel", len(link.times))
	}
}

func TestRequesterRejectsOutLenAboveGrant(t *testing.T) {
	// The scripted accept grants 64 tokens; 65 real tokens pad to 128.
	tokens := make([]uint64, 128)
	for i := 0; i < 65; i++ {
		tokens[i] = uint64(100 + i)
	}
	res, err := RequestWhole(context.Background(), &scriptLink{frames: []*sharedproto.Message{
		outFrame(0, tokens, true, 65, nil)}}, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-pad2", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 512, MaxContext: 1024,
	})
	if !errors.Is(err, ErrProtocol) || res != nil {
		t.Fatalf("res=%v err=%v, want ErrProtocol for out_len above the granted 64", res, err)
	}
}

// inflightLink counts RecvMessage calls still running.
type inflightLink struct {
	Link
	mu       sync.Mutex
	inflight int
}

func (l *inflightLink) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	l.mu.Lock()
	l.inflight++
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.inflight--
		l.mu.Unlock()
	}()
	return l.Link.RecvMessage(ctx)
}

func TestDonorLeavesNoReadRunningAfterReturn(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-cad10", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	// A long-lived context, like the daemon's, and no receipt exchange.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	link := &inflightLink{Link: donorPeer}
	done := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(ctx, link, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return seqTokens(5), nil
			}),
			MaxBatchTokens: 2, Cadence: time.Millisecond,
		})
		done <- err
	}()
	if _, err := RequestWhole(ctx, reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-cad10", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024,
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		link.mu.Lock()
		n := link.inflight
		link.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d receive(s) still running after ServeWholeDonor returned", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Test wrappers forward PollMessage so the donor still sees a Poller.
func (l *timedLink) PollMessage(ctx context.Context) (*sharedproto.Message, error) {
	return l.Link.(Poller).PollMessage(ctx)
}

func (l *padLink) PollMessage(ctx context.Context) (*sharedproto.Message, error) {
	return l.Link.(Poller).PollMessage(ctx)
}

func (l *inflightLink) PollMessage(ctx context.Context) (*sharedproto.Message, error) {
	return l.Link.(Poller).PollMessage(ctx)
}

// overlapLink records gen_output sends made while a RecvMessage is running.
type overlapLink struct {
	inflightLink
	overlaps int
}

func (l *overlapLink) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg.Type == sharedproto.TypeGenOutput {
		l.mu.Lock()
		if l.inflight > 0 {
			l.overlaps++
		}
		l.mu.Unlock()
	}
	return l.Link.SendMessage(ctx, msg)
}

func TestPacedSendNeverOverlapsAReceive(t *testing.T) {
	// A read running alongside the uploads needs a second relay
	// connection, which opens new TLS handshakes inside the paced window.
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-cad11", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	_, reqKey, _ := ed25519.GenerateKey(nil)
	_, donorKey, _ := ed25519.GenerateKey(nil)
	link := &overlapLink{inflightLink: inflightLink{Link: donorPeer}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(ctx, link, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return seqTokens(48), nil
			}),
			MaxBatchTokens: 8, Cadence: 20 * time.Millisecond, DonorKey: donorKey,
		})
		done <- err
	}()
	res, err := RequestWhole(ctx, reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-cad11", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024, RequesterKey: reqKey,
		DonorID: identity.NodeID(donorKey.Public().(ed25519.PublicKey)),
	})
	if derr := <-done; err != nil || derr != nil || res.Receipt == nil {
		t.Fatalf("requester=%v donor=%v receipt=%v", err, derr, res != nil && res.Receipt != nil)
	}
	if link.overlaps != 0 {
		t.Fatalf("%d output frame(s) sent while a receive was running", link.overlaps)
	}
}

func (l *overlapLink) PollMessage(ctx context.Context) (*sharedproto.Message, error) {
	return l.Link.(Poller).PollMessage(ctx)
}
