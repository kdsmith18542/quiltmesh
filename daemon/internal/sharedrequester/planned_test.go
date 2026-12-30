package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain/chaintest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

type plannedHarness struct {
	t            *testing.T
	svc          *Service
	client       *http.Client
	relayURL     string
	model        chainplan.Model
	templateHash string
	keys         []ed25519.PrivateKey
	routes       []warmroute.RouteEntry
	workers      []*chaintest.Worker
	stops        []context.CancelFunc
	done         []chan error
	failStart    map[int]bool
	// onInput, if set, is called when the prompt reaches donor 0.
	onInput     func()
	caps        []string               // each donor's capability class
	offers      []*sharedproto.Message // as each donor got it
	receiptWait time.Duration
	// loseLink makes donor 0 report a lost link instead of being ready.
	loseLink bool
}

type linkLoser struct{ sharednode.Link }

func (l linkLoser) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg.Type == sharedproto.TypeChainReady {
		msg = &sharedproto.Message{Type: sharedproto.TypeStageError, Lease: msg.Lease, Code: sharedproto.ErrCodeLinkLost}
	}
	return l.Link.SendMessage(ctx, msg)
}

// relist gives every donor a new session and worker, as after a failed chain.
func (h *plannedHarness) relist() {
	h.t.Helper()
	for i := range h.routes {
		h.routes[i].SessionID += "-again"
		h.workers[i] = chaintest.New(h.t, i == 0)
	}
	h.serve()
}

func newPlannedHarness(t *testing.T, count int, wrap func(http.Handler) http.Handler, first ...int) *plannedHarness {
	t.Helper()
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: time.Second})
	var handler http.Handler = relay.Handler()
	if wrap != nil {
		handler = wrap(handler)
	}
	ts := httptest.NewTLSServer(handler)
	t.Cleanup(func() { relay.Close(); ts.Close() })
	svc := testService(t)
	ledger, err := reciprocity.OpenLedger(t.TempDir()+"/chain-ledger.json", testNodeID(testKey(1)), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 4,
		Weights: map[string]float64{reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger, svc.HTTP = ledger, ts.Client()
	firstSet := map[int]bool{}
	if len(first) == 0 {
		firstSet[0] = true
	}
	for _, i := range first {
		firstSet[i] = true
	}
	h := &plannedHarness{
		t: t, svc: svc, client: ts.Client(), relayURL: ts.URL,
		model: chainplan.Model{
			ID: "qwen3-8b-q4km", Manifest: "man:" + strings.Repeat("a", 64),
			Layers: 4 * count, LayerBytes: make([]uint64, 4*count),
		},
		templateHash: "sha256:" + strings.Repeat("b", 64),
	}
	now := time.Now().UTC()
	for i := range count {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		route := pipelineTestRoute(identity.NodeID(key.Public().(ed25519.PublicKey)), sharednode.ChainStage,
			fmt.Sprintf("session-plan-%04d", i), ts.URL, now)
		h.keys = append(h.keys, key)
		h.routes = append(h.routes, route)
		h.workers = append(h.workers, chaintest.New(t, firstSet[i]))
		h.caps, h.offers = append(h.caps, ""), append(h.offers, nil)
	}
	return h
}

func (h *plannedHarness) serve() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	h.t.Cleanup(cancel)
	for i, route := range h.routes {
		dctx, stop := context.WithCancel(ctx)
		h.stops = append(h.stops, stop)
		done := make(chan error, 1)
		h.done = append(h.done, done)
		idx, loses, worker := i, h.loseLink, h.workers[i]
		go func() {
			peer, err := sharednet.OpenPeer(dctx, sharednet.PeerConfig{
				RelayURL: h.relayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
				Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline, HTTP: h.client,
				IdentityKey: h.keys[idx],
			})
			if err != nil {
				done <- err
				return
			}
			defer peer.Close()
			var link sharednode.Link = peer
			if idx == 0 && h.onInput != nil {
				link = atInput{link, h.onInput}
			}
			if idx == 0 && loses {
				link = linkLoser{link}
			}
			done <- sharednode.ServeChainDonor(dctx, link, sharednode.ChainDonor{
				Manifest: h.model.Manifest, LayerCount: uint64(h.model.Layers), DonorKey: h.keys[idx],
				RelayURL: h.relayURL, HTTP: h.client, LinkWait: 20 * time.Millisecond, ReceiptWait: max(h.receiptWait, time.Second),
				Start: func(_ context.Context, offer *sharedproto.Message) (sharednode.ChainWorker, error) {
					h.offers[idx] = offer
					if h.failStart[idx] {
						return nil, errors.New("setup failed")
					}
					return worker, nil
				},
			})
		}()
	}
}

func (h *plannedHarness) stopDonor(i int) {
	if i >= 0 && i < len(h.stops) {
		h.stops[i]()
	}
}

func (h *plannedHarness) wait() []error {
	h.t.Helper()
	errs := make([]error, len(h.done))
	for i, done := range h.done {
		select {
		case errs[i] = <-done:
		case <-time.After(10 * time.Second):
			h.t.Fatalf("donor %d did not stop", i)
		}
	}
	return errs
}

func (h *plannedHarness) cancel() []error {
	for _, stop := range h.stops {
		stop()
	}
	return h.wait()
}

func (h *plannedHarness) hint(donor, start, end int, now time.Time) tracker.RouteAnnounceRequest {
	h.t.Helper()
	route := h.routes[donor]
	hint := tracker.RouteHint{
		Manifest: h.model.Manifest, Stage: tracker.ChainStageID,
		RelayURL: h.relayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID, CapsClass: h.caps[donor],
		LayerStart: uint32(start), LayerEnd: uint32(end),
		MemoryBytes: 64, ContextMax: chainplan.ContextTokens, MaxBatch: 1,
		LeaseExpiresMs: now.Add(time.Hour).UnixMilli(), ExpiresAtMs: now.Add(time.Hour).UnixMilli(),
	}
	ann, err := tracker.SignRouteAnnounce(hint, h.keys[donor], now)
	if err != nil {
		h.t.Fatal(err)
	}
	return ann
}

type plannedChainCall struct {
	Ticket  string
	Exclude []string
	Again   string
}

type plannedTracker struct {
	mu          sync.Mutex
	chainStatus int
	chainFn     func(call plannedChainCall, n int) (int, tracker.ChainResponse)
	responses   []tracker.ChainResponse
	routes      []tracker.RouteAnnounceRequest
	chainCalls  []plannedChainCall
	leaveCalls  []string
	routeCalls  int
	server      *httptest.Server
}

func newPlannedTracker(t *testing.T) *plannedTracker {
	t.Helper()
	p := &plannedTracker{chainStatus: http.StatusOK}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/chain", func(w http.ResponseWriter, r *http.Request) {
		call := plannedChainCall{Ticket: r.URL.Query().Get("ticket"), Again: r.URL.Query().Get("again")}
		if ex := r.URL.Query().Get("exclude"); ex != "" {
			call.Exclude = strings.Split(ex, ",")
		}
		p.mu.Lock()
		p.chainCalls = append(p.chainCalls, call)
		n := len(p.chainCalls)
		status := p.chainStatus
		var resp tracker.ChainResponse
		fn := p.chainFn
		if fn != nil {
			p.mu.Unlock()
			status, resp = fn(call, n)
			p.mu.Lock()
		} else if len(p.responses) > 0 {
			resp = p.responses[0]
			p.responses = p.responses[1:]
		} else {
			resp = tracker.ChainResponse{Reason: "no_route", Needed: 1}
		}
		p.mu.Unlock()
		if status != http.StatusOK {
			http.Error(w, "tracker error", status)
			return
		}
		writeTestJSON(w, resp)
	})
	mux.HandleFunc("DELETE /v0/chain", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.leaveCalls = append(p.leaveCalls, r.URL.Query().Get("ticket"))
		p.mu.Unlock()
		writeTestJSON(w, struct{}{})
	})
	mux.HandleFunc("GET /v0/routes", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.routeCalls++
		routes := append([]tracker.RouteAnnounceRequest(nil), p.routes...)
		p.mu.Unlock()
		writeTestJSON(w, tracker.RouteResponse{Routes: routes, Interval: 1800})
	})
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	return p
}

func writeTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func chainStages(anns []tracker.RouteAnnounceRequest, bounds [][2]int) []tracker.ChainStage {
	out := make([]tracker.ChainStage, len(anns))
	for i := range anns {
		out[i] = tracker.ChainStage{Announce: anns[i], LayerStart: uint32(bounds[i][0]), LayerEnd: uint32(bounds[i][1])}
	}
	return out
}

func TestPlannedChainAnswers(t *testing.T) {
	h := newPlannedHarness(t, 2, nil)
	now := time.Now().UTC()
	ann0 := h.hint(0, 0, 4, now)
	ann1 := h.hint(1, 4, 8, now)
	const ticket = "0123456789abcdef0123456789abcdef"
	tr := newPlannedTracker(t)
	tr.responses = []tracker.ChainResponse{{
		Stages: chainStages([]tracker.RouteAnnounceRequest{ann0, ann1}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: ticket,
	}}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	var streamed []uint64
	connects := 0
	resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{11, 22, 33},
		MaxTokens: 16, DeadlineMs: 30000,
		OnTokens:  func(tokens []uint64) { streamed = append(streamed, tokens...) },
		OnConnect: func() { connects++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.OutputTokens, []uint64{11, 22, 33}) || !slices.Equal(streamed, resp.OutputTokens) {
		t.Fatalf("tokens = %v, streamed %v", resp.OutputTokens, streamed)
	}
	if len(resp.Stages) != 2 || resp.MaintainerUsed() || connects != 1 {
		t.Fatalf("stages=%d maintainer=%v connects=%d", len(resp.Stages), resp.MaintainerUsed(), connects)
	}
	if tm := resp.Timing; tm == nil || tm.RouteMs < 0 || tm.RouteMs > 10000 || tm.Failed != 0 || tm.FailedMs != 0 {
		t.Fatalf("timing = %+v", tm)
	}
	for i, err := range h.wait() {
		if err != nil || !h.workers[i].Closed() {
			t.Errorf("donor %d: %v", i, err)
		}
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !slices.Equal(tr.leaveCalls, []string{ticket}) {
		t.Fatalf("leave calls = %v", tr.leaveCalls)
	}
}

func TestPlannedChainAnswersOnABeat(t *testing.T) {
	h := newPlannedHarness(t, 2, nil)
	pace := &chain.Pacer{}
	h.workers[0].Pacer, h.workers[1].Pacer = pace, &chain.Pacer{}
	now := time.Now().UTC()
	tr := newPlannedTracker(t)
	tr.responses = []tracker.ChainResponse{{
		Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(0, 0, 4, now), h.hint(1, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: "0123456789abcdef0123456789abcdef",
	}}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	prompt := []uint64{11, 22, 33, 44, 55, 66}
	resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: prompt, MaxTokens: 16, DeadlineMs: 30000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.OutputTokens, prompt) {
		t.Errorf("reply %v", resp.OutputTokens)
	}
	h.svc.tails.cut(context.Background())
	// The rehearsal's made-up tokens are neither counted nor in the reply, and
	// the filler was cut.
	if s := pace.Stats(); s.Beat == 0 || s.Sent < len(prompt) || s.Sent >= 32 {
		t.Errorf("%+v", s)
	}
	for i, done := range h.done {
		if err := <-done; err != nil {
			t.Errorf("donor %d: %v", i, err)
		}
	}
}

func TestPlannedChainRefusesAWidenedRange(t *testing.T) {
	h := newPlannedHarness(t, 2, nil)
	now := time.Now().UTC()
	ann0 := h.hint(0, 0, 4, now)
	ann1 := h.hint(1, 4, 6, now)
	tr := newPlannedTracker(t)
	tr.responses = []tracker.ChainResponse{{
		Stages: chainStages([]tracker.RouteAnnounceRequest{ann0, ann1}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: "11111111111111111111111111111111",
	}}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	connects := 0
	_, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{1, 2},
		MaxTokens: 8, DeadlineMs: 5000, OnConnect: func() { connects++ },
	})
	if err == nil {
		t.Fatal("widened stage was accepted")
	}
	if connects != 0 || h.workers[0].Ran() || h.workers[1].Ran() {
		t.Fatalf("an offer was sent: connects=%d ran=%v/%v", connects, h.workers[0].Ran(), h.workers[1].Ran())
	}
	h.cancel()
}

func TestPlannedChainRefusesForgedOrRepeatedDonors(t *testing.T) {
	t.Run("forged", func(t *testing.T) {
		h := newPlannedHarness(t, 2, nil)
		now := time.Now().UTC()
		ann0 := h.hint(0, 0, 4, now)
		ann1 := h.hint(1, 4, 8, now)
		ann1.Sig = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
		tr := newPlannedTracker(t)
		tr.responses = []tracker.ChainResponse{{
			Stages: chainStages([]tracker.RouteAnnounceRequest{ann0, ann1}, [][2]int{{0, 4}, {4, 8}}),
			Ticket: "22222222222222222222222222222222",
		}}
		h.svc.TrackerURLs = []string{tr.server.URL}
		h.serve()
		connects := 0
		_, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
			Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{1},
			MaxTokens: 8, DeadlineMs: 5000, OnConnect: func() { connects++ },
		})
		if err == nil || connects != 0 || h.workers[0].Ran() || h.workers[1].Ran() {
			t.Fatalf("err=%v connects=%d ran=%v/%v", err, connects, h.workers[0].Ran(), h.workers[1].Ran())
		}
		h.cancel()
	})
	t.Run("repeated", func(t *testing.T) {
		h := newPlannedHarness(t, 2, nil)
		h.model.Layers = 5
		h.model.LayerBytes = make([]uint64, 5)
		now := time.Now().UTC()
		ann0 := h.hint(0, 0, 2, now)
		ann1 := h.hint(1, 2, 5, now)
		tr := newPlannedTracker(t)
		tr.responses = []tracker.ChainResponse{{
			Stages: chainStages([]tracker.RouteAnnounceRequest{ann0, ann1, ann1}, [][2]int{{0, 2}, {2, 3}, {3, 5}}),
			Ticket: "33333333333333333333333333333333",
		}}
		h.svc.TrackerURLs = []string{tr.server.URL}
		h.serve()
		connects := 0
		_, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
			Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{1},
			MaxTokens: 8, DeadlineMs: 5000, OnConnect: func() { connects++ },
		})
		if err == nil || connects != 0 || h.workers[0].Ran() || h.workers[1].Ran() {
			t.Fatalf("err=%v connects=%d ran=%v/%v", err, connects, h.workers[0].Ran(), h.workers[1].Ran())
		}
		h.cancel()
	})
}

func TestPlannedChainRetriesOnceBeforeText(t *testing.T) {
	h := newPlannedHarness(t, 4, nil, 0, 2)
	h.model.Layers = 8
	h.model.LayerBytes = make([]uint64, 8)
	now := time.Now().UTC()
	ann := []tracker.RouteAnnounceRequest{
		h.hint(0, 0, 4, now), h.hint(1, 4, 8, now),
		h.hint(2, 0, 4, now), h.hint(3, 4, 8, now),
	}
	h.failStart = map[int]bool{1: true}
	const firstTicket = "44444444444444444444444444444444"
	const secondTicket = "55555555555555555555555555555555"
	tr := newPlannedTracker(t)
	tr.chainFn = func(call plannedChainCall, n int) (int, tracker.ChainResponse) {
		if n == 1 {
			return http.StatusOK, tracker.ChainResponse{
				Stages: chainStages([]tracker.RouteAnnounceRequest{ann[0], ann[1]}, [][2]int{{0, 4}, {4, 8}}),
				Ticket: firstTicket,
			}
		}
		return http.StatusOK, tracker.ChainResponse{
			Stages: chainStages([]tracker.RouteAnnounceRequest{ann[2], ann[3]}, [][2]int{{0, 4}, {4, 8}}),
			Ticket: secondTicket,
		}
	}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{7, 8},
		MaxTokens: 8, DeadlineMs: 10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.OutputTokens, []uint64{7, 8}) {
		t.Fatalf("tokens = %v", resp.OutputTokens)
	}
	if tm := resp.Timing; tm == nil || tm.Failed != 1 || tm.RouteMs < 0 {
		t.Fatalf("timing = %+v, want one failed chain", tm)
	}
	tr.mu.Lock()
	calls := append([]plannedChainCall(nil), tr.chainCalls...)
	tr.mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("chain calls = %+v", calls)
	}
	failedID := identity.NodeID(h.keys[1].Public().(ed25519.PublicKey))
	if calls[1].Ticket != firstTicket || !slices.Contains(calls[1].Exclude, failedID) {
		t.Fatalf("retry call = %+v, want ticket %q excluding %s", calls[1], firstTicket, failedID)
	}
	if got := h.svc.avoid.list(time.Now()); !slices.Equal(got, []string{failedID}) {
		t.Fatalf("later requests avoid %v, want only %s", got, failedID)
	}
	h.cancel()
	if !h.workers[2].Closed() || !h.workers[3].Closed() {
		t.Fatal("second-plan workers were not closed")
	}
}

// Without the donor that failed there may be no chain. The answer is then why it
// failed, not that a donor is missing.
func TestPlannedChainSaysWhyWhenNoDonorIsLeft(t *testing.T) {
	h := newPlannedHarness(t, 2, nil)
	now := time.Now().UTC()
	h.failStart = map[int]bool{1: true}
	tr := newPlannedTracker(t) // answers no_route after its one chain
	tr.responses = []tracker.ChainResponse{{
		Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(0, 0, 4, now), h.hint(1, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: "44444444444444444444444444444444",
	}}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	_, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{7, 8}, MaxTokens: 8, DeadlineMs: 10000,
	})
	var failed *DonorError
	if !errors.As(err, &failed) || failed.DonorID != identity.NodeID(h.keys[1].Public().(ed25519.PublicKey)) || errors.Is(err, ErrNoRoute) {
		t.Fatalf("err = %v, want donor 1's failure", err)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if n := len(tr.chainCalls); n < 2 {
		t.Fatalf("asked for a chain %d times, want a retry", n)
	}
	h.cancel()
}

// A donor that lost a link and is needed for any route is used once more, under
// its new session.
func TestPlannedChainReusesADonorThatLostALink(t *testing.T) {
	const ticket = "44444444444444444444444444444444"
	noRoute := tracker.ChainResponse{Reason: "no_route", Needed: 1}
	inLine := tracker.ChainResponse{Ticket: ticket, Position: 1, RetrySeconds: 5}
	for _, c := range []struct {
		name  string
		back  bool // the donors are listed again
		fails bool // and lose the link again
		calls int
	}{
		{"back", true, false, 6},
		{"fails again", true, true, 6},
		{"gone", false, false, 3 + plannedReuseAsks},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newPlannedHarness(t, 2, nil)
			h.loseLink = true
			now := time.Now().UTC()
			route := func() tracker.ChainResponse {
				return tracker.ChainResponse{Ticket: ticket,
					Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(0, 0, 4, now), h.hint(1, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}})}
			}
			old := route()
			tr := newPlannedTracker(t)
			tr.chainFn = func(call plannedChainCall, n int) (int, tracker.ChainResponse) {
				switch {
				case n == 1:
					return http.StatusOK, old
				case len(call.Exclude) > 0:
					return http.StatusOK, noRoute
				case n == 4 && c.back:
					return http.StatusOK, old // not withdrawn yet
				case n == 6 && c.back:
					return http.StatusOK, route()
				}
				return http.StatusOK, inLine
			}
			h.svc.TrackerURLs = []string{tr.server.URL}
			pauses := 0
			h.svc.wait = func(ctx context.Context, _ time.Duration) error {
				if pauses++; pauses == 1 && c.back {
					h.loseLink = c.fails
					h.relist()
				}
				return ctx.Err()
			}
			h.serve()
			resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
				Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{7, 8}, MaxTokens: 8, DeadlineMs: 10000,
			})
			if c.back && !c.fails {
				if err != nil || !slices.Equal(resp.OutputTokens, []uint64{7, 8}) {
					t.Fatalf("resp = %+v, err = %v", resp, err)
				}
			} else if FailureReason(err) != "link_lost" {
				t.Fatalf("err = %v, want the lost link", err)
			}
			tr.mu.Lock()
			calls, left := len(tr.chainCalls), slices.Contains(tr.leaveCalls, ticket)
			tr.mu.Unlock()
			if calls != c.calls || !left {
				t.Errorf("asked %d times, want %d; left the line: %v", calls, c.calls, left)
			}
			h.cancel()
		})
	}
}

func TestFailureReasons(t *testing.T) {
	for want, err := range map[string]error{
		"donor_failed": &reportedError{sharedproto.ErrCodeStageFailed},
		"link_lost":    &reportedError{sharedproto.ErrCodeLinkLost},
		"timeout":      ErrTimeout,
		"declined":     sharednode.ErrDeclined,
		"relay_error":  fmt.Errorf("%w: %w", ErrChainFailed, sharednet.ErrRelayRejected),
	} {
		if got := FailureReason(&DonorError{DonorID: "d", Err: err}); got != want {
			t.Errorf("%v: reason %q, want %q", err, got, want)
		}
	}
}

// When the last stage stops passing tokens on, the retry leaves out the whole
// chain. With too few other donors it leaves out only the first one.
func TestPlannedChainRetriesWithoutADoubtfulChain(t *testing.T) {
	const ticket = "44444444444444444444444444444444"
	for _, c := range []struct {
		name   string
		narrow tracker.ChainResponse // the answer when the whole chain is left out
	}{
		{name: "spare chain"},
		{"no route", tracker.ChainResponse{Reason: "no_route", Needed: 1}},
		{"waiting line", tracker.ChainResponse{Ticket: ticket, Position: 1, RetrySeconds: 5}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newPlannedHarness(t, 4, nil, 0, 2)
			h.model.Layers = 8
			h.model.LayerBytes = make([]uint64, 8)
			now := time.Now().UTC()
			route := func(first, last int) tracker.ChainResponse {
				return tracker.ChainResponse{
					Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(first, 0, 4, now), h.hint(last, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}}),
					Ticket: ticket,
				}
			}
			id := func(i int) string { return identity.NodeID(h.keys[i].Public().(ed25519.PublicKey)) }
			h.receiptWait = 10 * time.Second // as long as the real one
			h.onInput = func() { h.workers[1].Drop.Store(true) }
			tr := newPlannedTracker(t)
			tr.chainFn = func(call plannedChainCall, n int) (int, tracker.ChainResponse) {
				switch {
				case n == 1:
					return http.StatusOK, route(0, 1)
				case n == 2 && c.name != "spare chain":
					return http.StatusOK, c.narrow
				}
				return http.StatusOK, route(2, 3)
			}
			h.svc.TrackerURLs = []string{tr.server.URL}
			h.serve()
			waited := false
			resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
				Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{7, 8},
				MaxTokens: 8, DeadlineMs: 10000, OnWait: func(int) { waited = true },
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(resp.OutputTokens, []uint64{7, 8}) || waited {
				t.Fatalf("tokens = %v, waited = %v", resp.OutputTokens, waited)
			}
			if got := h.svc.avoid.list(time.Now()); len(got) != 0 {
				t.Errorf("later requests avoid %v, though none is known to have failed", got)
			}
			want := [][]string{nil, {id(0), id(1)}}
			if c.name != "spare chain" {
				want = append(want, []string{id(0)})
			}
			tr.mu.Lock()
			calls := append([]plannedChainCall(nil), tr.chainCalls...)
			tr.mu.Unlock()
			if len(calls) != len(want) {
				t.Fatalf("chain calls = %+v", calls)
			}
			for i, call := range calls {
				if !slices.Equal(call.Exclude, want[i]) {
					t.Errorf("call %d left out %v, want %v", i+1, call.Exclude, want[i])
				}
			}
			h.cancel()
		})
	}
}

func TestPlannedChainKeepsPartialText(t *testing.T) {
	h := newPlannedHarness(t, 2, nil)
	now := time.Now().UTC()
	ann0 := h.hint(0, 0, 4, now)
	ann1 := h.hint(1, 4, 8, now)
	tr := newPlannedTracker(t)
	tr.responses = []tracker.ChainResponse{{
		Stages: chainStages([]tracker.RouteAnnounceRequest{ann0, ann1}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: "66666666666666666666666666666666",
	}}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	h.workers[0].Stall = true
	var streamed []uint64
	var once sync.Once
	_, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{11, 22, 33},
		MaxTokens: 16, DeadlineMs: 10000,
		OnTokens: func(tokens []uint64) {
			streamed = append(streamed, tokens...)
			once.Do(func() { h.stopDonor(1) })
		},
	})
	if !errors.Is(err, ErrPartialReply) {
		t.Fatalf("err = %v, want ErrPartialReply", err)
	}
	if len(streamed) == 0 {
		t.Fatal("no tokens streamed before the failure")
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.chainCalls) != 1 {
		t.Fatalf("partial reply was retried: %d chain calls", len(tr.chainCalls))
	}
	h.cancel()
}

func TestPlannedChainWaitsInLine(t *testing.T) {
	h := newPlannedHarness(t, 2, nil)
	now := time.Now().UTC()
	ann0 := h.hint(0, 0, 4, now)
	ann1 := h.hint(1, 4, 8, now)
	const ticket = "77777777777777777777777777777777"
	tr := newPlannedTracker(t)
	tr.chainFn = func(call plannedChainCall, n int) (int, tracker.ChainResponse) {
		switch n {
		case 1:
			return http.StatusOK, tracker.ChainResponse{Ticket: ticket, Position: 2, RetrySeconds: 5}
		case 2:
			return http.StatusOK, tracker.ChainResponse{Ticket: ticket, Position: 1, RetrySeconds: 5}
		default:
			return http.StatusOK, tracker.ChainResponse{
				Stages: chainStages([]tracker.RouteAnnounceRequest{ann0, ann1}, [][2]int{{0, 4}, {4, 8}}),
				Ticket: ticket,
			}
		}
	}
	h.svc.TrackerURLs = []string{tr.server.URL}
	var waits []time.Duration
	h.svc.wait = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	h.serve()
	var positions []int
	resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{5, 6},
		MaxTokens: 8, DeadlineMs: 10000,
		OnWait: func(position int) { positions = append(positions, position) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.OutputTokens, []uint64{5, 6}) {
		t.Fatalf("tokens = %v", resp.OutputTokens)
	}
	if !slices.Equal(positions, []int{2, 1}) {
		t.Fatalf("positions = %v", positions)
	}
	if !slices.Equal(waits, []time.Duration{5 * time.Second, 5 * time.Second}) {
		t.Fatalf("waits = %v", waits)
	}
	tr.mu.Lock()
	calls := append([]plannedChainCall(nil), tr.chainCalls...)
	tr.mu.Unlock()
	if len(calls) != 3 || calls[0].Ticket != "" || calls[1].Ticket != ticket || calls[2].Ticket != ticket {
		t.Fatalf("chain calls = %+v", calls)
	}
	h.wait()
}

func TestPlannedChainGivesUpAfterFiveMinutes(t *testing.T) {
	svc := testService(t)
	tr := newPlannedTracker(t)
	const ticket = "88888888888888888888888888888888"
	tr.chainFn = func(plannedChainCall, int) (int, tracker.ChainResponse) {
		return http.StatusOK, tracker.ChainResponse{Ticket: ticket, Position: 1, RetrySeconds: 5}
	}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	svc.TrackerURLs = []string{tr.server.URL}
	svc.HTTP = tr.server.Client()
	svc.wait = func(ctx context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}
	_, err := svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model:        chainplan.Model{ID: "qwen3-8b-q4km", Manifest: "man:" + strings.Repeat("a", 64), Layers: 8},
		TemplateHash: "sha256:" + strings.Repeat("b", 64), PromptTokens: []uint64{1},
		MaxTokens: 4, DeadlineMs: 10000,
	})
	if !errors.Is(err, ErrSharedFull) {
		t.Fatalf("err = %v, want ErrSharedFull", err)
	}
	if got := now.Sub(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)); got < 5*time.Minute {
		t.Fatalf("gave up after %v", got)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.leaveCalls) == 0 || tr.leaveCalls[len(tr.leaveCalls)-1] != ticket {
		t.Fatalf("leave calls = %v", tr.leaveCalls)
	}
}

func TestCancelLeavesTheLine(t *testing.T) {
	svc := testService(t)
	tr := newPlannedTracker(t)
	const ticket = "99999999999999999999999999999999"
	tr.chainFn = func(plannedChainCall, int) (int, tracker.ChainResponse) {
		return http.StatusOK, tracker.ChainResponse{Ticket: ticket, Position: 1, RetrySeconds: 5}
	}
	svc.TrackerURLs = []string{tr.server.URL}
	svc.HTTP = tr.server.Client()
	ctx, cancel := context.WithCancel(context.Background())
	svc.wait = func(ctx context.Context, d time.Duration) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}
	_, err := svc.RequestPlannedChain(ctx, PlannedRequest{
		Model:        chainplan.Model{ID: "qwen3-8b-q4km", Manifest: "man:" + strings.Repeat("a", 64), Layers: 8},
		TemplateHash: "sha256:" + strings.Repeat("b", 64), PromptTokens: []uint64{1},
		MaxTokens: 4, DeadlineMs: 10000,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !slices.Equal(tr.leaveCalls, []string{ticket}) {
		t.Fatalf("leave calls = %v", tr.leaveCalls)
	}
}

func TestFullRelayIsBusyNotAnError(t *testing.T) {
	var requesterPosts atomic.Int32
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == sharednet.RelayPath &&
				r.Header.Get(sharednet.HeaderRole) == string(relaywire.RoleRequester) &&
				r.Method == http.MethodPost && requesterPosts.Add(1) <= 2 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"relay session limit reached"}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h := newPlannedHarness(t, 2, wrap)
	now := time.Now().UTC()
	ann0 := h.hint(0, 0, 4, now)
	ann1 := h.hint(1, 4, 8, now)
	const ticket = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tr := newPlannedTracker(t)
	tr.chainFn = func(plannedChainCall, int) (int, tracker.ChainResponse) {
		return http.StatusOK, tracker.ChainResponse{
			Stages: chainStages([]tracker.RouteAnnounceRequest{ann0, ann1}, [][2]int{{0, 4}, {4, 8}}),
			Ticket: ticket,
		}
	}
	h.svc.TrackerURLs = []string{tr.server.URL}
	var waits []time.Duration
	h.svc.wait = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	h.serve()
	resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{3, 4},
		MaxTokens: 8, DeadlineMs: 10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.OutputTokens, []uint64{3, 4}) {
		t.Fatalf("tokens = %v", resp.OutputTokens)
	}
	if !slices.Equal(waits, []time.Duration{5 * time.Second}) {
		t.Fatalf("waits = %v", waits)
	}
	tr.mu.Lock()
	if len(tr.chainCalls) != 2 || len(tr.leaveCalls) == 0 {
		t.Fatalf("chain=%+v leave=%v", tr.chainCalls, tr.leaveCalls)
	}
	for _, left := range tr.leaveCalls {
		if left != ticket {
			t.Fatalf("leave calls = %v, want ticket %q", tr.leaveCalls, ticket)
		}
	}
	tr.mu.Unlock()
	for i, err := range h.wait() {
		if err != nil || !h.workers[i].Closed() {
			t.Errorf("donor %d: %v", i, err)
		}
	}
}

func TestPlansLocallyWithoutChainEndpoint(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := newPlannedHarness(t, 2, nil)
			now := time.Now().UTC()
			ann0 := h.hint(0, 0, 4, now)
			ann1 := h.hint(1, 4, 8, now)
			tr := newPlannedTracker(t)
			tr.chainStatus = status
			tr.routes = []tracker.RouteAnnounceRequest{ann0, ann1}
			h.svc.TrackerURLs = []string{tr.server.URL}
			h.serve()
			resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
				Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{9, 10},
				MaxTokens: 8, DeadlineMs: 10000,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(resp.OutputTokens, []uint64{9, 10}) || len(resp.Stages) != 2 {
				t.Fatalf("resp = %+v", resp)
			}
			tr.mu.Lock()
			if len(tr.chainCalls) != 1 || tr.routeCalls != 1 || len(tr.leaveCalls) != 0 {
				t.Fatalf("chain=%d routes=%d leave=%v", len(tr.chainCalls), tr.routeCalls, tr.leaveCalls)
			}
			tr.mu.Unlock()
			h.wait()
		})
	}
}

func TestPlannedChainReportsMaintainer(t *testing.T) {
	h := newPlannedHarness(t, 2, nil)
	now := time.Now().UTC()
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	verifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.svc.OperatorTrust = verifier
	route := h.routes[0]
	donorID := identity.NodeID(h.keys[0].Public().(ed25519.PublicKey))
	hint := tracker.RouteHint{
		Manifest: h.model.Manifest, Stage: tracker.ChainStageID, DonorID: donorID,
		RelayURL: h.relayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
		LayerStart: 0, LayerEnd: 4, MemoryBytes: 64, ContextMax: chainplan.ContextTokens, MaxBatch: 1,
		LeaseExpiresMs: now.Add(time.Hour).UnixMilli(), ExpiresAtMs: now.Add(time.Hour).UnixMilli(),
	}
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleBoost, NodeKey: rolecert.FormatNodeKey(h.keys[0].Public().(ed25519.PublicKey)),
		PrivacyClass: rolecert.PrivacyOperatorReadable, Capabilities: []string{"inference"},
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Serial: "maint-chain-1", RevocationRef: "https://example.invalid/revocations",
	}
	certEnv, err := rolecert.SignCertificate(rootSigner, &cert)
	if err != nil {
		t.Fatal(err)
	}
	rawCert, err := json.Marshal(certEnv)
	if err != nil {
		t.Fatal(err)
	}
	possession, err := rolecert.SignPossession(h.keys[0], tracker.RoutePossessionContext(hint))
	if err != nil {
		t.Fatal(err)
	}
	hint.OperatorCert = base64.StdEncoding.EncodeToString(rawCert)
	hint.OperatorPossession = base64.StdEncoding.EncodeToString(possession)
	ann0, err := tracker.SignRouteAnnounce(hint, h.keys[0], now)
	if err != nil {
		t.Fatal(err)
	}
	ann1 := h.hint(1, 4, 8, now)
	tr := newPlannedTracker(t)
	tr.responses = []tracker.ChainResponse{{
		Stages: chainStages([]tracker.RouteAnnounceRequest{ann0, ann1}, [][2]int{{0, 4}, {4, 8}}),
		Ticket: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}}
	h.svc.TrackerURLs = []string{tr.server.URL}
	h.serve()
	resp, err := h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
		Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{1, 2},
		MaxTokens: 8, DeadlineMs: 10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.MaintainerUsed() {
		t.Fatal("maintainer stage was not reported")
	}
	if len(resp.Stages) == 0 || resp.Stages[0].Labels == nil ||
		resp.Stages[0].Labels.OperatorProvenance != rolecert.OperatorProjectBoost ||
		!resp.Stages[0].Labels.Verification.OperatorRole {
		t.Fatalf("stage labels = %+v", resp.Stages)
	}
	h.wait()
}

// The second tracker answers when the first is down, and when the first has
// just started and knows no donors.
func TestPlannedChainAsksTheNextTracker(t *testing.T) {
	for name, status := range map[string]int{"down": http.StatusBadGateway, "empty": http.StatusOK} {
		t.Run(name, func(t *testing.T) {
			h := newPlannedHarness(t, 2, nil)
			now := time.Now().UTC()
			first, second := newPlannedTracker(t), newPlannedTracker(t)
			first.chainStatus = status
			second.responses = []tracker.ChainResponse{{
				Stages: chainStages([]tracker.RouteAnnounceRequest{h.hint(0, 0, 4, now), h.hint(1, 4, 8, now)}, [][2]int{{0, 4}, {4, 8}}),
				Ticket: "ticket-0123456789",
			}}
			h.svc.TrackerURLs = []string{first.server.URL, second.server.URL}
			h.serve()
			ask := func() (*PipelineResponse, error) {
				return h.svc.RequestPlannedChain(context.Background(), PlannedRequest{
					Model: h.model, TemplateHash: h.templateHash, PromptTokens: []uint64{9, 10},
					MaxTokens: 8, DeadlineMs: 10000,
				})
			}
			resp, err := ask()
			if err != nil || !slices.Equal(resp.OutputTokens, []uint64{9, 10}) {
				t.Fatalf("resp = %+v err = %v", resp, err)
			}
			h.wait()
			// Nobody has a route now.
			var none *NoRouteError
			if _, err := ask(); !errors.As(err, &none) {
				t.Fatalf("err = %v", err)
			}
			first.mu.Lock()
			defer first.mu.Unlock()
			// One that is down is left alone for a while.
			if want := map[string]int{"down": 1, "empty": 2}[name]; len(first.chainCalls) != want {
				t.Fatalf("the first tracker was asked %d times, want %d", len(first.chainCalls), want)
			}
		})
	}
}
