package sharednode

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	// minStreamSlots is the smallest number of token slots per output frame.
	minStreamSlots = 8
	// streamDeadlineMargin is the part of the request deadline left for
	// prompt processing and the receipt exchange; the stream gets the rest.
	streamDeadlineMargin = 5 * time.Second
	// minStreamBudget is the least stream time a whole-model deadline must
	// leave after the margin: a deadline of at least 8.2 s. Shorter
	// deadlines are refused up front, before any lease or generation.
	minStreamBudget = 3200 * time.Millisecond
	// minPollWait is the shortest wait for the between-frame cancel check.
	minPollWait = 20 * time.Millisecond
)

var errBadExecutorOutput = errors.New("sharednode: invalid executor output tensor")

// fmaxFor is the most output frames a stream may take: the largest power of
// two whose frames fit, at cadence, in the deadline less a margin; at most
// maxOutputFrames and at least 1. Both peers derive it from the offer's
// deadline_ms.
func fmaxFor(deadlineMs uint64, cadence time.Duration) int {
	if cadence <= 0 {
		cadence = sharedflow.DefaultBatchCadence
	}
	budget := time.Duration(min(deadlineMs, sharedproto.MaxDeadlineMs))*time.Millisecond - streamDeadlineMargin
	f := 1
	for f < maxOutputFrames && time.Duration(2*f)*cadence <= budget {
		f *= 2
	}
	return f
}

// WholeDeadlineOK reports whether a whole-model deadline leaves room to
// stream output (at least minStreamBudget after the margin).
func WholeDeadlineOK(deadlineMs uint64) bool {
	return deadlineMs <= sharedproto.MaxDeadlineMs &&
		time.Duration(deadlineMs)*time.Millisecond-streamDeadlineMargin >= minStreamBudget
}

func isPow2(n int) bool { return n > 0 && n&(n-1) == 0 }

// tokenQueue carries tokens from the executor goroutine to the sender.
type tokenQueue struct {
	mu       sync.Mutex
	toks     []StreamedToken
	emitted  uint64
	max      uint64
	finished bool
	err      error
}

func (q *tokenQueue) push(tok StreamedToken) error {
	if tok.ID > math.MaxUint32 {
		return errBadExecutorOutput
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.finished {
		return errBadExecutorOutput
	}
	if q.emitted >= q.max {
		return errBadExecutorOutput
	}
	q.emitted++
	q.toks = append(q.toks, tok)
	return nil
}

func (q *tokenQueue) finish(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.finished, q.err = true, err
}

// take removes up to n tokens. drained reports that the executor finished
// without error and nothing is left; err is the executor's error, if any.
func (q *tokenQueue) take(n int) (batch []StreamedToken, drained bool, total uint64, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	k := min(n, len(q.toks))
	batch = append([]StreamedToken(nil), q.toks[:k]...)
	q.toks = q.toks[k:]
	if q.finished && q.err != nil {
		return batch, false, q.emitted, q.err
	}
	return batch, q.finished && len(q.toks) == 0, q.emitted, nil
}

// runExecutor runs exec and feeds its tokens into q. A whole-output
// executor's tokens enter the queue when it returns.
func runExecutor(ctx context.Context, exec TokenExecutor, lease string, input []uint64, maxTokens uint64, q *tokenQueue) {
	var err error
	switch e := exec.(type) {
	case TokenStreamExecutor:
		err = e.StreamSharedTokens(ctx, lease, input, maxTokens, q.push)
	case TokenLogprobExecutor:
		var out TokenLogprobOutput
		out, err = e.ExecuteSharedTokensLogprobs(ctx, lease, input, maxTokens)
		if err == nil {
			err = pushWhole(q, out.Tokens, out.TopK)
		}
	default:
		var ids []uint64
		ids, err = exec.ExecuteSharedTokens(ctx, lease, input, maxTokens)
		if err == nil {
			err = pushWhole(q, ids, nil)
		}
	}
	q.finish(err)
}

func pushWhole(q *tokenQueue, ids []uint64, topk []sharedproto.TopKEntry) error {
	topk, err := normalizeExecutorTopK(topk, uint64(len(ids)))
	if err != nil {
		return errBadExecutorOutput
	}
	byStep := make(map[uint64]sharedproto.TopKEntry, len(topk))
	for _, e := range topk {
		byStep[e.Step] = e
	}
	for i, id := range ids {
		tok := StreamedToken{ID: id}
		if e, ok := byStep[uint64(i)]; ok {
			tok.TopK = &e
		}
		if err := q.push(tok); err != nil {
			return err
		}
	}
	return nil
}

// frameTopK returns tok's top-k entry for step, limited to k alternatives,
// or nil when there is none or it is invalid: a step without top-k is sent
// without it.
func frameTopK(tok StreamedToken, step uint64, k int) *sharedproto.TopKEntry {
	if k <= 0 || tok.TopK == nil {
		return nil
	}
	n := min(len(tok.TopK.Tokens), len(tok.TopK.Logprobs), k)
	e := sharedproto.TopKEntry{Step: step, Tokens: append([]uint64(nil), tok.TopK.Tokens[:n]...),
		Logprobs: append([]int64(nil), tok.TopK.Logprobs[:n]...)}
	if validateTopKEntry(e) != nil {
		return nil
	}
	return &e
}

// streamFrameFloor is the encoded size of the largest possible frame of
// slots token slots with k top-k alternatives per real step. Every frame
// is sealed padded to at least this size, so the wire size does not depend
// on how much of a frame is real or what it holds.
func streamFrameFloor(lease string, slots, k int) (int, error) {
	// Steps stay below 2^16 (grants are at most MaxTokensPerFrame), so the
	// highest step range has the widest step encoding.
	to := uint64(math.MaxUint16)
	msg := &sharedproto.Message{Type: sharedproto.TypeGenOutput, Lease: lease,
		StepRange: sharedproto.StepRange{From: to - uint64(slots), To: to},
		Tokens:    make([]uint64, slots), Done: true, OutLen: to}
	return worstCaseOutputSize(msg, k)
}

type streamResult struct {
	output []uint64
	topk   []sharedproto.TopKEntry
	frames int
}

// streamOutput runs the executor and sends its output as a steady stream:
// frame i leaves at start + i*cadence with exactly slots token slots, real
// tokens first and filler (token 0) after. Once the executor has finished
// and its tokens are sent, filler frames continue until the frame count is
// a power of two; the last is done. At fmax frames the executor is stopped
// and the stream ends with what was sent.
func streamOutput(ctx context.Context, link Link, cfg WholeDonor, lease string, input []uint64, maxTokens uint64, deadlineMs uint64) (*streamResult, error) {
	cadence := cfg.Cadence
	if cadence <= 0 {
		cadence = sharedflow.DefaultBatchCadence
	}
	k := min(max(cfg.TopKWidth, 0), maxFrameTopKEntries)
	slots := cfg.MaxBatchTokens
	if slots <= 0 {
		slots = DefaultMaxBatchTokens
	}
	slots = max(slots, minStreamSlots)
	if k > 0 {
		slots = min(slots, maxFrameTopKEntries)
	}
	slots = min(slots, sharedflow.MaxBatchTokensLimit)
	fmax := fmaxFor(deadlineMs, cadence)
	floor, err := streamFrameFloor(lease, slots, k)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	fail := func(code sharedproto.ErrorCode, err error) (*streamResult, error) {
		sendBestEffort(ctx, link, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: lease, Code: code})
		return nil, err
	}

	start := time.Now()
	q := &tokenQueue{max: maxTokens}
	execCtx, stopExec := context.WithCancel(ctx)
	execDone := make(chan struct{})
	go func() {
		defer close(execDone)
		runExecutor(execCtx, cfg.Execute, lease, append([]uint64(nil), input...), maxTokens, q)
	}()
	defer func() {
		stopExec()
		<-execDone
	}()

	poller, _ := link.(Poller)
	res := &streamResult{}
	var step uint64
	for i := 0; ; i++ {
		if err := waitUntil(ctx, start.Add(time.Duration(i)*cadence)); err != nil {
			return fail(sharedproto.ErrCodeCancelled, err)
		}
		batch, drained, emitted, execErr := q.take(slots)
		if execErr != nil {
			code := sharedproto.ErrCodeBadTensor
			if !errors.Is(execErr, errBadExecutorOutput) {
				code = defaultErrorCode(execErr)
				if cfg.ErrorCode != nil {
					code = cfg.ErrorCode(execErr)
				}
				if code == "" {
					code = sharedproto.ErrCodeCap
				}
			}
			return fail(code, fmt.Errorf("%w: executor: %s", ErrProtocol, code))
		}
		if drained && emitted == 0 {
			return fail(sharedproto.ErrCodeBadTensor, fmt.Errorf("%w: empty output", ErrProtocol))
		}
		last := i+1 == fmax || (drained && isPow2(i+1))
		if last && len(res.output)+len(batch) == 0 {
			return fail(sharedproto.ErrCodeTimeout, fmt.Errorf("%w: no output within the stream", ErrProtocol))
		}
		if last {
			stopExec()
		}
		msg := &sharedproto.Message{
			Type: sharedproto.TypeGenOutput, Lease: lease,
			StepRange: sharedproto.StepRange{From: step, To: step + uint64(len(batch))},
			Tokens:    make([]uint64, slots), Done: last,
		}
		for j, tok := range batch {
			msg.Tokens[j] = tok.ID
			if e := frameTopK(tok, step+uint64(j), k); e != nil {
				msg.TopK = append(msg.TopK, *e)
			}
		}
		if last {
			msg.OutLen = uint64(len(res.output) + len(batch))
		}
		raw, err := sharedproto.Encode(msg)
		if err != nil {
			return fail(sharedproto.ErrCodeBadTensor, fmt.Errorf("%w: encode gen_output: %v", ErrProtocol, err))
		}
		msg.PadTo = max(floor, len(raw))
		// A frame send is never cut off by cancellation: a sealed frame that
		// is not delivered breaks the encrypted stream's sequence, and the
		// requester could then not even read the gen_error.
		if err := sendDetached(ctx, link, msg); err != nil {
			return nil, fmt.Errorf("%w: send gen_output: %v", ErrProtocol, err)
		}
		for _, tok := range batch {
			res.output = append(res.output, tok.ID)
		}
		for _, e := range msg.TopK {
			res.topk = append(res.topk, cloneTopKEntry(e))
		}
		res.frames = i + 1
		step = msg.StepRange.To
		if last {
			return res, nil
		}
		// Check for a gen_cancel without waiting for one, on the same relay
		// connection as the uploads, and give up the check by the next beat.
		if poller == nil {
			continue
		}
		wait := max(time.Until(start.Add(time.Duration(i+1)*cadence)), minPollWait)
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(wait, 2*time.Second))
		got, err := poller.PollMessage(pctx)
		timedOut := pctx.Err() != nil
		cancel()
		switch {
		case err != nil && timedOut:
		case err != nil:
			return nil, fmt.Errorf("%w: check during output: %v", ErrProtocol, err)
		case got == nil:
		case got.Type == sharedproto.TypeGenCancel:
			return nil, fmt.Errorf("%w: requester cancelled", ErrProtocol)
		default:
			return nil, fmt.Errorf("%w: unexpected %s during output", ErrProtocol, got.Type)
		}
	}
}
