package sharedrequester

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// errStandbyDropped is why the set-up of an unwanted chain ends.
var errStandbyDropped = errors.New("sharedrequester: standby chain dropped")

const (
	// standbyHold is how long a chain waits for its message. It holds a place on
	// every donor, so not long.
	standbyHold = time.Minute
	// standbySetup bounds setting one up.
	standbySetup = time.Minute
	// standbyFinish is how long a drop waits for a set-up under way.
	standbyFinish = 5 * time.Second
)

// standbyChains holds at most one chain set up before its message was sent.
type standbyChains struct {
	mu     sync.Mutex
	cur    *standbyChain
	closed bool
	hold   time.Duration // tests shorten standbyHold
}

// standbyChain belongs to whoever removed it from standbyChains.cur.
type standbyChain struct {
	chat, model, template string
	maxTokens, deadlineMs uint64
	sampling              Sampling
	stop                  context.CancelCauseFunc // ends the set-up
	ready                 chan struct{}           // closed when the set-up has ended
	expire                *time.Timer

	// Set before ready closes. chain is nil if the set-up failed.
	chain *openedChain
	ask   plannedAsk
	leave func()
}

// drop stops the chain's donors and releases its route. It is for a chain that
// was not run, and does nothing on nil.
func (c *standbyChain) drop() {
	if c == nil {
		return
	}
	// Let the set-up finish: only a donor that has answered can be told to
	// stop. Do not wait long for one that hangs.
	select {
	case <-c.ready:
	case <-time.After(standbyFinish):
		c.stop(errStandbyDropped)
		<-c.ready
	}
	if c.chain != nil {
		c.chain.close(context.Background(), sharedproto.CancelUnused)
		c.leave()
	}
}

func (s *standbyChains) remove(c *standbyChain) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != c {
		return false
	}
	s.cur = nil
	return true
}

func (s *standbyChains) close() {
	s.mu.Lock()
	c := s.cur
	s.cur, s.closed = nil, true
	s.mu.Unlock()
	if c != nil {
		c.expire.Stop()
		c.drop()
	}
}

// take returns the waiting chain if it suits req, once it is set up. Any other
// is dropped first, because req may need its donors. The caller closes what it
// gets by running it or by drop.
func (s *standbyChains) take(ctx context.Context, req PlannedRequest, maxTokens, deadlineMs uint64) *standbyChain {
	s.mu.Lock()
	c := s.cur
	s.cur = nil
	s.mu.Unlock()
	if c == nil {
		return nil
	}
	c.expire.Stop()
	// The seed is as random when chosen beforehand.
	sampling := req.Sampling
	sampling.Seed = c.sampling.Seed
	if c.chat != chatID(req) || c.model != req.Model.Manifest || c.template != req.TemplateHash ||
		c.maxTokens != maxTokens || c.deadlineMs != deadlineMs || c.sampling != sampling {
		c.drop()
		return nil
	}
	select {
	case <-c.ready:
	default:
		if req.OnConnect != nil {
			req.OnConnect()
		}
	}
	select {
	case <-c.ready:
	case <-ctx.Done():
		c.drop()
		return nil
	}
	if c.chain == nil {
		return nil
	}
	return c
}

func takesStandby(stages []plannedHop) bool {
	return !slices.ContainsFunc(stages, func(h plannedHop) bool {
		return !strings.Contains(h.ann.Hint.CapsClass, sharedproto.StandbyCaps)
	})
}

// chatID names a chat on one model, "" if req names no chat.
func chatID(req PlannedRequest) string {
	if req.Chat == "" {
		return ""
	}
	return req.Chat + " " + req.Model.Manifest
}

// PrepareChain starts setting up a chain for a message that is still being
// typed, so that its reply does not wait for one. The request that follows uses
// it if it asks for the same things; req's prompt is ignored. It never waits in
// line for a donor, and gives the chain up after a minute.
func (s *Service) PrepareChain(req PlannedRequest) error {
	req.PromptTokens = []uint64{0} // stands in for the message
	maxTokens, deadlineMs, err := s.validatePlanned(req)
	if err != nil {
		return err
	}
	base, stop := context.WithCancelCause(context.Background())
	c := &standbyChain{chat: chatID(req), model: req.Model.Manifest, template: req.TemplateHash,
		maxTokens: maxTokens, deadlineMs: deadlineMs, sampling: req.Sampling,
		stop: stop, ready: make(chan struct{})}
	q := &s.standby
	q.mu.Lock()
	defer q.mu.Unlock()
	// One at a time: what already waits is as good, or for another chat that
	// the next request drops.
	if q.closed || q.cur != nil {
		stop(nil)
		return nil
	}
	q.cur = c
	hold := q.hold
	if hold == 0 {
		hold = standbyHold
	}
	c.expire = time.AfterFunc(hold, func() {
		if q.remove(c) {
			c.drop()
		}
	})
	go s.setUpStandby(base, c, req, maxTokens, deadlineMs)
	return nil
}

func (s *Service) setUpStandby(ctx context.Context, c *standbyChain, req PlannedRequest, maxTokens, deadlineMs uint64) {
	ctx, done := context.WithTimeout(ctx, standbySetup)
	ok := false
	defer func() {
		done()
		c.stop(nil)
		close(c.ready)
		// Nothing to wait for: let the next message being typed try again.
		if !ok && s.standby.remove(c) {
			c.expire.Stop()
		}
	}()
	// An earlier reply's filler may hold the donors this one needs.
	s.tails.cut(ctx)
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	chatKey, again := s.chats.open(c.chat, now())
	defer clear(chatKey)
	ask, err := s.fetchPlannedRoute(ctx, req.Model, "", "", s.avoid.list(now()), again, now().UTC())
	if err != nil {
		return
	}
	leave := func() { s.leavePlannedTicket(ask.trackerURL, req.Model.Manifest, ask.ticket) }
	// A donor that does not know of standby chains would take a dropped one for
	// a failure.
	if len(ask.stages) == 0 || !takesStandby(ask.stages) {
		leave()
		return
	}
	chainReq := plannedChainRequest(req, ask.stages, maxTokens, deadlineMs)
	if len(chatKey) > 0 && keepsChats(ask.stages) {
		chainReq.ChatKey = slices.Clone(chatKey)
	}
	if s.checkChain(chainReq) != nil {
		leave()
		return
	}
	chain, err := s.openChain(ctx, chainReq)
	if err != nil {
		leave()
		return
	}
	c.chain, c.ask, c.leave, ok = chain, ask, leave, true
}
