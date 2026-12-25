package sharedrequester

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
)

// posts counts the frames that each side of each session gives the relay.
type posts struct {
	next http.RoundTripper
	mu   sync.Mutex
	n    map[string]int
}

func (p *posts) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && req.ContentLength != 0 {
		p.mu.Lock()
		p.n[req.Header.Get(sharednet.HeaderSession)+" "+req.Header.Get(sharednet.HeaderRole)]++
		p.mu.Unlock()
	}
	return p.next.RoundTrip(req)
}

func newPacedTest(t *testing.T, tokens int, longest uint64) (*chainTest, *posts) {
	c := newChainTest(t, 3)
	for _, d := range c.donors {
		d.worker.Pacer = &chain.Pacer{}
	}
	c.req.PromptTokens, c.req.MaxTokens, c.req.DeadlineMs = nil, longest, 120000
	for i := range tokens {
		c.req.PromptTokens = append(c.req.PromptTokens, uint64(100+i))
	}
	p := &posts{next: c.client.Transport, n: map[string]int{}}
	c.client.Transport = p
	return c, p
}

// Whoever counts the messages of a reply learns no more than its size class.
func TestRequestChainHidesTheLengthOfAReply(t *testing.T) {
	seen := map[int][]int{}
	for _, tokens := range []int{3, 20} {
		c, p := newPacedTest(t, tokens, 1024)
		var ended time.Time
		c.req.OnEnd = func(got []uint64, timing *ChainTiming) {
			if ended = time.Now(); !slices.Equal(got, c.req.PromptTokens) || timing == nil {
				t.Errorf("ended with %v, %+v", got, timing)
			}
		}
		resp, err := c.run()
		if err != nil || !slices.Equal(resp.OutputTokens, c.req.PromptTokens) || len(resp.Stages) != 3 {
			t.Fatalf("%d tokens: %+v, %v", tokens, resp, err)
		}
		if ended.IsZero() || time.Since(ended) < 10*time.Millisecond {
			t.Errorf("%d tokens: the end was not reported early", tokens)
		}
		for i, err := range c.stopped() {
			if err != nil {
				t.Errorf("%d tokens: donor %d: %v", tokens, i, err)
			}
		}
		p.mu.Lock()
		seen[tokens] = slices.Sorted(maps.Values(p.n))
		p.mu.Unlock()
	}
	// How a connection closes, after the filler, can take a frame more or less.
	if !slices.EqualFunc(seen[3], seen[20], func(a, b int) bool { return max(a, b)-min(a, b) <= 1 }) {
		t.Errorf("frames per session: 3 tokens %v, 20 tokens %v", seen[3], seen[20])
	}
}

func TestRequestChainFinishCutsFiller(t *testing.T) {
	c, _ := newPacedTest(t, 70, 1024) // looks like 128 passes
	finish, ended := make(chan struct{}), time.Time{}
	c.req.Finish = finish
	c.req.MaxContext = 128
	c.req.OnEnd = func([]uint64, *ChainTiming) { ended = time.Now(); close(finish) }
	resp, err := c.run()
	if err != nil || len(resp.Stages) != 3 {
		t.Fatalf("%+v, %v", resp, err)
	}
	if d := time.Since(ended); d > 250*time.Millisecond {
		t.Errorf("closing took %v", d)
	}
	for i, err := range c.stopped() {
		if err != nil {
			t.Errorf("donor %d: %v", i, err)
		}
	}
}

// The caller has its reply while the chain goes on. A caller that leaves then
// does not end the chain, and the next request does.
func TestRequestWithTail(t *testing.T) {
	c, _ := newPacedTest(t, 40, 1024)
	c.serve()
	ctx, cancel := context.WithCancel(context.Background())
	left := make(chan struct{})
	resp, early, err := c.svc.requestWithTail(ctx, c.req, func() { close(left) })
	if err != nil || !early || !slices.Equal(resp.OutputTokens, c.req.PromptTokens) || len(resp.Stages) != 3 {
		t.Fatalf("%+v, %v, %v", resp, early, err)
	}
	cancel()
	select {
	case <-left:
		t.Fatal("the chain ended with its reply")
	case <-time.After(20 * time.Millisecond):
	}
	c.svc.EndTails(context.Background())
	select {
	case <-left:
	case <-time.After(time.Second):
		t.Fatal("the chain did not end")
	}
	for i, err := range c.stopped() {
		if err != nil {
			t.Errorf("donor %d: %v", i, err)
		}
	}
}

func TestEndTailsAlsoEndsATailAddedLater(t *testing.T) {
	s := &Service{}
	s.EndTails(context.Background())
	tail := &chainTail{finish: make(chan struct{}), done: make(chan struct{})}
	s.tails.add(tail)
	select {
	case <-tail.finish:
	default:
		t.Error("a tail added after the end goes on")
	}
}
