package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain/chaintest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

type chainTestDonor struct {
	linkKey ed25519.PrivateKey // signs its link keys
	route   warmroute.RouteEntry
	worker  *chaintest.Worker
	key     ed25519.PrivateKey
	// link, if set, wraps the donor's end of the control session.
	link func(sharednode.Link) sharednode.Link
	stop context.CancelFunc
	done chan error
}

type chainTest struct {
	t      *testing.T
	svc    *Service
	url    string
	client *http.Client
	donors []*chainTestDonor
	req    ChainRequest
	// receiptWait, if longer than a second, is each donor's wait for a receipt
	// and for the end of a reply whose neighbour left.
	receiptWait time.Duration
	// silent is a relay session whose requests are never answered.
	silent atomic.Value
	// receipts counts what the donors were paid for, and own how many of those
	// the requester's ledger knew as its own request at that moment.
	receipts, own atomic.Int64
	hung          atomic.Int64
}

func newChainTest(t *testing.T, count int) *chainTest {
	t.Helper()
	c := &chainTest{t: t}
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: time.Second})
	handler := relay.Handler()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s, _ := c.silent.Load().(string); s != "" && r.Header.Get(sharednet.HeaderSession) == s {
			io.Copy(io.Discard, r.Body)
			c.hung.Add(1)
			<-r.Context().Done()
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { relay.Close(); ts.Close() })
	svc := testService(t)
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "chain-ledger.json"), testNodeID(testKey(1)), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 4,
		Weights: map[string]float64{reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger, svc.HTTP = ledger, ts.Client()
	c.svc, c.url, c.client, c.req = svc, ts.URL, ts.Client(), ChainRequest{
		Manifest: "man:" + strings.Repeat("a", 64), TemplateHash: "sha256:" + strings.Repeat("b", 64),
		PromptTokens: []uint64{11, 22, 33}, LayerCount: uint64(4 * count), MaxContext: 64, MaxTokens: 16,
		DeadlineMs: 30000,
	}
	for i := range count {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		d := &chainTestDonor{key: key, linkKey: key, worker: chaintest.New(t, i == 0), done: make(chan error, 1),
			route: pipelineTestRoute(identity.NodeID(key.Public().(ed25519.PublicKey)), sharednode.ChainStage,
				fmt.Sprintf("session-chain-%04d", i), ts.URL, time.Now().UTC())}
		c.donors = append(c.donors, d)
		c.req.Routes = append(c.req.Routes, d.route)
		c.req.Ranges = append(c.req.Ranges, [2]uint64{uint64(4 * i), uint64(4*i + 4)})
	}
	return c
}

// run serves every donor and sends the request.
func (c *chainTest) run() (*PipelineResponse, error) {
	c.t.Helper()
	return c.svc.RequestChainShared(c.serve(), c.req)
}

// serve starts every donor.
func (c *chainTest) serve() context.Context {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	c.t.Cleanup(cancel)
	for _, d := range c.donors {
		dctx, stop := context.WithCancel(ctx)
		d.stop = stop
		go func() {
			peer, err := sharednet.OpenPeer(dctx, sharednet.PeerConfig{
				RelayURL: c.url, RelayTicket: d.route.RelayTicket, SessionID: d.route.SessionID,
				Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline, HTTP: c.client,
				IdentityKey: d.key,
			})
			if err != nil {
				d.done <- err
				return
			}
			defer peer.Close()
			var link sharednode.Link = peer
			if d.link != nil {
				link = d.link(link)
			}
			d.done <- sharednode.ServeChainDonor(dctx, link, sharednode.ChainDonor{
				Manifest: c.req.Manifest, LayerCount: c.req.LayerCount, DonorKey: d.linkKey,
				RelayURL: c.url, HTTP: c.client, LinkWait: 20 * time.Millisecond, ReceiptWait: max(c.receiptWait, time.Second),
				Start: func(context.Context, *sharedproto.Message) (sharednode.ChainWorker, error) { return d.worker, nil },
				OnReceipt: func(sr reciprocity.SignedReceipt) {
					c.receipts.Add(1)
					if c.svc.Ledger.IsOwnRequester(sr.Receipt.Requester) {
						c.own.Add(1)
					}
				},
			})
		}()
	}
	return ctx
}

// stopped waits for every donor to return and checks its worker was closed.
func (c *chainTest) stopped() []error {
	c.t.Helper()
	errs := make([]error, len(c.donors))
	for i, d := range c.donors {
		select {
		case errs[i] = <-d.done:
		case <-time.After(10 * time.Second):
			c.t.Fatalf("donor %d did not stop", i)
		}
	}
	return errs
}

func TestRequestChainReturnsTokens(t *testing.T) {
	for _, count := range []int{2, 3} {
		c := newChainTest(t, count)
		var streamed []uint64
		c.req.OnTokens = func(tokens []uint64) { streamed = append(streamed, tokens...) }
		resp, err := c.run()
		if err != nil {
			t.Fatalf("%d donors: %v", count, err)
		}
		if tm := resp.Timing; tm == nil || len(tm.StageSetupMs) != count || tm.FirstTokenMs < 0 || tm.DecodeMs < 0 {
			t.Errorf("%d donors: timing = %+v", count, tm)
		} else if p := tm.Pass; p == nil || p.Count != len(c.req.PromptTokens)-1 || p.MaxMs < p.P50Ms ||
			len(p.ByTokens) != 1 || p.ByTokens[0].Tokens != 1 || p.ByTokens[0].Count != p.Count {
			t.Errorf("%d donors: passes = %+v", count, p)
		}
		if !slices.Equal(resp.OutputTokens, c.req.PromptTokens) || !slices.Equal(streamed, c.req.PromptTokens) {
			t.Errorf("%d donors: tokens = %v, streamed %v", count, resp.OutputTokens, streamed)
		}
		if len(resp.Stages) != count {
			t.Fatalf("%d donors: %d stage results", count, len(resp.Stages))
		}
		for i, stage := range resp.Stages {
			if stage.DonorID != c.donors[i].route.DonorID || stage.ReceiptID == "" {
				t.Errorf("stage %d = %+v", i, stage)
			}
		}
		for i, err := range c.stopped() {
			if err != nil || !c.donors[i].worker.Closed() {
				t.Errorf("donor %d: %v", i, err)
			}
		}
	}
}

func TestSummarizePasses(t *testing.T) {
	if got := summarizePasses(nil); got != nil {
		t.Errorf("no passes: %+v", got)
	}
	var samples []passSample
	for i := 20; i >= 1; i-- { // 1 to 20 ms; the even ones made three tokens
		samples = append(samples, passSample{tokens: 3 - 2*(i%2), took: time.Duration(i) * time.Millisecond})
	}
	want := &PassTiming{Count: 20, P50Ms: 10, P90Ms: 18, P95Ms: 19, MaxMs: 20,
		ByTokens: []PassTokens{{Tokens: 1, Count: 10, P50Ms: 9}, {Tokens: 3, Count: 10, P50Ms: 10}}}
	if got := summarizePasses(samples); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestRequestChainRefusesBadPlans(t *testing.T) {
	for name, mutate := range map[string]func(*ChainRequest){
		"gap":           func(r *ChainRequest) { r.Ranges[1][0] = 5 },
		"overlap":       func(r *ChainRequest) { r.Ranges[1][0] = 3 },
		"short":         func(r *ChainRequest) { r.Ranges[1][1] = 7 },
		"one donor":     func(r *ChainRequest) { r.Ranges, r.Routes = [][2]uint64{{0, 8}}, r.Routes[:1] },
		"missing route": func(r *ChainRequest) { r.Routes = r.Routes[:1] },
		"same donor":    func(r *ChainRequest) { r.Routes[1].DonorID = r.Routes[0].DonorID },
		"two relays":    func(r *ChainRequest) { r.Routes[1].RelayURL = "https://other.example:8443" },
		"long prompt":   func(r *ChainRequest) { r.MaxContext = 2 },
	} {
		c := newChainTest(t, 2)
		mutate(&c.req)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := c.svc.RequestChainShared(ctx, c.req)
		cancel()
		if !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A donor whose link keys are not signed by the node that was chosen gets no
// prompt, and neither does anyone else.
func TestRequestChainRefusesASubstitutedKey(t *testing.T) {
	c := newChainTest(t, 2)
	_, other, _ := ed25519.GenerateKey(nil)
	c.donors[1].linkKey = other
	if _, err := c.run(); !errors.Is(err, chain.ErrLinkKey) {
		t.Fatalf("err = %v", err)
	}
	c.stopped()
	if c.donors[0].worker.Ran() {
		t.Error("the prompt was sent")
	}
}

// Someone else answering in a donor's place gets no prompt either.
func TestRequestChainRefusesAnImposter(t *testing.T) {
	c := newChainTest(t, 2)
	_, other, _ := ed25519.GenerateKey(nil)
	c.donors[0].key = other
	if _, err := c.run(); !errors.Is(err, sharednet.ErrPeerRejected) {
		t.Fatalf("err = %v", err)
	}
	c.donors[0].stop() // it is still waiting for an offer
	c.stopped()
	if c.donors[0].worker.Ran() {
		t.Error("the prompt was sent")
	}
}

func TestRequestChainFailsFastWhenADonorStops(t *testing.T) {
	c := newChainTest(t, 3)
	c.donors[0].worker.Stall = true
	c.req.OnTokens = func([]uint64) { c.donors[1].stop() }
	start := time.Now()
	if _, err := c.run(); !errors.Is(err, ErrChainFailed) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
	c.stopped()
	for i, d := range c.donors {
		if !d.worker.Closed() {
			t.Errorf("donor %d worker left running", i)
		}
	}
}

// When a later stage's worker crashes the first donor's reply fails too, but
// a retry must leave out the donor that crashed.
func TestRequestChainBlamesTheDonorThatCrashed(t *testing.T) {
	for _, crashed := range []int{1, 2} {
		c := newChainTest(t, 3)
		c.donors[crashed].worker.Crash = true
		_, err := c.run()
		var failed *DonorError
		if !errors.As(err, &failed) || !errors.Is(err, ErrChainFailed) {
			t.Fatalf("donor %d crashed: err = %v", crashed, err)
		}
		if failed.DonorID != c.donors[crashed].route.DonorID {
			t.Errorf("donor %d crashed: another donor was blamed: %v", crashed, err)
		}
		c.stopped()
	}
}

// atInput calls do when the prompt reaches the donor.
type atInput struct {
	sharednode.Link
	do func()
}

func (a atInput) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	msg, err := a.Link.RecvMessage(ctx)
	if err == nil && msg.Type == sharedproto.TypeStageInput {
		a.do()
	}
	return msg, err
}

// A later stage that stops passing tokens on shows only on the first donor's
// session, so the failure names every donor.
func TestRequestChainNamesEveryDonorWhenALaterStageStops(t *testing.T) {
	for _, c := range []struct {
		name           string
		freeze, loaded bool
		want           error
	}{
		{"drops while loading", false, false, ErrChainFailed},
		{"drops before the reply", false, true, ErrChainFailed},
		{"freezes while loading", true, false, ErrTimeout},
		{"freezes before the reply", true, true, ErrTimeout},
	} {
		t.Run(c.name, func(t *testing.T) {
			ct := newChainTest(t, 2)
			ct.receiptWait = 10 * time.Second
			fault := func() { ct.donors[1].worker.Drop.Store(true) }
			if c.freeze {
				ct.svc.chainSetup = 3 * time.Second
				ct.req.StallTimeoutMs = 300
				fault = func() { ct.donors[1].worker.Freeze.Store(true) }
			}
			if c.loaded {
				ct.donors[0].link = func(l sharednode.Link) sharednode.Link { return atInput{l, fault} }
			} else {
				fault()
			}
			_, err := ct.run()
			var failed *DonorError
			if !errors.As(err, &failed) || !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if failed.DonorID != ct.donors[0].route.DonorID || !slices.Equal(failed.Others, []string{ct.donors[1].route.DonorID}) {
				t.Errorf("named %s and %v: %v", failed.DonorID, failed.Others, err)
			}
			ct.stopped()
		})
	}
}

// mute never says why its donor stopped.
type mute struct{ sharednode.Link }

func (m mute) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg.Type == sharedproto.TypeStageError {
		return nil
	}
	return m.Link.SendMessage(ctx, msg)
}

// When a donor goes offline, a neighbour may be the one to report the link.
func TestRequestChainNamesEveryDonorWhenALinkIsLost(t *testing.T) {
	c := newChainTest(t, 3)
	c.donors[0].worker.Stall = true
	c.donors[1].link = func(l sharednode.Link) sharednode.Link { return mute{l} }
	c.req.OnTokens = func([]uint64) { c.donors[1].stop() }
	_, err := c.run()
	var failed *DonorError
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v", err)
	}
	if gone := c.donors[1].route.DonorID; failed.DonorID != gone && !slices.Contains(failed.Others, gone) {
		t.Errorf("the donor that left is not named: %v", err)
	}
	c.stopped()
}

func TestFirstTokenWaitGrowsWithThePrompt(t *testing.T) {
	for _, c := range []struct {
		prompt   int
		min, max time.Duration
	}{
		{0, time.Minute, time.Minute},
		{22, time.Minute, 64 * time.Second},
		{1500, 280 * time.Second, 290 * time.Second},
		{4096, 10 * time.Minute, 12 * time.Minute},
	} {
		if got := firstTokenWait(defaultChainStall, c.prompt); got < c.min || got > c.max {
			t.Errorf("%d prompt tokens: %v", c.prompt, got)
		}
	}
}

// A donor that dies without a word is found by the reply stalling.
func TestRequestChainTimesOutAStalledReply(t *testing.T) {
	c := newChainTest(t, 2)
	c.donors[0].worker.Stall = true
	c.req.StallTimeoutMs = 300
	if _, err := c.run(); !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v", err)
	}
	c.stopped()
}

// Messages without tokens keep coming on the beat, and are not progress.
func TestRequestChainTimesOutAStalledReplyOnABeat(t *testing.T) {
	c := newChainTest(t, 2)
	c.donors[0].worker.Stall = true
	c.donors[0].worker.Pacer = &chain.Pacer{}
	c.req.StallTimeoutMs = 300
	start := time.Now()
	if _, err := c.run(); !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %v", d)
	}
	c.stopped()
}

// unready never says that its stage has loaded.
type unready struct{ sharednode.Link }

func (u unready) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg.Type == sharedproto.TypeChainReady {
		return nil
	}
	return u.Link.SendMessage(ctx, msg)
}

// A donor that goes away while it loads its layers reports nothing.
func TestRequestChainTimesOutADonorThatNeverLoads(t *testing.T) {
	c := newChainTest(t, 3)
	c.svc.chainSetup = 500 * time.Millisecond
	c.donors[1].link = func(l sharednode.Link) sharednode.Link { return unready{l} }
	start := time.Now()
	_, err := c.run()
	var failed *DonorError
	if !errors.As(err, &failed) || !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v", err)
	}
	if failed.DonorID != c.donors[1].route.DonorID {
		t.Errorf("another donor was blamed: %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %v", d)
	}
	c.stopped()
}

// silencer stops the relay answering on one link once the prompt arrives.
type silencer struct {
	sharednode.Link
	c       *chainTest
	link    string
	session *string
}

func (s silencer) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	msg, err := s.Link.RecvMessage(ctx)
	if err != nil {
		return nil, err
	}
	switch msg.Type {
	case sharedproto.TypeChainLink:
		for _, e := range msg.Links {
			if e.Link == s.link {
				*s.session = e.Session
			}
		}
	case sharedproto.TypeStageInput:
		s.c.silent.Store(*s.session)
	}
	return msg, nil
}

// A return link on which the relay goes silent reports no error, so the
// reply stalls; every donor must still stop.
func TestRequestChainTimesOutASilentReturnLink(t *testing.T) {
	c := newChainTest(t, 3)
	c.req.StallTimeoutMs = 300
	c.donors[0].link = func(l sharednode.Link) sharednode.Link {
		return silencer{Link: l, c: c, link: "2-0", session: new(string)}
	}
	start := time.Now()
	if resp, err := c.run(); !errors.Is(err, ErrTimeout) {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %v", d)
	}
	if c.hung.Load() == 0 {
		t.Error("the relay answered every request")
	}
	c.stopped()
	for i, d := range c.donors {
		if !d.worker.Closed() {
			t.Errorf("donor %d worker left running", i)
		}
	}
}

// A chain that runs partly on this PC's own donor completes and pays the other
// donors, and the own stage earns nothing.
func TestRequestChainThroughTheOwnDonor(t *testing.T) {
	for own := range 3 {
		c := newChainTest(t, 3)
		ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "own-ledger.json"),
			c.donors[own].route.DonorID, reciprocity.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		c.svc.Ledger = ledger
		resp, err := c.run()
		if err != nil {
			t.Fatalf("own stage %d: %v", own, err)
		}
		if !slices.Equal(resp.OutputTokens, c.req.PromptTokens) || len(resp.Stages) != 3 {
			t.Fatalf("own stage %d: response %+v", own, resp)
		}
		for i, stage := range resp.Stages {
			if stage.ReceiptID == "" || (stage.Receipt.Credited == 0) != (i == own) {
				t.Errorf("own stage %d: stage %d receipt = %+v", own, i, stage.Receipt)
			}
		}
		for i, err := range c.stopped() {
			if err != nil {
				t.Errorf("own stage %d: donor %d: %v", own, i, err)
			}
		}
		if c.receipts.Load() != 3 || c.own.Load() != 3 {
			t.Errorf("own stage %d: %d receipts, %d known as own requests", own, c.receipts.Load(), c.own.Load())
		}
	}
}

func TestApplyReceiptChecksTheOwnDonorsReceipt(t *testing.T) {
	svc, donor, requester := testService(t), testKey(1), testKey(2)
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "own-ledger.json"), testNodeID(donor), reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger
	now := time.Now()
	hash := sharedproto.HashBytes([]byte("x"))
	sr, err := reciprocity.MakeSignedReceipt(reciprocity.Receipt{
		Kind: reciprocity.KindStageSteps, Manifest: "man:" + strings.Repeat("a", 64), Stage: sharednode.ChainStage,
		Lease: "lease-own", Donor: testNodeID(donor), Requester: testNodeID(requester), Units: 1, Steps: &[2]uint64{0, 1},
		InHash: hash, OutHash: hash, Start: now.UnixMilli(), End: now.UnixMilli(),
	}, donor, requester)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.applyReceipt(sr, testNodeID(requester), now); err != nil {
		t.Fatalf("own receipt: %v", err)
	}
	if _, err := svc.applyReceipt(sr, testNodeID(testKey(3)), now); !errors.Is(err, reciprocity.ErrNotParty) {
		t.Fatalf("another requester's receipt: %v", err)
	}
	sr.Receipt.Units++
	if _, err := svc.applyReceipt(sr, testNodeID(requester), now); err == nil {
		t.Fatal("changed receipt accepted")
	}
}

type wrongDigest struct{ sharednode.Link }

func (w wrongDigest) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg.Type == sharedproto.TypeChainClosed {
		changed := *msg
		changed.OutputDigest = sharedproto.HashBytes([]byte("other"))
		msg = &changed
	}
	return w.Link.SendMessage(ctx, msg)
}

func TestRequestChainRefusesUnequalLinkDigests(t *testing.T) {
	c := newChainTest(t, 2)
	c.donors[1].link = func(l sharednode.Link) sharednode.Link { return wrongDigest{l} }
	if _, err := c.run(); !errors.Is(err, ErrLinkDigest) {
		t.Fatalf("err = %v", err)
	}
	c.stopped()
}
