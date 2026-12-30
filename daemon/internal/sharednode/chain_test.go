package sharednode

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const chainModel = "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type chainRig struct {
	t      *testing.T
	ctx    context.Context
	url    string
	client *http.Client
}

func newChainRig(t *testing.T) *chainRig {
	t.Helper()
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: time.Second})
	ts := httptest.NewTLSServer(relay.Handler())
	t.Cleanup(func() { relay.Close(); ts.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return &chainRig{t: t, ctx: ctx, url: ts.URL, client: ts.Client()}
}

type chainNode struct {
	stage, count uint64
	peer         *sharednet.Peer // the requester's end of the control session
	id           string
	worker       *chaintest.Worker
	started      atomic.Bool
	stop         context.CancelFunc
	done         chan error
	lease        string
	keys         []sharedproto.ChainKey
}

var chainSessions atomic.Uint64

func (r *chainRig) node(stage, count uint64, mutate func(*ChainDonor)) *chainNode {
	r.t.Helper()
	req, don := openNetPeers(r.t, r.url, r.client, sharedflow.ModePipeline,
		fmt.Sprintf("chain-control-%d", chainSessions.Add(1)), "ticket-control")
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		r.t.Fatal(err)
	}
	n := &chainNode{stage: stage, count: count, peer: req, id: identity.NodeID(pub),
		worker: chaintest.New(r.t, stage == 0), done: make(chan error, 1)}
	cfg := ChainDonor{
		Manifest: chainModel, LayerCount: 32, DonorKey: priv,
		RelayURL: r.url, HTTP: r.client, LinkWait: 20 * time.Millisecond,
		Start: func(context.Context, *sharedproto.Message) (ChainWorker, error) {
			n.started.Store(true)
			return n.worker, nil
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	ctx, cancel := context.WithCancel(r.ctx)
	n.stop = cancel
	go func() { n.done <- ServeChainDonor(ctx, don, cfg) }()
	return n
}

func (n *chainNode) offer(chainID string) *sharedproto.Message {
	digest := sharedproto.HashBytes(nil)
	return &sharedproto.Message{
		Type: sharedproto.TypeStageOffer, Man: chainModel, Stage: ChainStage, Req: "request-0001",
		MaxSteps: 16, DeadlineMs: 60000, InputSpecDigest: digest, OutputSpecDigest: digest,
		ContextLen: 64, Batch: 1, Session: "session-offer-1", RelayTicket: "ticket-control",
		Chain: chainID, StageIndex: n.stage, StageCount: n.count,
		LayerStart: n.stage * 4, LayerEnd: n.stage*4 + 4, ChainSplits: testSplits(n.count),
	}
}

func (r *chainRig) send(n *chainNode, msg *sharedproto.Message) {
	r.t.Helper()
	if err := n.peer.SendMessage(r.ctx, msg); err != nil {
		r.t.Fatalf("stage %d: send %s: %v", n.stage, msg.Type, err)
	}
}

func (r *chainRig) recv(n *chainNode, want sharedproto.Type) *sharedproto.Message {
	r.t.Helper()
	msg, err := n.peer.RecvMessage(r.ctx)
	if err != nil {
		r.t.Fatalf("stage %d: waiting for %s: %v", n.stage, want, err)
	}
	if msg.Type != want {
		r.t.Fatalf("stage %d: got %s (%s%s), want %s", n.stage, msg.Type, msg.Reason, msg.Code, want)
	}
	return msg
}

const testChain = "chain-000001"

// accept offers every node its stage and returns each node's chain_link.
func (r *chainRig) accept(nodes []*chainNode) []*sharedproto.Message {
	r.t.Helper()
	for _, n := range nodes {
		r.send(n, n.offer(testChain))
		msg := r.recv(n, sharedproto.TypeStageAccept)
		n.lease, n.keys = msg.Lease, msg.LinkKeys
	}
	count := uint64(len(nodes))
	links := make([]*sharedproto.Message, count)
	for i, n := range nodes {
		links[i] = &sharedproto.Message{Type: sharedproto.TypeChainLink, Lease: n.lease, Chain: testChain}
		for _, own := range n.keys {
			var peer *chainNode
			var theirs sharedproto.ChainKey
			for _, other := range nodes {
				for _, k := range other.keys {
					if k.Link == own.Link && k.Send != own.Send {
						peer, theirs = other, k
					}
				}
			}
			if peer == nil {
				r.t.Fatalf("no peer for link %s", own.Link)
			}
			if err := chain.VerifyLinkKey(peer.id, chain.LinkKey{Manifest: chainModel, Chain: testChain, Link: theirs.Link,
				Stage: uint32(peer.stage), Send: theirs.Send, PublicKey: theirs.PublicKey}, theirs.Signature); err != nil {
				r.t.Fatal(err)
			}
			links[i].Links = append(links[i].Links, sharedproto.ChainEnd{
				Link: own.Link, Session: "chain-link-session-" + own.Link, RelayTicket: "ticket-link",
				PeerID: peer.id, PeerKey: theirs.PublicKey, PeerSignature: theirs.Signature,
			})
		}
	}
	return links
}

func (r *chainRig) build(nodes []*chainNode) {
	r.t.Helper()
	links := r.accept(nodes)
	for i, n := range nodes {
		r.send(n, links[i])
	}
	for _, n := range nodes {
		r.recv(n, sharedproto.TypeChainReady)
	}
}

func (r *chainRig) prompt(first *chainNode, tokens []uint64) {
	r.t.Helper()
	spec, data := ChainTokens(tokens)
	r.send(first, &sharedproto.Message{Type: sharedproto.TypeStageInput, Lease: first.lease,
		Tensor: spec, Data: data, SHA256: sharedproto.HashBytes(data)})
}

func (r *chainRig) wait(n *chainNode) error {
	r.t.Helper()
	select {
	case err := <-n.done:
		return err
	case <-time.After(10 * time.Second):
		r.t.Fatalf("stage %d did not stop", n.stage)
		return nil
	}
}

func TestChainDonorsRunAPromptThroughEveryStage(t *testing.T) {
	for _, count := range []uint64{2, 3} {
		r := newChainRig(t)
		var nodes []*chainNode
		setups := make(chan uint64, count)
		for i := range count {
			nodes = append(nodes, r.node(i, count, func(cfg *ChainDonor) {
				cfg.OnSetup = func(offer *sharedproto.Message, took ChainSetup) {
					if offer.StageIndex != i || took.Links <= 0 || took.Load < took.Links || took.Start < 0 || took.Rehearsal < 0 {
						t.Errorf("stage %d set-up of stage %d: %+v", i, offer.StageIndex, took)
					}
					setups <- i
				}
			}))
		}
		r.build(nodes)
		if len(setups) != int(count) {
			t.Fatalf("%d of %d stages reported their set-up", len(setups), count)
		}
		prompt := []uint64{11, 22, 33}
		r.prompt(nodes[0], prompt)
		var got []uint64
		for step := range prompt {
			msg := r.recv(nodes[0], sharedproto.TypeStageOutput)
			if msg.Step != uint64(step) {
				t.Fatalf("step = %d, want %d", msg.Step, step)
			}
			toks, err := TokensFromChain(msg.Tensor, msg.Data)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, toks...)
		}
		if !slices.Equal(got, prompt) {
			t.Fatalf("tokens = %v, want %v", got, prompt)
		}
		closed := make([]*sharedproto.Message, count)
		closed[0] = r.recv(nodes[0], sharedproto.TypeChainClosed)
		for i, n := range nodes[1:] {
			r.send(n, &sharedproto.Message{Type: sharedproto.TypeChainClose, Lease: n.lease, Chain: testChain})
			closed[i+1] = r.recv(n, sharedproto.TypeChainClosed)
		}
		for i := range closed {
			next := closed[(i+1)%len(closed)]
			if closed[i].OutputDigest != next.InputDigest {
				t.Errorf("%d stages: link from stage %d: sent %s, received %s", count, i, closed[i].OutputDigest, next.InputDigest)
			}
		}
		_, reqKey, _ := ed25519.GenerateKey(nil)
		for i, n := range nodes {
			steps := [2]uint64{0, 1}
			now := time.Now().UnixMilli()
			if _, err := exchangeRequesterReceipt(r.ctx, n.peer, reciprocity.Receipt{
				Kind: reciprocity.KindStageSteps, Manifest: chainModel, Stage: ChainStage, Lease: n.lease,
				Donor: n.id, Requester: identity.NodeID(reqKey.Public().(ed25519.PublicKey)), Units: 1, Steps: &steps,
				InHash: closed[i].InputDigest, OutHash: closed[i].OutputDigest, Start: now, End: now,
			}, reqKey); err != nil {
				t.Fatalf("stage %d receipt: %v", i, err)
			}
		}
		for _, n := range nodes {
			if err := r.wait(n); err != nil {
				t.Errorf("stage %d: %v", n.stage, err)
			}
			if !n.worker.Closed() {
				t.Errorf("stage %d worker left running", n.stage)
			}
		}
	}
}

// A donor that turns Shared mode off stops its worker and says so, and the
// requester's cancel stops the others.
func TestChainDonorStopsWhenSharingEndsMidReply(t *testing.T) {
	r := newChainRig(t)
	nodes := []*chainNode{r.node(0, 2, nil), r.node(1, 2, nil)}
	nodes[0].worker.Stall = true
	r.build(nodes)
	r.prompt(nodes[0], []uint64{1})
	r.recv(nodes[0], sharedproto.TypeStageOutput)
	nodes[1].stop()
	if msg := r.recv(nodes[1], sharedproto.TypeStageError); msg.Code != sharedproto.ErrCodeCancelled {
		t.Errorf("code = %s", msg.Code)
	}
	r.send(nodes[0], &sharedproto.Message{Type: sharedproto.TypeStageCancel, Lease: nodes[0].lease, Reason: "relay_lost"})
	for _, n := range nodes {
		if err := r.wait(n); err == nil {
			t.Errorf("stage %d ended without an error", n.stage)
		}
		if !n.worker.Closed() {
			t.Errorf("stage %d worker left running", n.stage)
		}
	}
}

func TestChainDonorDeclines(t *testing.T) {
	slot := make(chan struct{}, 1)
	for name, tc := range map[string]struct {
		mutate func(*ChainDonor)
		offer  func(*sharedproto.Message)
		busy   bool
		code   sharedproto.ErrorCode
	}{
		"layers outside the model": {offer: func(m *sharedproto.Message) { m.StageIndex, m.LayerStart, m.LayerEnd = 1, 4, 33 }, code: sharedproto.ErrCodeUnsupportedOp},
		"too large for the share": {mutate: func(c *ChainDonor) {
			c.Admit = func(*sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode) {
				return nil, sharedproto.ErrCodeMemoryExceeded
			}
		}, code: sharedproto.ErrCodeMemoryExceeded},
		"already in a chain": {busy: true, mutate: func(c *ChainDonor) { c.Slot = slot }, code: sharedproto.ErrCodeBusy},
		"another model": {offer: func(m *sharedproto.Message) { m.Man = "man:" + strings.Repeat("b", 64) },
			code: sharedproto.ErrCodeUnsupportedModel},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChainRig(t)
			if tc.busy {
				slot <- struct{}{}
				defer func() { <-slot }()
			}
			n := r.node(0, 2, tc.mutate)
			offer := n.offer(testChain)
			if tc.offer != nil {
				tc.offer(offer)
			}
			r.send(n, offer)
			if msg := r.recv(n, sharedproto.TypeStageDecline); msg.Reason != string(tc.code) {
				t.Errorf("reason = %s, want %s", msg.Reason, tc.code)
			}
			if err := r.wait(n); !errors.Is(err, ErrDeclined) {
				t.Errorf("err = %v", err)
			}
			if n.started.Load() {
				t.Error("a worker started")
			}
		})
	}
}

func TestChainDonorFreesItsSlot(t *testing.T) {
	slot := make(chan struct{}, 1)
	r := newChainRig(t)
	n := r.node(0, 2, func(c *ChainDonor) { c.Slot = slot })
	r.send(n, n.offer(testChain))
	r.recv(n, sharedproto.TypeStageAccept)
	if len(slot) != 1 {
		t.Fatal("slot not taken")
	}
	n.stop()
	r.wait(n)
	if len(slot) != 0 {
		t.Error("slot still taken")
	}
}

func TestChainDonorRefusesAForgedNeighbourKey(t *testing.T) {
	r := newChainRig(t)
	nodes := []*chainNode{r.node(0, 2, nil), r.node(1, 2, nil)}
	links := r.accept(nodes)
	links[0].Links[1].PeerSignature = make([]byte, 64)
	r.send(nodes[0], links[0])
	if msg := r.recv(nodes[0], sharedproto.TypeStageError); msg.Code != sharedproto.ErrCodeBadProof {
		t.Errorf("code = %s", msg.Code)
	}
	if err := r.wait(nodes[0]); !errors.Is(err, chain.ErrLinkKey) {
		t.Errorf("err = %v", err)
	}
	if nodes[0].started.Load() {
		t.Error("a worker started before the links were verified")
	}
}

type cutTransport struct {
	next http.RoundTripper
	cut  atomic.Bool
}

func (c *cutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if c.cut.Load() {
		return nil, errors.New("link cut")
	}
	return c.next.RoundTrip(req)
}

func TestChainDonorStopsWhenALinkBreaks(t *testing.T) {
	r := newChainRig(t)
	link := &cutTransport{next: r.client.Transport}
	nodes := []*chainNode{
		r.node(0, 2, func(c *ChainDonor) { c.HTTP = &http.Client{Transport: link} }),
		r.node(1, 2, nil),
	}
	nodes[0].worker.Stall = true
	r.build(nodes)
	r.prompt(nodes[0], []uint64{1})
	r.recv(nodes[0], sharedproto.TypeStageOutput)
	link.cut.Store(true)
	r.recv(nodes[0], sharedproto.TypeStageError)
	if err := r.wait(nodes[0]); err == nil {
		t.Error("ended without an error")
	}
	if !nodes[0].worker.Closed() {
		t.Error("worker left running")
	}
}

func TestChainDonorsStopAfterTheRequesterVanishes(t *testing.T) {
	r := newChainRig(t)
	short := func(c *ChainDonor) { c.ReceiptWait = 200 * time.Millisecond }
	nodes := []*chainNode{r.node(0, 3, short), r.node(1, 3, short), r.node(2, 3, short)}
	r.build(nodes)
	nodes[0].stop()
	for _, n := range nodes {
		if err := r.wait(n); err == nil {
			t.Errorf("stage %d ended without an error", n.stage)
		}
		if !n.worker.Closed() {
			t.Errorf("stage %d: worker left running", n.stage)
		}
	}
}

func testSplits(count uint64) []uint64 {
	var out []uint64
	for i := range count - 1 {
		out = append(out, 4*i+4)
	}
	return out
}

func TestChainDonorGivesUpWithoutAnOffer(t *testing.T) {
	r := newChainRig(t)
	n := r.node(0, 2, func(cfg *ChainDonor) { cfg.OfferWait = 100 * time.Millisecond })
	select {
	case err := <-n.done:
		if !errors.Is(err, ErrNoOffer) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the donor still waits for an offer")
	}
}

// A donor that is stopped while it waits was not left by its requester.
func TestChainDonorStoppedBeforeAnOffer(t *testing.T) {
	r := newChainRig(t)
	n := r.node(0, 2, nil)
	n.stop()
	if err := <-n.done; err == nil || errors.Is(err, ErrNoOffer) {
		t.Fatalf("err = %v", err)
	}
}

// A link that the relay refuses, at setup or later, is reported as link_lost.
func TestChainDonorReportsALostLink(t *testing.T) {
	for _, afterReady := range []bool{false, true} {
		var broken atomic.Bool
		relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
		handler := relay.Handler()
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if broken.Load() && req.Header.Get(sharednet.HeaderSession) == "chain-link-session-1-0" {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			handler.ServeHTTP(w, req)
		}))
		t.Cleanup(func() { relay.Close(); ts.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		t.Cleanup(cancel)
		r := &chainRig{t: t, ctx: ctx, url: ts.URL, client: ts.Client()}
		nodes := []*chainNode{r.node(0, 2, nil), r.node(1, 2, nil)}
		if afterReady {
			r.build(nodes)
			broken.Store(true)
		} else {
			broken.Store(true)
			links := r.accept(nodes)
			for i, n := range nodes {
				r.send(n, links[i])
			}
		}
		for _, n := range nodes {
			if msg := r.recv(n, sharedproto.TypeStageError); msg.Code != sharedproto.ErrCodeLinkLost {
				t.Fatalf("afterReady=%v stage %d: code %s", afterReady, n.stage, msg.Code)
			}
			if err := r.wait(n); err == nil {
				t.Fatalf("afterReady=%v stage %d: no error", afterReady, n.stage)
			}
		}
	}
}

// A donor that loses the relay altogether, for longer than a request is repeated,
// still tells the requester once the relay is back.
func TestChainDonorReportsAfterAnOutage(t *testing.T) {
	t.Parallel()
	var dark atomic.Bool
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	handler := relay.Handler()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		session, role := req.Header.Get(sharednet.HeaderSession), req.Header.Get(sharednet.HeaderRole)
		own := strings.HasPrefix(session, "chain-control-") && role == string(relaywire.RoleDonor) ||
			session == "chain-link-session-0-1" && role == string(relaywire.RoleRequester) ||
			session == "chain-link-session-1-0" && role == string(relaywire.RoleDonor)
		if own && dark.Load() {
			http.Error(w, "away", http.StatusBadGateway)
			return
		}
		handler.ServeHTTP(w, req)
	}))
	t.Cleanup(func() { relay.Close(); ts.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	r := &chainRig{t: t, ctx: ctx, url: ts.URL, client: ts.Client()}
	nodes := []*chainNode{r.node(0, 2, nil), r.node(1, 2, nil)}
	r.build(nodes)
	dark.Store(true)
	select {
	case <-nodes[0].worker.Exited():
	case <-time.After(20 * time.Second):
		t.Fatal("the worker still runs without a relay")
	}
	time.Sleep(3 * time.Second) // longer than a message that is sent once
	dark.Store(false)
	if msg := r.recv(nodes[0], sharedproto.TypeStageError); msg.Code != sharedproto.ErrCodeLinkLost {
		t.Fatalf("code %s", msg.Code)
	}
	if err := r.wait(nodes[0]); err == nil {
		t.Fatal("ended without an error")
	}
}

type failingWorker struct {
	ChainWorker
	ready, run error
}

func (w failingWorker) Ready(ctx context.Context) error {
	if w.ready != nil {
		return w.ready
	}
	return w.ChainWorker.Ready(ctx)
}

func (w failingWorker) Run(context.Context, []uint64, func([]uint64) error) error { return w.run }

func TestChainDonorReportsAFailedStage(t *testing.T) {
	failed := errors.New("failed to create context")
	for name, start := range map[string]func(ChainWorker) (ChainWorker, error){
		"start": func(ChainWorker) (ChainWorker, error) { return nil, failed },
		"load":  func(w ChainWorker) (ChainWorker, error) { return failingWorker{ChainWorker: w, ready: failed}, nil },
		"run":   func(w ChainWorker) (ChainWorker, error) { return failingWorker{ChainWorker: w, run: failed}, nil },
	} {
		r := newChainRig(t)
		first := r.node(0, 2, func(cfg *ChainDonor) {
			inner := cfg.Start
			cfg.Start = func(ctx context.Context, offer *sharedproto.Message) (ChainWorker, error) {
				w, err := inner(ctx, offer)
				if err != nil {
					return nil, err
				}
				return start(w)
			}
		})
		nodes := []*chainNode{first, r.node(1, 2, nil)}
		if name == "run" {
			r.build(nodes)
			r.prompt(first, []uint64{11})
		} else {
			links := r.accept(nodes)
			for i, n := range nodes {
				r.send(n, links[i])
			}
		}
		if msg := r.recv(first, sharedproto.TypeStageError); msg.Code != sharedproto.ErrCodeStageFailed {
			t.Errorf("%s: code %s", name, msg.Code)
		}
		if err := r.wait(first); !errors.Is(err, failed) {
			t.Errorf("%s: err = %v", name, err)
		}
		nodes[1].stop()
		r.wait(nodes[1])
	}
}

// A later stage whose worker stops during the reply says so itself, instead
// of leaving the first stage to report a failure that was not its own.
func TestChainDonorReportsACrashedWorker(t *testing.T) {
	r := newChainRig(t)
	var worker *chaintest.Worker
	nodes := []*chainNode{r.node(0, 2, nil), r.node(1, 2, func(cfg *ChainDonor) {
		inner := cfg.Start
		cfg.Start = func(ctx context.Context, offer *sharedproto.Message) (ChainWorker, error) {
			w, err := inner(ctx, offer)
			if err == nil {
				worker = w.(*chaintest.Worker)
				worker.Crash = true
			}
			return w, err
		}
	})}
	r.build(nodes)
	r.prompt(nodes[0], []uint64{11})
	if msg := r.recv(nodes[1], sharedproto.TypeStageError); msg.Code != sharedproto.ErrCodeStageFailed {
		t.Errorf("code %s", msg.Code)
	}
	if err := r.wait(nodes[1]); !errors.Is(err, errChainWorker) {
		t.Errorf("err = %v", err)
	}
	if !worker.Closed() {
		t.Error("worker left running")
	}
	nodes[0].stop()
	r.wait(nodes[0])
}
