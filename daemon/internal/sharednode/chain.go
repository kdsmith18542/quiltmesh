package sharednode

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// ChainStage is the stage name of a chain offer; the layer range, not the
// name, says what to run.
const ChainStage = "chain"

const (
	// chainWorkerReady bounds each link's wait for the worker to listen.
	chainWorkerReady = 2 * time.Minute
	// chainOfferWait bounds the wait for the offer of a requester that joined.
	chainOfferWait = 15 * time.Second
	// chainReceiptWait bounds how long a finished donor holds its slot for a
	// receipt.
	chainReceiptWait = 30 * time.Second
	// chainGoneWait bounds how long a donor whose neighbour left waits for the
	// requester to end the reply.
	chainGoneWait = 10 * time.Second
	// chainReportWait bounds how long a donor tries to tell the requester why
	// its stage failed. What broke a link often cuts off the control session
	// too, and without the report the requester waits out its whole limit.
	chainReportWait = 30 * time.Second
)

// ChainLinkNames returns the links stage sends and receives on in a chain of
// count stages. The last stage's send link returns tokens to stage 0.
func ChainLinkNames(stage, count uint64) (send, receive string) {
	return fmt.Sprintf("%d-%d", stage, (stage+1)%count),
		fmt.Sprintf("%d-%d", (stage+count-1)%count, stage)
}

// ChainTokens encodes token IDs as the tensor that carries them on a control
// session.
func ChainTokens(tokens []uint64) (sharedproto.TensorSpec, []byte) {
	data := make([]byte, 8*len(tokens))
	for i, t := range tokens {
		binary.LittleEndian.PutUint64(data[8*i:], t)
	}
	return sharedproto.TensorSpec{Name: "tokens", DType: "i64", Shape: []uint64{uint64(len(tokens))}}, data
}

// TokensFromChain decodes a tensor made by ChainTokens.
func TokensFromChain(spec sharedproto.TensorSpec, data []byte) ([]uint64, error) {
	if spec.Name != "tokens" || spec.DType != "i64" || len(spec.Shape) != 1 ||
		len(data) == 0 || len(data)%8 != 0 || spec.Shape[0] != uint64(len(data)/8) {
		return nil, fmt.Errorf("%w: not a token tensor", ErrProtocol)
	}
	out := make([]uint64, len(data)/8)
	for i := range out {
		out[i] = binary.LittleEndian.Uint64(data[8*i:])
	}
	return out, nil
}

// ChainWorker is one running Skippy stage. It reaches its neighbours only
// through loopback ports that the donor bridges to the links.
type ChainWorker interface {
	// SendListener is where the worker connects to send on link.
	SendListener(link string) net.Listener
	// SendFloor is the least size to pad what the worker sends as, so that
	// the relay cannot tell how many tokens a message covers.
	SendFloor() int
	// SendWhole reports whether what the worker sent so far is certainly a
	// complete message, so that it can leave without waiting for more.
	SendWhole(sent []byte) bool
	// Farewell returns nil unless sent is the message with which stage 0 ends a
	// reply. For that it returns the answer that a next stage gives.
	Farewell(sent []byte) []byte
	// ReceiveAddr is where the worker listens for what arrives on link. A worker
	// with a method ReceiveConn(net.Conn) net.Conn gets to wrap each connection
	// made to it there.
	ReceiveAddr(link string) string
	// Ready returns once the stage has loaded.
	Ready(ctx context.Context) error
	// Pace holds the passes stage 0 starts to an even beat. No other chain uses it
	// at the same time. Nil leaves them as they come.
	Pace() *chain.Pacer
	// Rehearse generates count tokens from made-up ones and drops them, so
	// that Pace can choose a beat before there is a conversation.
	Rehearse(ctx context.Context, round, count int) error
	// Run generates a reply to tokens. Only stage 0 is asked to.
	Run(ctx context.Context, tokens []uint64, emit func([]uint64) error) error
	// Exited is closed once the worker has stopped, on its own or by Close.
	Exited() <-chan struct{}
	Close()
}

// ChainDonor configures the donor side of one chain stage.
type ChainDonor struct {
	Manifest   string
	LayerCount uint64
	// DonorKey signs the link keys and receipts.
	DonorKey ed25519.PrivateKey
	RelayURL string
	HTTP     *http.Client
	// OfferWait bounds the wait for the stage_offer; 0 uses 15 s.
	OfferWait time.Duration
	// LinkWait is the links' relay long-poll; 0 uses the default.
	LinkWait time.Duration
	// ReceiptWait bounds the wait for the receipt; 0 uses 30 s.
	ReceiptWait time.Duration
	// Slot bounds the chains a donor serves at once; it may be shared by
	// sessions. Nil means no bound here.
	Slot      chan struct{}
	Admit     func(offer *sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode)
	Start     func(ctx context.Context, offer *sharedproto.Message) (ChainWorker, error)
	OnReceipt func(reciprocity.SignedReceipt)
	// OnSetup is told how long the stage took to get ready, before it says so
	// to the requester. Nil means nobody asks.
	OnSetup func(offer *sharedproto.Message, took ChainSetup)
}

// ChainSetup says where a stage's set-up time went. It holds durations only.
// Links and Load run at the same time, so they do not add up.
type ChainSetup struct {
	Start     time.Duration // stopping an earlier stage and starting this one
	Links     time.Duration // until both links to the neighbours are open
	Load      time.Duration // until the stage is loaded
	Rehearsal time.Duration // trial passes over the whole chain, first stage only
}

var errChainCancelled = fmt.Errorf("%w: chain cancelled by requester", ErrProtocol)

// ErrChainUnused reports a chain that was set up ahead of a message and
// dropped without one. Nothing failed.
var ErrChainUnused = fmt.Errorf("%w: unused", errChainCancelled)

// cancelled is the error for a stage_cancel.
func cancelled(msg *sharedproto.Message) error {
	if msg.Reason == sharedproto.CancelUnused {
		return ErrChainUnused
	}
	return errChainCancelled
}

// errChainLink marks a link to a neighbour that did not open or that broke.
var errChainLink = fmt.Errorf("%w: link", ErrProtocol)

// errChainWorker marks a stage that did not start, load or finish its reply.
var errChainWorker = fmt.Errorf("%w: worker", ErrProtocol)

// controlErr describes a control session that broke. One that lost the relay
// counts as a lost link: the links use the same connection, and which of them
// notices first is chance.
func controlErr(err error) error {
	kind := ErrProtocol
	if errors.Is(err, sharednet.ErrRelayRejected) {
		kind = errChainLink
	}
	return fmt.Errorf("%w: control session: %v", kind, err)
}

type chainRecv struct {
	msg *sharedproto.Message
	err error
}

// chainControl reads the control session in the background, so a cancel is
// seen while links open and the worker runs.
type chainControl struct {
	Link
	in chan chainRecv
	// cut, if set, is closed when the requester wants no more filler.
	cut chan struct{}
}

func (c *chainControl) read(ctx context.Context) {
	for {
		msg, err := c.Link.RecvMessage(ctx)
		select {
		case c.in <- chainRecv{msg, err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func (c *chainControl) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	for {
		select {
		case r := <-c.in:
			if r.err == nil && r.msg.Type == sharedproto.TypeChainClose && c.cut != nil {
				c.cut = nil // it crossed the end of the filler
				continue
			}
			return r.msg, r.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// next returns the next control message, which must be of type want. It fails
// early on a cancel or a broken link.
func (c *chainControl) next(ctx context.Context, broken <-chan error, want sharedproto.Type) (*sharedproto.Message, error) {
	select {
	case r := <-c.in:
		switch {
		case r.err != nil:
			return nil, controlErr(r.err)
		case r.msg.Type == sharedproto.TypeStageCancel:
			return nil, cancelled(r.msg)
		case r.msg.Type != want:
			return nil, fmt.Errorf("%w: expected %s, got %s", ErrProtocol, want, r.msg.Type)
		}
		return r.msg, nil
	case err := <-broken:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// during runs work, cancelling it if a control message or a broken link
// arrives first. It returns only after work has.
func (c *chainControl) during(ctx context.Context, broken <-chan error, work func(context.Context) error) error {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- work(wctx) }()
	var stop error
	for stop == nil {
		select {
		case err := <-done:
			return err
		case r := <-c.in:
			switch {
			case r.err != nil:
				stop = controlErr(r.err)
			case r.msg.Type == sharedproto.TypeStageCancel:
				stop = cancelled(r.msg)
			case r.msg.Type == sharedproto.TypeChainClose && c.cut != nil:
				close(c.cut)
				c.cut = nil
			default:
				stop = fmt.Errorf("%w: unexpected %s", ErrProtocol, r.msg.Type)
			}
		case err := <-broken:
			stop = err
		case <-ctx.Done():
			stop = ctx.Err()
		}
	}
	cancel()
	<-done
	return stop
}

type chainLinkEnd struct {
	name     string
	send     bool
	own      *relaywire.KeyPair
	end      sharedproto.ChainEnd
	endpoint *sharednet.Endpoint
	session  *relaywire.Session
	digest   chain.Digest
}

// ServeChainDonor runs one stage of a chain for the requester on control,
// from its stage_offer to its receipt. The worker and links are closed before
// it returns. Ending ctx (sharing turned off, lease revoked) ends the chain.
func ServeChainDonor(ctx context.Context, control Link, cfg ChainDonor) error {
	if control == nil || !manRE.MatchString(cfg.Manifest) || cfg.LayerCount == 0 || cfg.Start == nil ||
		len(cfg.DonorKey) != ed25519.PrivateKeySize {
		return ErrInvalidConfig
	}
	wait := cfg.OfferWait
	if wait <= 0 {
		wait = chainOfferWait
	}
	offerCtx, cancelOffer := context.WithTimeout(ctx, wait)
	offer, err := control.RecvMessage(offerCtx)
	late := errors.Is(offerCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancelOffer()
	if err != nil {
		if late {
			return ErrNoOffer
		}
		return fmt.Errorf("%w: receive stage_offer: %v", ErrProtocol, err)
	}
	if offer.Type != sharedproto.TypeStageOffer {
		return fmt.Errorf("%w: expected stage_offer, got %s", ErrProtocol, offer.Type)
	}
	decline := func(code sharedproto.ErrorCode) error {
		sendBestEffort(ctx, control, &sharedproto.Message{Type: sharedproto.TypeStageDecline, Reason: string(code)})
		return fmt.Errorf("%w: %s", ErrDeclined, code)
	}
	switch {
	case offer.Man != cfg.Manifest:
		return decline(sharedproto.ErrCodeUnsupportedModel)
	case offer.Chain == "" || offer.Stage != ChainStage || offer.LayerEnd > cfg.LayerCount ||
		(offer.Compression != "" && offer.Compression != "none"):
		return decline(sharedproto.ErrCodeUnsupportedOp)
	}
	if cfg.Slot != nil {
		select {
		case cfg.Slot <- struct{}{}:
			defer func() { <-cfg.Slot }()
		default:
			return decline(sharedproto.ErrCodeBusy)
		}
	}
	grant := &DonorGrant{}
	if cfg.Admit != nil {
		var code sharedproto.ErrorCode
		if grant, code = cfg.Admit(offer); grant == nil {
			if code == "" {
				code = sharedproto.ErrCodeBusy
			}
			return decline(code)
		}
	}
	if grant.LeaseID == "" {
		if grant.LeaseID, err = randomID("lease-"); err != nil {
			return err
		}
	}
	if grant.Budget.WindowMs == 0 {
		grant.Budget = sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}
	}
	// The lease covers a whole reply.
	if grant.ExpiresMs == 0 {
		grant.ExpiresMs = sharedproto.MaxDeadlineMs
	}

	sendName, receiveName := ChainLinkNames(offer.StageIndex, offer.StageCount)
	links := [2]*chainLinkEnd{{name: sendName, send: true}, {name: receiveName}}
	keys := make([]sharedproto.ChainKey, len(links))
	for i, l := range links {
		if l.own, err = relaywire.GenerateKey(); err != nil {
			return err
		}
		keys[i] = sharedproto.ChainKey{Link: l.name, Send: l.send, PublicKey: l.own.PublicKey()}
		keys[i].Signature = chain.SignLinkKey(cfg.DonorKey, chain.LinkKey{
			Manifest: cfg.Manifest, Chain: offer.Chain, Link: l.name, Stage: uint32(offer.StageIndex),
			Send: l.send, PublicKey: keys[i].PublicKey,
		})
	}
	if err := control.SendMessage(ctx, &sharedproto.Message{
		Type: sharedproto.TypeStageAccept, Lease: grant.LeaseID, Stage: ChainStage, MaxBatch: 1,
		DeadlineMs: offer.DeadlineMs, Budget: grant.Budget, ExpiresMs: grant.ExpiresMs, LinkKeys: keys,
		Tensor: sharedproto.TensorSpec{Name: "tokens", DType: "i64", Shape: []uint64{1}},
	}); err != nil {
		return fmt.Errorf("%w: send stage_accept: %v", ErrProtocol, err)
	}

	cctx, stopControl := context.WithCancel(ctx)
	defer stopControl()
	c := &chainControl{Link: control, in: make(chan chainRecv)}
	go c.read(cctx)
	s := &chainSession{cfg: cfg, offer: offer, lease: grant.LeaseID, control: c, links: links,
		broken: make(chan error, len(links)+1)}
	lctx, stopLinks := context.WithCancel(ctx)
	closeAll := sync.OnceFunc(func() { s.close(stopLinks) })
	defer closeAll()

	err = s.run(ctx, lctx, time.Duration(grant.ExpiresMs)*time.Millisecond)
	if err != nil && !errors.Is(err, errChainCancelled) {
		code := defaultErrorCode(err)
		switch {
		case ctx.Err() != nil:
			code = sharedproto.ErrCodeCancelled
		case errors.Is(err, chain.ErrLinkKey):
			code = sharedproto.ErrCodeBadProof
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		case errors.Is(err, errChainLink):
			code = sharedproto.ErrCodeLinkLost
		case errors.Is(err, errChainWorker):
			code = sharedproto.ErrCodeStageFailed
		}
		reported := make(chan struct{})
		go func() {
			defer close(reported)
			reportStageError(ctx, control, &sharedproto.Message{Type: sharedproto.TypeStageError, Lease: grant.LeaseID, Code: code})
		}()
		closeAll() // the worker need not wait for the report
		<-reported
	}
	return err
}

// reportStageError sends msg, trying again for chainReportWait while the relay
// cannot be reached. Once ctx has ended it stops within two seconds.
func reportStageError(ctx context.Context, control Link, msg *sharedproto.Message) {
	link, ok := control.(interface {
		SendMessageUntil(context.Context, *sharedproto.Message) error
	})
	if !ok {
		sendBestEffort(ctx, control, msg)
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), chainReportWait)
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(2*time.Second, cancel) })()
	_ = link.SendMessageUntil(rctx, msg)
}

type chainSession struct {
	cfg     ChainDonor
	offer   *sharedproto.Message
	lease   string
	control *chainControl
	links   [2]*chainLinkEnd // send, receive
	broken  chan error       // a failed link or a stopped worker
	worker  ChainWorker
	fill    *chain.Filler // nil if the worker keeps no pace
	bridges sync.WaitGroup
}

func (s *chainSession) close(stopLinks context.CancelFunc) {
	stopLinks()
	if s.worker != nil {
		s.worker.Close()
	}
	s.bridges.Wait()
	for _, l := range s.links {
		if l.session != nil {
			l.session.Close()
		}
	}
}

func (s *chainSession) run(ctx, lctx context.Context, lease time.Duration) error {
	setup, cancelSetup := context.WithTimeout(ctx, sharedflow.ChainSetupTimeout)
	defer cancelSetup()
	msg, err := s.control.next(setup, nil, sharedproto.TypeChainLink)
	if err != nil {
		return err
	}
	if err := s.verify(msg); err != nil {
		return err
	}
	var took ChainSetup
	mark := time.Now()
	if s.worker, err = s.cfg.Start(lctx, s.offer); err != nil {
		return fmt.Errorf("%w: start: %w", errChainWorker, err)
	}
	took.Start = time.Since(mark)
	mark = time.Now()
	err = s.control.during(setup, s.broken, func(wctx context.Context) error {
		if err := s.open(wctx); err != nil {
			return err
		}
		took.Links = time.Since(mark)
		s.bridge(lctx)
		if err := s.worker.Ready(wctx); err != nil {
			return fmt.Errorf("%w: load: %w", errChainWorker, err)
		}
		took.Load = time.Since(mark)
		if s.offer.StageIndex == 0 {
			// A loaded stage may serve another route next.
			route := s.links[0].end.PeerID + " " + s.links[1].end.PeerID
			rehearsal := time.Now()
			if err := rehearse(wctx, s.worker, route); err != nil {
				return fmt.Errorf("%w: rehearsal: %w", errChainWorker, err)
			}
			took.Rehearsal = time.Since(rehearsal)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.watch(lctx)
	if s.cfg.OnSetup != nil {
		s.cfg.OnSetup(s.offer, took)
	}
	if err := s.control.SendMessage(ctx, &sharedproto.Message{
		Type: sharedproto.TypeChainReady, Lease: s.lease, Chain: s.offer.Chain,
	}); err != nil {
		return fmt.Errorf("%w: send chain_ready: %v", ErrProtocol, err)
	}

	start := time.Now()
	leased, cancelLease := context.WithTimeout(ctx, lease)
	defer cancelLease()
	if s.offer.StageIndex == 0 {
		if err := s.generate(leased); err != nil {
			return err
		}
	} else if _, err := s.control.next(leased, s.broken, sharedproto.TypeChainClose); err != nil {
		return err
	}
	inHash, _ := s.links[1].digest.Sum()
	outHash, _ := s.links[0].digest.Sum()
	if err := s.control.SendMessage(leased, &sharedproto.Message{
		Type: sharedproto.TypeChainClosed, Lease: s.lease, Chain: s.offer.Chain,
		InputDigest: inHash, OutputDigest: outHash,
	}); err != nil {
		return fmt.Errorf("%w: send chain_closed: %v", ErrProtocol, err)
	}
	signing, cancelSigning := context.WithTimeout(leased, s.receiptWait())
	defer cancelSigning()
	donorID := identity.NodeID(s.cfg.DonorKey.Public().(ed25519.PublicKey))
	_, err = donorReceiveAndCountersign(signing, s.control, s.cfg.DonorKey, func(r reciprocity.Receipt) error {
		steps := [2]uint64{0, 1}
		if r.Start < start.Add(-5*time.Minute).UnixMilli() {
			return errors.New("receipt starts before the chain")
		}
		return validateReceiptFields(r, reciprocity.KindStageSteps, s.cfg.Manifest, ChainStage, s.lease,
			donorID, 1, &steps, inHash, outHash, time.Now().UTC())
	}, s.cfg.OnReceipt)
	return err
}

// verify checks that chain_link names this stage's two links and that each
// neighbour signed the key given for it. Nothing is opened before both pass.
func (s *chainSession) verify(msg *sharedproto.Message) error {
	if msg.Chain != s.offer.Chain || msg.Lease != s.lease {
		return fmt.Errorf("%w: chain_link for another chain", ErrProtocol)
	}
	count := s.offer.StageCount
	for _, l := range s.links {
		peer := (s.offer.StageIndex + count - 1) % count
		if l.send {
			peer = (s.offer.StageIndex + 1) % count
		}
		found := false
		for _, e := range msg.Links {
			if e.Link != l.name {
				continue
			}
			if err := chain.VerifyLinkKey(e.PeerID, chain.LinkKey{
				Manifest: s.cfg.Manifest, Chain: s.offer.Chain, Link: l.name, Stage: uint32(peer),
				Send: !l.send, PublicKey: e.PeerKey,
			}, e.PeerSignature); err != nil {
				return err
			}
			l.end, found = e, true
		}
		if !found {
			return fmt.Errorf("%w: chain_link is missing link %s", ErrProtocol, l.name)
		}
	}
	return nil
}

// open opens both links at once: every donor waits for two neighbours, and
// opening them in turn could leave the whole ring waiting.
func (s *chainSession) open(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // one link failing ends the wait for the other
	errs := make(chan error, len(s.links))
	for _, l := range s.links {
		role := relaywire.RoleDonor
		if l.send {
			role = relaywire.RoleRequester
		}
		go func() {
			var err error
			l.endpoint, l.session, err = chain.OpenLink(ctx, sharednet.EndpointConfig{
				RelayURL: s.cfg.RelayURL, RelayTicket: l.end.RelayTicket, SessionID: l.end.Session,
				Role: role, HTTP: s.cfg.HTTP, Wait: s.cfg.LinkWait,
			}, l.own, l.end.PeerKey)
			errs <- err
		}()
	}
	var first error
	for range s.links {
		if err := <-errs; err != nil && first == nil {
			first = fmt.Errorf("%w: open: %w", errChainLink, err)
			cancel()
		}
	}
	return first
}

func (s *chainSession) receiptWait() time.Duration {
	if s.cfg.ReceiptWait > 0 {
		return s.cfg.ReceiptWait
	}
	return chainReceiptWait
}

func (s *chainSession) bridge(ctx context.Context) {
	send, receive := s.links[0], s.links[1]
	report := func(err error) {
		if err == nil {
			// The neighbour closed the link. The requester ends the reply on the
			// control session, unless it has gone too.
			select {
			case <-ctx.Done():
			case <-time.After(min(s.receiptWait(), chainGoneWait)):
			}
			err = errors.New("the neighbour left and the requester did not end the reply")
		}
		if ctx.Err() == nil {
			s.broken <- fmt.Errorf("%w: %w", errChainLink, err)
		}
	}
	ln, addr := s.worker.SendListener(send.name), s.worker.ReceiveAddr(receive.name)
	if pace := s.worker.Pace(); pace != nil {
		s.fill = chain.NewFiller(pace, s.offer.StageIndex == 0, s.worker.Farewell)
	}
	var wrap func(net.Conn) net.Conn
	if w, ok := s.worker.(interface{ ReceiveConn(net.Conn) net.Conn }); ok {
		wrap = w.ReceiveConn
	}
	s.bridges.Add(2)
	go func() {
		defer s.bridges.Done()
		report(chain.ServeSend(ctx, ln, send.endpoint, send.session, &send.digest, s.worker.SendFloor(), s.worker.SendWhole, s.fill))
	}()
	go func() {
		defer s.bridges.Done()
		report(chain.ServeReceive(ctx, addr, chainWorkerReady, receive.endpoint, receive.session, &receive.digest, s.fill, wrap))
	}()
}

// watch reports a worker that stops while the chain is running. A later stage
// has no other sign of it: its links just see a connection close.
func (s *chainSession) watch(ctx context.Context) {
	exited := s.worker.Exited()
	s.bridges.Add(1)
	go func() {
		defer s.bridges.Done()
		select {
		case <-exited:
			if ctx.Err() == nil {
				s.broken <- fmt.Errorf("%w: stopped during the reply", errChainWorker)
			}
		case <-ctx.Done():
		}
	}()
}

// generate takes the prompt and streams the worker's tokens back.
func (s *chainSession) generate(ctx context.Context) error {
	began := time.Now()
	msg, err := s.control.next(ctx, s.broken, sharedproto.TypeStageInput)
	if err != nil {
		return err
	}
	tokens, err := TokensFromChain(msg.Tensor, msg.Data)
	if err != nil {
		return err
	}
	if msg.Lease != s.lease || uint64(len(tokens)) > s.offer.ContextLen {
		return fmt.Errorf("%w: prompt does not fit the offer", ErrProtocol)
	}
	cut := make(chan struct{})
	s.control.cut = cut
	return s.control.during(ctx, s.broken, func(wctx context.Context) error {
		step, total := uint64(0), uint64(0)
		send := func(spec sharedproto.TensorSpec, data []byte) error {
			err := s.control.SendMessage(wctx, &sharedproto.Message{
				Type: sharedproto.TypeStageOutput, Lease: s.lease, Step: step,
				Tensor: spec, Data: data, SHA256: sharedproto.HashBytes(data),
			})
			step++
			return err
		}
		run := func(ctx context.Context, emit func([]uint64) error) error {
			return s.worker.Run(ctx, tokens, func(out []uint64) error {
				if total += uint64(len(out)); len(out) == 0 || total > s.offer.MaxSteps {
					return fmt.Errorf("%w: worker exceeded the offered tokens", ErrProtocol)
				}
				return emit(out)
			})
		}
		var err error
		if pace := s.worker.Pace(); pace != nil {
			s.fill.Begin()
			beat := pace.Stats().Beat
			stop, cancel := context.WithDeadline(wctx, began.Add(time.Duration(s.offer.DeadlineMs)*time.Millisecond-fillMargin))
			defer cancel()
			go func() {
				select {
				case <-cut:
					cancel()
				case <-stop.Done():
				}
			}()
			startFill := func(slots int) (int, <-chan error) {
				total := fillTotal(max(slots, pace.Stats().Sent), s.offer.MaxSteps)
				filled := make(chan error, 1)
				go func() { filled <- s.fill.Fill(wctx, total, stop.Done()) }()
				return total, filled
			}
			err = steadyReply(wctx, beat, run, func(slot []uint64, ended bool) error { return send(chainSlot(slot, ended)) }, startFill, stop.Done())
		} else {
			err = run(wctx, func(out []uint64) error { return send(ChainTokens(out)) })
		}
		if err != nil {
			return fmt.Errorf("%w: run: %w", errChainWorker, err)
		}
		return nil
	})
}

// ExchangeChainReceipt sends the requester's signed proposal for one chain
// stage and returns the receipt the donor countersigned.
func ExchangeChainReceipt(ctx context.Context, link Link, r reciprocity.Receipt, requester ed25519.PrivateKey) (*reciprocity.SignedReceipt, error) {
	return exchangeRequesterReceipt(ctx, link, r, requester)
}
