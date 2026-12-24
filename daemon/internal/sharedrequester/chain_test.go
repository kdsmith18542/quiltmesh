package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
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
	route  warmroute.RouteEntry
	worker *chaintest.Worker
	key    ed25519.PrivateKey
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
}

func newChainTest(t *testing.T, count int) *chainTest {
	t.Helper()
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: time.Second})
	ts := httptest.NewTLSServer(relay.Handler())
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
	c := &chainTest{t: t, svc: svc, url: ts.URL, client: ts.Client(), req: ChainRequest{
		Manifest: "man:" + strings.Repeat("a", 64), TemplateHash: "sha256:" + strings.Repeat("b", 64),
		PromptTokens: []uint64{11, 22, 33}, LayerCount: uint64(4 * count), MaxContext: 64, MaxTokens: 16,
		DeadlineMs: 30000,
	}}
	for i := range count {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		d := &chainTestDonor{key: key, worker: chaintest.New(t, i == 0), done: make(chan error, 1),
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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	c.t.Cleanup(cancel)
	for _, d := range c.donors {
		dctx, stop := context.WithCancel(ctx)
		d.stop = stop
		go func() {
			peer, err := sharednet.OpenPeer(dctx, sharednet.PeerConfig{
				RelayURL: c.url, RelayTicket: d.route.RelayTicket, SessionID: d.route.SessionID,
				Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline, HTTP: c.client,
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
				Manifest: c.req.Manifest, LayerCount: c.req.LayerCount, DonorKey: d.key,
				RelayURL: c.url, HTTP: c.client, LinkWait: 20 * time.Millisecond, ReceiptWait: time.Second,
				Start: func(context.Context, *sharedproto.Message) (sharednode.ChainWorker, error) { return d.worker, nil },
			})
		}()
	}
	return c.svc.RequestChainShared(ctx, c.req)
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
	c.donors[1].key = other
	if _, err := c.run(); !errors.Is(err, chain.ErrLinkKey) {
		t.Fatalf("err = %v", err)
	}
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
