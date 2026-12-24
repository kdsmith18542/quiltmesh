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
				// Finish after the first beat, so frame 0 is filler.
				time.Sleep(30 * time.Millisecond)
				return TokenLogprobOutput{Tokens: append([]uint64(nil), output...), TopK: topk}, nil
			}),
			MaxBatchTokens: 8, Cadence: 20 * time.Millisecond, TopKWidth: 8,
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
	// Frame 0 is filler; the 5 real tokens and their top-k follow. Both
	// must share one floor that fits the largest.
	if len(link.padTo) < 2 {
		t.Fatalf("sent %d output frames, want at least 2", len(link.padTo))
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
	if link.encoded[0] >= largest {
		t.Fatalf("test needs a filler frame smaller than a real one: %v", link.encoded)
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

// inputCancelLink cancels the request once its input has reached the relay
// but before the upload reports success.
type inputCancelLink struct {
	Link
	cancel context.CancelFunc
}

func (l *inputCancelLink) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	err := l.Link.SendMessage(ctx, msg)
	if err == nil && msg.Type == sharedproto.TypeGenInput {
		l.cancel()
		return ctx.Err()
	}
	return err
}

func TestCancelDuringInputUploadStopsDonor(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-cad10", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	donorDone := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(context.Background(), donorPeer, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return seqTokens(48), nil
			}),
			Cadence: 200 * time.Millisecond,
		})
		donorDone <- err
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := RequestWhole(ctx, &inputCancelLink{Link: reqPeer, cancel: cancel}, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-cad10", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024,
	})
	if err == nil {
		t.Fatal("cancelled requester returned output")
	}
	select {
	case derr := <-donorDone:
		if derr == nil || !strings.Contains(derr.Error(), "requester cancelled") {
			t.Fatalf("donor error = %v, want requester cancelled", derr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("donor kept going after the requester cancelled")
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
		// 512 tokens in frames of 8 are 64 frames: at 200 ms, about 12.6 s.
		_, err := ServeWholeDonor(context.Background(), link, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return seqTokens(512), nil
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
		PromptTokens: []uint64{1}, MaxTokens: 512, MaxContext: 1024,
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

// streamLink records, for each gen_output the donor sends, when it left,
// its real token count and its PadTo, plus when gen_input arrived.
type streamLink struct {
	Link
	mu      sync.Mutex
	inputAt time.Time
	sends   []time.Time
	reals   []int
	padTo   []int
	encoded []int
	sent    chan struct{}
}

func (l *streamLink) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	msg, err := l.Link.RecvMessage(ctx)
	if err == nil && msg.Type == sharedproto.TypeGenInput {
		l.mu.Lock()
		l.inputAt = time.Now()
		l.mu.Unlock()
	}
	return msg, err
}

func (l *streamLink) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg.Type == sharedproto.TypeGenOutput {
		raw, err := sharedproto.Encode(msg)
		if err != nil {
			return err
		}
		l.mu.Lock()
		l.sends = append(l.sends, time.Now())
		l.reals = append(l.reals, int(msg.StepRange.To-msg.StepRange.From))
		l.padTo = append(l.padTo, msg.PadTo)
		l.encoded = append(l.encoded, len(raw))
		l.mu.Unlock()
	}
	err := l.Link.SendMessage(ctx, msg)
	if msg.Type == sharedproto.TypeGenOutput && l.sent != nil {
		select {
		case l.sent <- struct{}{}:
		default:
		}
	}
	return err
}

func (l *streamLink) PollMessage(ctx context.Context) (*sharedproto.Message, error) {
	return l.Link.(Poller).PollMessage(ctx)
}

// countingLink cancels the requester after it has received n output frames.
type countingLink struct {
	Link
	n      int
	got    int
	cancel context.CancelFunc
}

func (l *countingLink) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	msg, err := l.Link.RecvMessage(ctx)
	if err == nil && msg.Type == sharedproto.TypeGenOutput {
		l.got++
		if l.got == l.n {
			l.cancel()
		}
	}
	return msg, err
}

type streamRun struct {
	res      *WholeResponse
	err      error
	donorErr error
	link     *streamLink
	donorAt  time.Time // when ServeWholeDonor returned
}

// runStream serves one whole-model request over a local relay with
// receipts. cfg.Manifest and DonorKey and the request's identity fields
// are filled in; reqLink, if set, wraps the requester's link.
func runStream(t *testing.T, session string, cfg WholeDonor, req WholeRequest, wrap func(Link) Link) streamRun {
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
	link := &streamLink{Link: donorPeer, sent: make(chan struct{}, 1)}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg.Manifest, cfg.DonorKey = nodeManifest, donorKey
	run := streamRun{link: link}
	done := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(ctx, link, cfg)
		run.donorAt = time.Now()
		done <- err
	}()
	req.Manifest, req.TemplateHash, req.SessionID, req.RelayTicket = nodeManifest, nodeHash, session, nodeTicket
	req.PromptTokens, req.RequesterKey = []uint64{1, 2, 3}, reqKey
	req.DonorID = identity.NodeID(donorKey.Public().(ed25519.PublicKey))
	if req.MaxTokens == 0 {
		req.MaxTokens = 64
	}
	req.MaxContext = 1024
	var reqLink Link = reqPeer
	if wrap != nil {
		reqLink = wrap(reqPeer)
	}
	run.res, run.err = RequestWhole(ctx, reqLink, req)
	run.donorErr = <-done
	return run
}

// emitAll returns a stream executor that emits ids, waiting gap before each.
func emitAll(ids []uint64, gap time.Duration) TokenStreamExecutorFunc {
	return func(ctx context.Context, _ string, _ []uint64, _ uint64, emit func(StreamedToken) error) error {
		for _, id := range ids {
			if gap > 0 {
				if err := waitUntil(ctx, time.Now().Add(gap)); err != nil {
					return err
				}
			}
			if err := emit(StreamedToken{ID: id}); err != nil {
				return err
			}
		}
		return nil
	}
}

func isPowerOfTwo(n int) bool { return n > 0 && n&(n-1) == 0 }

func sameTokens(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestStreamFirstFrameLeavesBeforeGeneration(t *testing.T) {
	run := runStream(t, "session-stream-01", WholeDonor{
		Execute: TokenStreamExecutorFunc(func(ctx context.Context, l string, in []uint64, max uint64, emit func(StreamedToken) error) error {
			if err := waitUntil(ctx, time.Now().Add(300*time.Millisecond)); err != nil {
				return err
			}
			return emitAll(seqTokens(3), 0)(ctx, l, in, max, emit)
		}),
		MaxBatchTokens: 8, Cadence: 20 * time.Millisecond,
	}, WholeRequest{}, nil)
	if run.err != nil || run.donorErr != nil {
		t.Fatalf("requester=%v donor=%v", run.err, run.donorErr)
	}
	if !sameTokens(run.res.OutputTokens, seqTokens(3)) {
		t.Fatalf("output = %v", run.res.OutputTokens)
	}
	if d := run.link.sends[0].Sub(run.link.inputAt); d >= 60*time.Millisecond {
		t.Fatalf("first frame left %v after gen_input, want < 60ms", d)
	}
}

func TestStreamFramesOnBeatPowerOfTwo(t *testing.T) {
	const cadence = 20 * time.Millisecond
	run := runStream(t, "session-stream-02", WholeDonor{
		Execute: emitAll(seqTokens(20), 0), MaxBatchTokens: 8, Cadence: cadence,
	}, WholeRequest{}, nil)
	if run.err != nil || run.donorErr != nil {
		t.Fatalf("requester=%v donor=%v", run.err, run.donorErr)
	}
	if !sameTokens(run.res.OutputTokens, seqTokens(20)) || run.res.Batches != 4 {
		t.Fatalf("output %v in %d frames, want 20 tokens in 4", run.res.OutputTokens, run.res.Batches)
	}
	sends := run.link.sends
	for i := 1; i < len(sends); i++ {
		if at := sends[i].Sub(sends[0]); at < time.Duration(i)*cadence-time.Millisecond {
			t.Fatalf("frame %d sent %v after the first, want >= %v", i, at, time.Duration(i)*cadence)
		}
	}
	if run.res.Receipt == nil || run.res.Receipt.Receipt.Units != 20 {
		t.Fatalf("receipt must cover the 20 real tokens: %+v", run.res.Receipt)
	}
}

func TestStreamSlowExecutorFiller(t *testing.T) {
	run := runStream(t, "session-stream-03", WholeDonor{
		Execute: emitAll(seqTokens(3), 70*time.Millisecond), MaxBatchTokens: 8, Cadence: 20 * time.Millisecond,
	}, WholeRequest{}, nil)
	if run.err != nil || run.donorErr != nil {
		t.Fatalf("requester=%v donor=%v", run.err, run.donorErr)
	}
	if !sameTokens(run.res.OutputTokens, seqTokens(3)) {
		t.Fatalf("output = %v", run.res.OutputTokens)
	}
	if !isPowerOfTwo(run.res.Batches) || run.res.Batches < 8 {
		t.Fatalf("frames = %d, want a power of two >= 8", run.res.Batches)
	}
	fillers := 0
	for _, n := range run.link.reals {
		if n == 0 {
			fillers++
		}
	}
	if fillers == 0 || len(run.link.reals) != run.res.Batches {
		t.Fatalf("real counts per frame %v: want filler frames", run.link.reals)
	}
}

func TestStreamFastExecutorQueues(t *testing.T) {
	run := runStream(t, "session-stream-04", WholeDonor{
		Execute: emitAll(seqTokens(40), 0), MaxBatchTokens: 8, Cadence: 5 * time.Millisecond,
	}, WholeRequest{}, nil)
	if run.err != nil || run.donorErr != nil {
		t.Fatalf("requester=%v donor=%v", run.err, run.donorErr)
	}
	if !sameTokens(run.res.OutputTokens, seqTokens(40)) || run.res.Batches != 8 {
		t.Fatalf("output %v in %d frames, want 40 tokens in order in 8", run.res.OutputTokens, run.res.Batches)
	}
}

func TestStreamCapEndsAtFmax(t *testing.T) {
	// The shortest accepted deadline, 8.2 s, at 50 ms gives Fmax 64 (3.2 s).
	const cadence = 50 * time.Millisecond
	var mu sync.Mutex
	execCancelled := false
	exec := TokenStreamExecutorFunc(func(ctx context.Context, _ string, _ []uint64, _ uint64, emit func(StreamedToken) error) error {
		for i := 0; ; i++ {
			if err := waitUntil(ctx, time.Now().Add(75*time.Millisecond)); err != nil {
				mu.Lock()
				execCancelled = true
				mu.Unlock()
				return err
			}
			if err := emit(StreamedToken{ID: uint64(100 + i)}); err != nil {
				return err
			}
		}
	})
	run := runStream(t, "session-stream-05", WholeDonor{Execute: exec, MaxBatchTokens: 8, Cadence: cadence},
		WholeRequest{DeadlineMs: 8200, Cadence: cadence}, nil)
	if run.err != nil || run.donorErr != nil {
		t.Fatalf("requester=%v donor=%v", run.err, run.donorErr)
	}
	if run.res.Batches != 64 {
		t.Fatalf("frames = %d, want Fmax 64", run.res.Batches)
	}
	n := len(run.res.OutputTokens)
	if n == 0 || !sameTokens(run.res.OutputTokens, seqTokens(n)) {
		t.Fatalf("output = %v", run.res.OutputTokens)
	}
	if run.res.Receipt == nil || run.res.Receipt.Receipt.Units != uint64(n) {
		t.Fatalf("receipt must cover the %d tokens sent: %+v", n, run.res.Receipt)
	}
	mu.Lock()
	defer mu.Unlock()
	if !execCancelled {
		t.Fatal("executor still running after the stream reached Fmax")
	}
}

func TestStreamRequesterCancelInFillerTail(t *testing.T) {
	const cadence = 200 * time.Millisecond
	// Generation starts after frame 0 and finishes within frame 5: frame 0
	// is filler, frames 1-4 carry 8 tokens, frame 5 the last one, and
	// frames 6-7 would be filler up to the power of two 8.
	var link *streamLink
	exec := TokenStreamExecutorFunc(func(ctx context.Context, l string, in []uint64, max uint64, emit func(StreamedToken) error) error {
		select {
		case <-link.sent:
		case <-ctx.Done():
			return ctx.Err()
		}
		return emitAll(seqTokens(33), 0)(ctx, l, in, max, emit)
	})
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-stream-06", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	_, reqKey, _ := ed25519.GenerateKey(nil)
	_, donorKey, _ := ed25519.GenerateKey(nil)
	link = &streamLink{Link: donorPeer, sent: make(chan struct{}, 1)}
	var receipts int
	donorDone := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(context.Background(), link, WholeDonor{
			Manifest: nodeManifest, Execute: exec, MaxBatchTokens: 8, Cadence: cadence, DonorKey: donorKey,
			OnReceipt: func(reciprocity.SignedReceipt) { receipts++ },
		})
		donorDone <- err
	}()
	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	var cancelledAt time.Time
	counting := &countingLink{Link: reqPeer, n: 6, cancel: func() { cancelledAt = time.Now(); cancelReq() }}
	_, err := RequestWhole(reqCtx, counting, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-stream-06", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024, RequesterKey: reqKey,
		DonorID: identity.NodeID(donorKey.Public().(ed25519.PublicKey)),
	})
	if err == nil {
		t.Fatal("cancelled requester returned output")
	}
	select {
	case derr := <-donorDone:
		if derr == nil {
			t.Fatal("donor finished normally after the requester cancelled")
		}
		if took := time.Since(cancelledAt); took > 400*time.Millisecond {
			t.Fatalf("donor stopped %v after the cancel, want within 400ms", took)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("donor kept streaming after the requester cancelled")
	}
	if receipts != 0 {
		t.Fatalf("donor recorded %d receipts after a cancel", receipts)
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if len(link.sends) >= 8 {
		t.Fatalf("donor sent all %d frames despite the cancel", len(link.sends))
	}
}

func TestStreamPartialTopKKeepsSize(t *testing.T) {
	topFor := func(id uint64) *sharedproto.TopKEntry {
		e := &sharedproto.TopKEntry{}
		for j := 0; j < 8; j++ {
			e.Tokens = append(e.Tokens, id+uint64(j)*1000)
			e.Logprobs = append(e.Logprobs, int64(-100000*j))
		}
		return e
	}
	exec := TokenStreamExecutorFunc(func(ctx context.Context, _ string, _ []uint64, _ uint64, emit func(StreamedToken) error) error {
		for i, id := range []uint64{151000, 151001, 151002, 151003} {
			tok := StreamedToken{ID: id}
			if i < 2 {
				tok.TopK = topFor(id)
			}
			if err := emit(tok); err != nil {
				return err
			}
			if err := waitUntil(ctx, time.Now().Add(15*time.Millisecond)); err != nil {
				return err
			}
		}
		return nil
	})
	run := runStream(t, "session-stream-07", WholeDonor{Execute: exec, MaxBatchTokens: 8, Cadence: 10 * time.Millisecond,
		TopKWidth: 8}, WholeRequest{}, nil)
	if run.err != nil || run.donorErr != nil {
		t.Fatalf("requester=%v donor=%v", run.err, run.donorErr)
	}
	if len(run.res.TopK) != 2 || run.res.TopK[0].Step != 0 || run.res.TopK[1].Step != 1 {
		t.Fatalf("response top-k = %+v, want steps 0 and 1", run.res.TopK)
	}
	pads, enc := run.link.padTo, run.link.encoded
	for i := range pads {
		if pads[i] != pads[0] || pads[i] < enc[i] {
			t.Fatalf("frame PadTo %v encoded %v: want one floor that fits every frame", pads, enc)
		}
	}
}

func TestStreamExecutorErrorMidStream(t *testing.T) {
	var receipts int
	exec := TokenStreamExecutorFunc(func(ctx context.Context, _ string, _ []uint64, _ uint64, emit func(StreamedToken) error) error {
		if err := emit(StreamedToken{ID: 100}); err != nil {
			return err
		}
		if err := waitUntil(ctx, time.Now().Add(50*time.Millisecond)); err != nil {
			return err
		}
		return errors.New("executor out of memory")
	})
	run := runStream(t, "session-stream-08", WholeDonor{Execute: exec, MaxBatchTokens: 8, Cadence: 10 * time.Millisecond,
		OnReceipt: func(reciprocity.SignedReceipt) { receipts++ }}, WholeRequest{}, nil)
	if !errors.Is(run.err, ErrProtocol) || !strings.Contains(run.err.Error(), string(sharedproto.ErrCodeMemoryExceeded)) {
		t.Fatalf("requester error = %v, want the executor's memory_exceeded", run.err)
	}
	if run.res != nil || run.donorErr == nil || receipts != 0 {
		t.Fatalf("res=%v donorErr=%v receipts=%d: want no output and no receipt", run.res, run.donorErr, receipts)
	}
}

// sframe builds a stream frame with the given real tokens in slots slots.
func sframe(from uint64, real []uint64, slots int, done bool, outLen uint64, topk ...sharedproto.TopKEntry) *sharedproto.Message {
	toks := make([]uint64, slots)
	copy(toks, real)
	return &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: "lease-node-pad1",
		StepRange: sharedproto.StepRange{From: from, To: from + uint64(len(real))},
		Tokens:    toks, Done: done, OutLen: outLen, TopK: topk}
}

func repeatFrame(m *sharedproto.Message, n int) []*sharedproto.Message {
	out := make([]*sharedproto.Message, n)
	for i := range out {
		out[i] = m
	}
	return out
}

func TestRequesterRejectsBadStream(t *testing.T) {
	top1 := sharedproto.TopKEntry{Step: 1, Tokens: []uint64{5}, Logprobs: []int64{-1}}
	badFiller := sframe(0, []uint64{7}, 8, true, 1)
	badFiller.Tokens[5] = 9
	big := make([]uint64, 65)
	for i := range big {
		big[i] = uint64(100 + i)
	}
	cases := map[string]struct {
		frames   []*sharedproto.Message
		deadline uint64
	}{
		"slot count change":            {frames: []*sharedproto.Message{sframe(0, []uint64{7}, 8, false, 0), sframe(1, []uint64{8}, 16, true, 2)}},
		"too few slots":                {frames: []*sharedproto.Message{sframe(0, []uint64{7, 8}, 4, true, 2)}},
		"non-zero filler":              {frames: []*sharedproto.Message{badFiller}},
		"step gap":                     {frames: []*sharedproto.Message{sframe(0, []uint64{7}, 8, false, 0), sframe(2, []uint64{8}, 8, true, 3)}},
		"top-k outside the real steps": {frames: []*sharedproto.Message{sframe(0, []uint64{7}, 8, true, 1, top1)}},
		"count not a power of two": {frames: []*sharedproto.Message{sframe(0, []uint64{7}, 8, false, 0),
			sframe(1, nil, 8, false, 0), sframe(1, nil, 8, true, 1)}},
		// 8.2 s gives Fmax 64: a 65th frame is one too many.
		"count above Fmax": {frames: append(append([]*sharedproto.Message{sframe(0, []uint64{7}, 8, false, 0)},
			repeatFrame(sframe(1, nil, 8, false, 0), 63)...), sframe(1, nil, 8, true, 1)), deadline: 8200},
		"out_len not the real total": {frames: []*sharedproto.Message{sframe(0, []uint64{7, 8}, 8, true, 1)}},
		"out_len above the grant":    {frames: []*sharedproto.Message{sframe(0, big, 128, true, 65)}},
	}
	for name, c := range cases {
		res, err := RequestWhole(context.Background(), &scriptLink{frames: c.frames}, WholeRequest{
			Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-pad1", RelayTicket: nodeTicket,
			PromptTokens: []uint64{1}, MaxTokens: 512, MaxContext: 1024, DeadlineMs: c.deadline,
		})
		if !errors.Is(err, ErrProtocol) || res != nil {
			t.Errorf("%s: res=%v err=%v, want ErrProtocol and no output", name, res, err)
		}
	}
	res, err := RequestWhole(context.Background(), &scriptLink{frames: []*sharedproto.Message{
		sframe(0, []uint64{7, 8, 9}, 8, false, 0), sframe(3, nil, 8, true, 3)}}, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-pad1", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024,
	})
	if err != nil || !sameTokens(res.OutputTokens, []uint64{7, 8, 9}) || res.Batches != 2 {
		t.Fatalf("valid stream: res=%+v err=%v", res, err)
	}
}

func TestFmaxFor(t *testing.T) {
	for _, c := range []struct {
		deadline uint64
		cadence  time.Duration
		want     int
	}{
		{60000, 50 * time.Millisecond, 1024},
		{5080, 10 * time.Millisecond, 8},
		{1000, 50 * time.Millisecond, 1},
	} {
		if got := fmaxFor(c.deadline, c.cadence); got != c.want {
			t.Errorf("fmaxFor(%d, %v) = %d, want %d", c.deadline, c.cadence, got, c.want)
		}
	}
}

// failLink fails the test if the requester touches the network.
type failLink struct{ t *testing.T }

func (l failLink) SendMessage(context.Context, *sharedproto.Message) error {
	l.t.Error("requester sent a message")
	return errors.New("unexpected send")
}

func (l failLink) RecvMessage(context.Context) (*sharedproto.Message, error) {
	l.t.Error("requester received a message")
	return nil, errors.New("unexpected receive")
}

func TestRequesterRejectsDeadlineTooShortToStream(t *testing.T) {
	_, err := RequestWhole(context.Background(), failLink{t}, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-short1", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024, DeadlineMs: 5000,
	})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("err = %v, want ErrInvalidConfig for a 5 s deadline", err)
	}
}

// offerLink delivers one gen_offer and records what the donor sends.
type offerLink struct {
	offer *sharedproto.Message
	sent  []*sharedproto.Message
	n     int
}

func (l *offerLink) SendMessage(_ context.Context, msg *sharedproto.Message) error {
	l.sent = append(l.sent, msg)
	return nil
}

func (l *offerLink) RecvMessage(context.Context) (*sharedproto.Message, error) {
	l.n++
	if l.n == 1 {
		return l.offer, nil
	}
	return nil, errors.New("no more messages")
}

func TestDonorDeclinesDeadlineTooShortToStream(t *testing.T) {
	link := &offerLink{offer: &sharedproto.Message{Type: sharedproto.TypeGenOffer, Man: nodeManifest, Req: "req-0123456789abcdef",
		MaxTokens: 32, MaxContext: 1024, DeadlineMs: 5000, Session: "session-node-short2", RelayTicket: nodeTicket}}
	admitted := false
	_, err := ServeWholeDonor(context.Background(), link, WholeDonor{
		Manifest: nodeManifest,
		Admit: func(*sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode) {
			admitted = true
			return &DonorGrant{LeaseID: "lease-node-short2", MaxTokens: 32, ContextLen: 1024}, ""
		},
		Execute: emitAll(seqTokens(3), 0),
	})
	if !errors.Is(err, ErrDeclined) || admitted || len(link.sent) != 1 || link.sent[0].Type != sharedproto.TypeGenDecline {
		t.Fatalf("err=%v admitted=%v sent=%v: want a gen_decline before admission", err, admitted, link.sent)
	}
}

// The requester's deadline bounds getting the input to the donor; the
// stream that follows has its own budget (Fmax beats plus the margin), so
// a queue wait or slow discovery cannot cut off a stream the donor sized
// from deadline_ms.
func TestRequesterOutputOutlivesInputDeadline(t *testing.T) {
	const cadence = 10 * time.Millisecond
	run := runStream(t, "session-stream-09", WholeDonor{
		Execute: emitAll(seqTokens(3), 70*time.Millisecond), MaxBatchTokens: 8, Cadence: cadence,
	}, WholeRequest{DeadlineMs: 8200, Cadence: cadence, InputBy: time.Now().Add(150 * time.Millisecond)}, nil)
	if run.err != nil || run.donorErr != nil {
		t.Fatalf("requester=%v donor=%v", run.err, run.donorErr)
	}
	if !sameTokens(run.res.OutputTokens, seqTokens(3)) || run.res.Receipt == nil {
		t.Fatalf("output %v receipt %v", run.res.OutputTokens, run.res.Receipt != nil)
	}
	last := run.link.sends[len(run.link.sends)-1]
	if last.Sub(run.link.inputAt) < 150*time.Millisecond {
		t.Fatalf("stream ended %v after input: test needs it to outlast InputBy", last.Sub(run.link.inputAt))
	}
	// InputBy already passed: nothing is offered.
	_, err := RequestWhole(context.Background(), failLink{t}, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-late1", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 64, MaxContext: 1024, InputBy: time.Now().Add(-time.Second),
	})
	if err == nil {
		t.Fatal("request past InputBy went ahead")
	}
}
