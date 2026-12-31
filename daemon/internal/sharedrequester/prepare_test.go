package sharedrequester

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

const standbyTicket = "0123456789abcdef0123456789abcdef"

// newStandbyTest is a two-donor chain that the tracker offers as often as asked.
func newStandbyTest(t *testing.T) (*plannedHarness, *plannedTracker, PlannedRequest) {
	t.Helper()
	h := newPlannedHarness(t, 2, nil)
	h.caps = []string{"cpu-small:standby", "cpu-small:standby:warm"}
	now := time.Now().UTC()
	answer := tracker.ChainResponse{
		Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(0, 0, 4, now), h.hint(1, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: standbyTicket,
	}
	tr := newPlannedTracker(t)
	tr.responses = []tracker.ChainResponse{answer, answer, answer}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	return h, tr, PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{11, 22, 33},
		MaxTokens: 16, DeadlineMs: 30000, Chat: "chat-1",
	}
}

func (p *plannedTracker) counts() (asked, left int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.chainCalls), len(p.leaveCalls)
}

// standbyReady waits for the chain being set up.
func standbyReady(t *testing.T, s *Service) {
	t.Helper()
	s.standby.mu.Lock()
	c := s.standby.cur
	s.standby.mu.Unlock()
	if c == nil {
		t.Fatal("nothing is being set up")
	}
	select {
	case <-c.ready:
	case <-time.After(10 * time.Second):
		t.Fatal("the chain was not set up")
	}
	if c.chain == nil {
		t.Fatal("the set-up failed")
	}
}

func TestPreparedChainRunsTheReply(t *testing.T) {
	h, tr, req := newStandbyTest(t)
	typed := req
	typed.PromptTokens = nil
	if err := h.svc.PrepareChain(typed); err != nil {
		t.Fatal(err)
	}
	standbyReady(t, h.svc)
	// A second call while one waits sets up nothing more.
	if err := h.svc.PrepareChain(typed); err != nil {
		t.Fatal(err)
	}
	connects := 0
	req.OnConnect = func() { connects++ }
	resp, err := h.svc.RequestPlannedChain(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.OutputTokens, req.PromptTokens) || len(resp.Stages) != 2 || connects != 1 {
		t.Fatalf("tokens %v, %d stages, %d connects", resp.OutputTokens, len(resp.Stages), connects)
	}
	if tm := resp.Timing; tm == nil || !tm.Prepared || tm.OfferMs != 0 || tm.SetupMs != 0 {
		t.Fatalf("timing = %+v", tm)
	}
	for i, err := range h.wait() {
		if err != nil || !h.workers[i].Closed() {
			t.Errorf("donor %d: %v", i, err)
		}
	}
	h.svc.tails.cut(context.Background())
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		asked, left := tr.counts()
		if asked != 1 {
			t.Fatalf("the tracker was asked %d times", asked)
		}
		if left == 1 {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("%d routes released", left)
		}
	}
}

func TestPreparedChainIsDroppedWhenUnused(t *testing.T) {
	h, tr, req := newStandbyTest(t)
	h.svc.standby.hold = 300 * time.Millisecond
	if err := h.svc.PrepareChain(req); err != nil {
		t.Fatal(err)
	}
	checkDropped(t, h)
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if _, left := tr.counts(); left == 1 {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the route was not released")
		}
	}
	h.svc.standby.mu.Lock()
	defer h.svc.standby.mu.Unlock()
	if h.svc.standby.cur != nil {
		t.Error("still waiting")
	}
}

// A chain for another chat is dropped before the request looks for donors.
func TestPreparedChainForAnotherChatIsNotUsed(t *testing.T) {
	h, tr, req := newStandbyTest(t)
	if err := h.svc.PrepareChain(req); err != nil {
		t.Fatal(err)
	}
	standbyReady(t, h.svc)
	other := req
	other.Chat = "chat-2"
	if got := h.svc.standby.take(context.Background(), other, 16, 30000); got != nil {
		t.Fatal("used for another chat")
	}
	checkDropped(t, h)
	if _, left := tr.counts(); left != 1 {
		t.Errorf("%d routes released", left)
	}
}

func TestPreparedChainThatWentStaleIsReplacedQuietly(t *testing.T) {
	h, tr, req := newStandbyTest(t)
	if err := h.svc.PrepareChain(req); err != nil {
		t.Fatal(err)
	}
	standbyReady(t, h.svc)
	h.cancel() // the donors end their sessions
	h.relist()
	now := time.Now().UTC()
	answer := tracker.ChainResponse{
		Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(0, 0, 4, now), h.hint(1, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: standbyTicket,
	}
	tr.mu.Lock()
	tr.responses = []tracker.ChainResponse{answer}
	tr.mu.Unlock()
	resp, err := h.svc.RequestPlannedChain(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.OutputTokens, req.PromptTokens) {
		t.Fatalf("tokens %v", resp.OutputTokens)
	}
	if tm := resp.Timing; tm.Prepared || tm.Failed != 0 {
		t.Errorf("timing = %+v", tm)
	}
	if got := h.svc.avoid.list(time.Now()); len(got) != 0 {
		t.Errorf("donors avoided for it: %v", got)
	}
}

func TestEndTailsDropsAPreparedChain(t *testing.T) {
	h, _, req := newStandbyTest(t)
	if err := h.svc.PrepareChain(req); err != nil {
		t.Fatal(err)
	}
	h.svc.EndTails(context.Background())
	h.cancel() // whatever each donor was in the middle of
	if err := h.svc.PrepareChain(req); err != nil {
		t.Fatal(err)
	}
	h.svc.standby.mu.Lock()
	defer h.svc.standby.mu.Unlock()
	if h.svc.standby.cur != nil {
		t.Error("set up after the end")
	}
}

// checkDropped waits for donors that were told to stop before any prompt.
func checkDropped(t *testing.T, h *plannedHarness) {
	t.Helper()
	for i, err := range h.wait() {
		if !errors.Is(err, sharednode.ErrChainUnused) || !h.workers[i].Closed() {
			t.Errorf("donor %d: %v", i, err)
		}
	}
}

func TestNoChainIsPreparedForDonorsThatWouldCountADrop(t *testing.T) {
	h, tr, req := newStandbyTest(t)
	now := time.Now().UTC()
	h.caps = []string{"cpu-small", "cpu-small:standby"}
	tr.mu.Lock()
	tr.responses = []tracker.ChainResponse{{
		Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(0, 0, 4, now), h.hint(1, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: standbyTicket,
	}}
	tr.mu.Unlock()
	if err := h.svc.PrepareChain(req); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if _, left := tr.counts(); left == 1 {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the route was not released")
		}
	}
	for _, offer := range h.offers {
		if offer != nil {
			t.Error("a donor was offered a stage")
		}
	}
}

// A drop while the chain is being set up still tells every donor to stop.
func TestPreparedChainDroppedDuringSetUpStopsEveryDonor(t *testing.T) {
	h, _, req := newStandbyTest(t)
	if err := h.svc.PrepareChain(req); err != nil {
		t.Fatal(err)
	}
	other := req
	other.Chat = "chat-2"
	if got := h.svc.standby.take(context.Background(), other, 16, 30000); got != nil {
		t.Fatal("used for another chat")
	}
	checkDropped(t, h)
}
