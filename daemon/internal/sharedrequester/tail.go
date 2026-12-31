package sharedrequester

import (
	"context"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
)

// tailCutWait bounds how long a new request waits for the donors of an earlier
// one, whose filler it has cut, to finish.
const tailCutWait = 5 * time.Second

// chainTails are the chains that go on with filler after their reply was
// returned. The next request ends them, because it may need the same donors.
type chainTails struct {
	mu     sync.Mutex
	open   map[*chainTail]struct{}
	closed bool // no filler from now on
}

type chainTail struct {
	once   sync.Once
	finish chan struct{} // closed to end the filler
	done   chan struct{} // closed when the chain has ended
}

func (t *chainTail) end() { t.once.Do(func() { close(t.finish) }) }

func (t *chainTails) add(tail *chainTail) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.open == nil {
		t.open = map[*chainTail]struct{}{}
	}
	t.open[tail] = struct{}{}
	if t.closed {
		tail.end()
	}
}

func (t *chainTails) remove(tail *chainTail) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.open, tail)
}

// cut ends the filler of every open chain and waits a short while for them.
func (t *chainTails) cut(ctx context.Context) {
	t.mu.Lock()
	open := make([]*chainTail, 0, len(t.open))
	for tail := range t.open {
		open = append(open, tail)
	}
	t.mu.Unlock()
	if len(open) == 0 {
		return
	}
	for _, tail := range open {
		tail.end()
	}
	limit := time.After(tailCutWait)
	for _, tail := range open {
		select {
		case <-tail.done:
		case <-limit:
			return
		case <-ctx.Done():
			return
		}
	}
}

// EndTails ends the filler of the replies already returned, and of any returned
// later, and waits a short while for their donors. Call it before the process
// exits: a donor that hears nothing stays held.
func (s *Service) EndTails(ctx context.Context) {
	s.tails.mu.Lock()
	s.tails.closed = true
	s.tails.mu.Unlock()
	s.standby.close()
	s.tails.cut(ctx)
}

// requestWithTail runs req and returns once the reply is complete. early reports
// that the chain is still sending filler then. In that case ctx no longer ends
// it, its receipts are applied when it closes, and leave is called after that.
func (s *Service) requestWithTail(ctx context.Context, req ChainRequest, leave func()) (resp *PipelineResponse, early bool, err error) {
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	unlink := context.AfterFunc(ctx, cancel)
	tail := &chainTail{finish: make(chan struct{}), done: make(chan struct{})}
	replied := make(chan *PipelineResponse, 1)
	req.Finish = tail.finish
	req.OnEnd = func(tokens []uint64, timing *ChainTiming) {
		if !unlink() {
			return // the caller has given up
		}
		r := &PipelineResponse{Manifest: req.Manifest, OutputTokens: tokens, Timing: timing}
		for _, route := range req.Routes {
			r.Stages = append(r.Stages, PipelineStageResult{Stage: sharednode.ChainStage, DonorID: route.DonorID, Attempts: 1})
		}
		s.tails.add(tail)
		replied <- r
	}
	type result struct {
		resp *PipelineResponse
		err  error
	}
	ended := make(chan result, 1)
	go func() {
		defer cancel()
		r, err := s.RequestChainShared(run, req)
		ended <- result{r, err}
		close(tail.done)
	}()
	complete := func(r *PipelineResponse) (*PipelineResponse, bool, error) {
		go func() {
			<-tail.done
			leave()
			s.tails.remove(tail)
		}()
		return r, true, nil
	}
	select {
	case r := <-replied:
		return complete(r)
	case r := <-ended:
		select {
		case whole := <-replied: // what failed since does not concern the reply
			return complete(whole)
		default:
			return r.resp, false, r.err
		}
	}
}
