package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

var (
	// ErrChainFailed reports a chain that a donor could not finish. The caller
	// builds a new one and sends the conversation again.
	ErrChainFailed = errors.New("sharedrequester: chain failed")
	// ErrLinkDigest reports neighbours that disagree on what a link carried.
	ErrLinkDigest = errors.New("sharedrequester: link digests differ")
)

const (
	defaultChainStall = 10 * time.Second
	// The first token also waits for the whole prompt to be evaluated: six
	// stalls, and one more for every chainPromptStall prompt tokens.
	chainFirstTokenStalls = 6
	chainPromptStall      = 66
	// chainStepGrace lets the other donors finish a setup step after one
	// fails: only a donor that has answered can be told to stop. It is also
	// how long a later donor has to own up to a failure the first one reports.
	chainStepGrace = 2 * time.Second
)

// ChainRequest runs one reply on a chain of Skippy stages
// (docs/design/skippy-chain.md).
type ChainRequest struct {
	Manifest, TemplateHash string
	PromptTokens           []uint64
	LayerCount             uint64
	// Ranges are the half-open layer ranges, contiguous from 0 to LayerCount.
	// Routes[i] names the donor that runs Ranges[i]; all use one relay.
	Ranges                            [][2]uint64
	Routes                            []warmroute.RouteEntry
	MaxContext, MaxTokens, DeadlineMs uint64
	Sampling                          Sampling
	// ChatKey, if set, asks the donors to keep the prompt's state under it. All
	// of them must have announced that they can.
	ChatKey []byte
	// StallTimeoutMs fails a reply that stops arriving; 0 uses 10 s.
	StallTimeoutMs uint64
	// OnTokens receives the reply as it is generated.
	OnTokens func([]uint64)
	// OnEnd is called when the reply is complete. The chain goes on with filler
	// for a while, so that its length does not show, unless Finish is closed.
	OnEnd  func(tokens []uint64, timing *ChainTiming)
	Finish <-chan struct{}
	// opened, if set, is a chain set up beforehand for this request.
	opened *openedChain
}

// RequestChainShared builds a chain, runs the prompt on it and applies each
// donor's receipt. No donor receives the prompt unless every donor's link keys
// verify.
func (s *Service) RequestChainShared(ctx context.Context, req ChainRequest) (*PipelineResponse, error) {
	start := time.Now()
	resp, err := s.requestChain(ctx, req)
	if s != nil && s.Activity != nil {
		event := activity.Event{Kind: "shared_request", DurationMs: time.Since(start).Milliseconds()}
		if manifestRE.MatchString(req.Manifest) {
			event.Manifest = req.Manifest
		}
		if err == nil {
			event.Outcome, event.Tokens = "completed", uint64(len(resp.OutputTokens))
			event.Lease = resp.Stages[0].LeaseID
		} else {
			event.Outcome, event.Reason = sharedFailureActivity(err)
		}
		_ = s.Activity.Add(event)
	}
	return resp, err
}

func (s *Service) checkChain(req ChainRequest) error {
	n := len(req.Ranges)
	if s == nil || s.Ledger == nil || !manifestRE.MatchString(req.Manifest) || !templateHashRE.MatchString(req.TemplateHash) ||
		n < 2 || n > sharedproto.MaxChainStages || len(req.Routes) != n ||
		len(req.ChatKey) != 0 && len(req.ChatKey) != sharedproto.ChatKeyBytes ||
		len(req.PromptTokens) == 0 || len(req.PromptTokens) > sharedproto.MaxTokensPerFrame ||
		req.MaxContext == 0 || req.MaxContext > 1<<24 || uint64(len(req.PromptTokens)) > req.MaxContext ||
		req.MaxTokens > 1<<20 || req.DeadlineMs > sharedproto.MaxDeadlineMs {
		return ErrInvalidRequest
	}
	for _, tok := range req.PromptTokens {
		if tok > math.MaxUint32 {
			return ErrInvalidRequest
		}
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	next := uint64(0)
	donors := map[string]bool{}
	for i, r := range req.Ranges {
		route := req.Routes[i]
		if r[0] != next || r[1] <= r[0] || donors[route.DonorID] || route.Direct ||
			route.RelayURL != req.Routes[0].RelayURL ||
			(s.Denied != nil && s.Denied(route.DonorID)) ||
			(s.RelayAllowed != nil && !s.RelayAllowed(route.RelayURL, now().UTC())) {
			return ErrInvalidRequest
		}
		next, donors[route.DonorID] = r[1], true
	}
	if next != req.LayerCount {
		return ErrInvalidRequest
	}
	return nil
}

type chainDonorState struct {
	route   warmroute.RouteEntry
	peer    *sharednet.Peer
	session string
	lease   string
	keys    map[string]sharedproto.ChainKey
	closed  *sharedproto.Message
}

// recv returns the donor's next message, which must be of type want.
func (d *chainDonorState) recv(ctx context.Context, want sharedproto.Type) (*sharedproto.Message, error) {
	msg, err := d.peer.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: waiting for %s: %w", ErrChainFailed, want, err)
	}
	switch msg.Type {
	case want:
		return msg, nil
	case sharedproto.TypeStageDecline:
		return nil, fmt.Errorf("%w: %s", sharednode.ErrDeclined, msg.Reason)
	case sharedproto.TypeStageError:
		return nil, &reportedError{msg.Code}
	}
	return nil, fmt.Errorf("%w: got %s, want %s", ErrChainFailed, msg.Type, want)
}

// reportedError is a failure that a donor reported.
type reportedError struct{ code sharedproto.ErrorCode }

func (e *reportedError) Error() string {
	return fmt.Sprintf("%v: donor reported %s", ErrChainFailed, e.code)
}
func (e *reportedError) Unwrap() error { return ErrChainFailed }

// donorFailed names d, the donor on whose session a failure showed, and the
// others too when the cause may lie with one of them. Tokens pass through every
// stage before they are back at the first, so its reply, and its rehearsal while
// it loads, also fail or stall when a later stage does. A lost link has two ends.
func donorFailed(donors []*chainDonorState, d *chainDonorState, err error) error {
	failed := &DonorError{DonorID: d.route.DonorID, Err: err}
	var code sharedproto.ErrorCode
	var reported *reportedError
	if errors.As(err, &reported) {
		code = reported.code
	}
	if code == sharedproto.ErrCodeLinkLost ||
		d == donors[0] && (code == sharedproto.ErrCodeStageFailed || errors.Is(err, ErrTimeout)) {
		for _, o := range donors {
			if o != d {
				failed.Others = append(failed.Others, o.route.DonorID)
			}
		}
	}
	return failed
}

// each runs f for every donor at once and returns the first failure, after
// which the others have chainStepGrace to finish.
func each(ctx context.Context, donors []*chainDonorState, f func(context.Context, int, *chainDonorState) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	var grace *time.Timer
	for i, d := range donors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f(ctx, i, d); err != nil {
				once.Do(func() { first, grace = err, time.AfterFunc(chainStepGrace, cancel) })
			}
		}()
	}
	wg.Wait()
	if grace != nil {
		grace.Stop()
	}
	return first
}

// openedChain is a chain whose donors are ready for the prompt.
type openedChain struct {
	donors             []*chainDonorState
	chainID, requestID string
	requester          string
	reqKey             ed25519.PrivateKey
	maxTokens          uint64
	timing             *ChainTiming
}

// close releases the sessions with the donors. cancel tells those that accepted
// to stop, for a chain that did not finish.
func (o *openedChain) close(ctx context.Context, reason string) {
	if reason != "" {
		cancelChain(ctx, o.donors, reason)
	}
	for _, d := range o.donors {
		if d.peer != nil {
			d.peer.Close()
		}
	}
}

// openChain offers every stage and links them, leaving the chain waiting for
// its prompt, which it does not look at.
func (s *Service) openChain(ctx context.Context, req ChainRequest) (opened *openedChain, err error) {
	now := s.Now
	if now == nil {
		now = time.Now
	}
	deadline := req.DeadlineMs
	if deadline == 0 {
		deadline = sharedproto.MaxDeadlineMs
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = sharednode.DefaultMaxTokens
	}
	reqKey, err := s.newRequesterKey()
	if err != nil {
		return nil, err
	}
	requester := identity.NodeID(reqKey.Public().(ed25519.PublicKey))
	ids := make([]string, 2)
	for i := range ids {
		if ids[i], err = randomSessionID(); err != nil {
			return nil, err
		}
	}
	chainID, requestID := "chain-"+ids[0][len("session-"):], "request-"+ids[1][len("session-"):]

	donors := make([]*chainDonorState, len(req.Ranges))
	for i, route := range req.Routes {
		donors[i] = &chainDonorState{route: route, session: route.SessionID}
		if donors[i].session == "" {
			if donors[i].session, err = randomSessionID(); err != nil {
				return nil, err
			}
		}
	}
	o := &openedChain{donors: donors, chainID: chainID, requestID: requestID, requester: requester,
		reqKey: reqKey, maxTokens: maxTokens}
	defer func() {
		if err != nil {
			reason := failedChain
			if errors.Is(context.Cause(ctx), errStandbyDropped) {
				reason = sharedproto.CancelUnused
			}
			o.close(ctx, reason)
		}
	}()

	// Offer every stage and check each donor's link keys.
	count := uint64(len(donors))
	splits := make([]uint64, 0, count-1)
	for _, r := range req.Ranges[1:] {
		splits = append(splits, r[0])
	}
	digest := sharedproto.HashBytes([]byte("chain tokens i64"))
	timing := &ChainTiming{StageSetupMs: make([]int64, len(donors))}
	mark := time.Now()
	lap := func() int64 {
		took := time.Since(mark)
		mark = mark.Add(took)
		return took.Milliseconds()
	}
	err = each(ctx, donors, func(ctx context.Context, i int, d *chainDonorState) error {
		donorErr := func(err error) error { return &DonorError{DonorID: d.route.DonorID, Err: err} }
		peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
			RelayURL: d.route.RelayURL, RelayTicket: d.route.RelayTicket, SessionID: d.session,
			Role: relaywire.RoleRequester, Mode: sharedflow.ModePipeline, HTTP: s.HTTP, Now: now,
			PeerID: d.route.DonorID,
		})
		if err != nil {
			return donorErr(fmt.Errorf("%w: %w", ErrChainFailed, err))
		}
		d.peer = peer
		var chatKey []byte
		if i == 0 {
			chatKey = req.ChatKey
		}
		offered := time.Now()
		if err := peer.SendMessage(ctx, &sharedproto.Message{
			Type: sharedproto.TypeStageOffer, Man: req.Manifest, Stage: sharednode.ChainStage, Req: requestID,
			MaxSteps: maxTokens, DeadlineMs: deadline, InputSpecDigest: digest, OutputSpecDigest: digest,
			ContextLen: req.MaxContext, Batch: 1, Session: d.session, RelayTicket: d.route.RelayTicket,
			Chain: chainID, StageIndex: uint64(i), StageCount: count,
			LayerStart: req.Ranges[i][0], LayerEnd: req.Ranges[i][1], ChainSplits: splits,
			Keep: len(req.ChatKey) > 0, ChatKey: chatKey,
			Sampling: sharedproto.Sampling{
				TemperatureMilli: req.Sampling.TemperatureMilli, TopPMilli: req.Sampling.TopPMilli,
				TopK: req.Sampling.TopK, Seed: req.Sampling.Seed,
			},
		}); err != nil {
			return donorErr(fmt.Errorf("%w: offer: %w", ErrChainFailed, err))
		}
		accept, err := d.recv(ctx, sharedproto.TypeStageAccept)
		if err != nil {
			return donorErr(err)
		}
		s.checkAnswer(d.route, time.Since(offered), now())
		d.lease, d.keys = accept.Lease, map[string]sharedproto.ChainKey{}
		send, receive := sharednode.ChainLinkNames(uint64(i), count)
		for _, k := range accept.LinkKeys {
			if (k.Link != send || !k.Send) && (k.Link != receive || k.Send) {
				return donorErr(fmt.Errorf("%w: unexpected link %s", ErrChainFailed, k.Link))
			}
			if err := chain.VerifyLinkKey(d.route.DonorID, chain.LinkKey{
				Manifest: req.Manifest, Chain: chainID, Link: k.Link, Stage: uint32(i), Send: k.Send, PublicKey: k.PublicKey,
			}, k.Signature); err != nil {
				return donorErr(fmt.Errorf("%w: donor %d: %w", ErrChainFailed, i, err))
			}
			d.keys[k.Link] = k
		}
		if len(d.keys) != 2 {
			return donorErr(fmt.Errorf("%w: donor %d offered %d link keys", ErrChainFailed, i, len(d.keys)))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	timing.OfferMs = lap()

	// Give each donor its two links, each with a fresh session and ticket.
	type meeting struct{ session, ticket string }
	meetings := map[string]meeting{}
	for i := range donors {
		send, _ := sharednode.ChainLinkNames(uint64(i), count)
		session, err := randomSessionID()
		if err != nil {
			return nil, err
		}
		var ticket [16]byte
		if _, err := rand.Read(ticket[:]); err != nil {
			return nil, err
		}
		meetings[send] = meeting{session, "chain-" + hex.EncodeToString(ticket[:])}
	}
	err = each(ctx, donors, func(ctx context.Context, i int, d *chainDonorState) error {
		msg := &sharedproto.Message{Type: sharedproto.TypeChainLink, Lease: d.lease, Chain: chainID}
		send, receive := sharednode.ChainLinkNames(uint64(i), count)
		for _, link := range []string{send, receive} {
			peer := donors[(uint64(i)+count-1)%count]
			if link == send {
				peer = donors[(uint64(i)+1)%count]
			}
			key := peer.keys[link]
			msg.Links = append(msg.Links, sharedproto.ChainEnd{
				Link: link, Session: meetings[link].session, RelayTicket: meetings[link].ticket,
				PeerID: peer.route.DonorID, PeerKey: key.PublicKey, PeerSignature: key.Signature,
			})
		}
		if err := d.peer.SendMessage(ctx, msg); err != nil {
			return &DonorError{DonorID: d.route.DonorID, Err: fmt.Errorf("%w: chain_link: %w", ErrChainFailed, err)}
		}
		wait := s.chainSetup
		if wait == 0 {
			wait = sharedflow.ChainSetupTTL
		}
		rctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		if _, err := d.recv(rctx, sharedproto.TypeChainReady); err != nil {
			if ctx.Err() == nil && rctx.Err() == context.DeadlineExceeded {
				err = fmt.Errorf("%w: the stage did not load", ErrTimeout)
			}
			return donorFailed(donors, d, err)
		}
		timing.StageSetupMs[i] = time.Since(mark).Milliseconds()
		return nil
	})
	if err != nil {
		return nil, err
	}

	timing.SetupMs = lap()
	o.timing = timing
	return o, nil
}

func (s *Service) requestChain(ctx context.Context, req ChainRequest) (resp *PipelineResponse, err error) {
	o := req.opened
	if err := s.checkChain(req); err != nil {
		if o != nil {
			o.close(ctx, failedChain)
		}
		return nil, err
	}
	now := s.Now
	if now == nil {
		now = time.Now
	}
	deadline := req.DeadlineMs
	if deadline == 0 {
		deadline = sharedproto.MaxDeadlineMs
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(deadline)*time.Millisecond)
	defer cancel()
	prepared := o != nil
	if !prepared {
		if o, err = s.openChain(ctx, req); err != nil {
			return nil, err
		}
	}
	defer func() {
		reason := ""
		if err != nil {
			reason = failedChain
		}
		o.close(ctx, reason)
	}()
	donors, chainID, requestID := o.donors, o.chainID, o.requestID
	requester, reqKey, maxTokens := o.requester, o.reqKey, o.maxTokens
	timing := o.timing
	if prepared {
		// The set-up was not part of this reply's wait.
		timing.Prepared, timing.OfferMs, timing.SetupMs = true, 0, 0
	}
	mark := time.Now()
	lap := func() int64 {
		took := time.Since(mark)
		mark = mark.Add(took)
		return took.Milliseconds()
	}

	start := now()
	onTokens, first, last := req.OnTokens, time.Time{}, time.Time{}
	var passes []passSample
	req.OnTokens = func(tokens []uint64) {
		now := time.Now()
		if first.IsZero() {
			first = now
		} else {
			passes = append(passes, passSample{tokens: len(tokens), took: now.Sub(last)})
		}
		last = now
		if onTokens != nil {
			onTokens(tokens)
		}
	}
	onEnd := req.OnEnd
	req.OnEnd = func(tokens []uint64, _ *ChainTiming) {
		if onEnd == nil {
			return
		}
		sofar := *timing
		if !first.IsZero() {
			sofar.FirstTokenMs, sofar.DecodeMs = first.Sub(mark).Milliseconds(), last.Sub(first).Milliseconds()
			sofar.Pass = summarizePasses(passes)
		}
		onEnd(tokens, &sofar)
	}
	out, err := s.runChain(ctx, req, chainID, maxTokens, donors)
	if err != nil {
		return nil, err
	}
	if !first.IsZero() {
		timing.FirstTokenMs, timing.DecodeMs = first.Sub(mark).Milliseconds(), last.Sub(first).Milliseconds()
		timing.Pass = summarizePasses(passes)
		mark = last
	}
	for i, d := range donors {
		if next := donors[(i+1)%len(donors)]; d.closed.OutputDigest != next.closed.InputDigest {
			return nil, &DonorError{DonorID: d.route.DonorID, Err: fmt.Errorf("%w: from donor %d", ErrLinkDigest, i)}
		}
	}

	resp = &PipelineResponse{Manifest: req.Manifest, OutputTokens: out}
	for i, d := range donors {
		steps := [2]uint64{0, 1}
		signed, err := sharednode.ExchangeChainReceipt(ctx, d.peer, reciprocity.Receipt{
			Kind: reciprocity.KindStageSteps, Manifest: req.Manifest, Stage: sharednode.ChainStage, Lease: d.lease,
			Donor: d.route.DonorID, Requester: requester, Units: 1, Steps: &steps,
			InHash: d.closed.InputDigest, OutHash: d.closed.OutputDigest,
			Start: start.UnixMilli(), End: now().UnixMilli(),
		}, reqKey)
		if err != nil {
			return nil, &DonorError{DonorID: d.route.DonorID, Err: fmt.Errorf("%w: donor %d: %w", ErrReceiptRejected, i, err)}
		}
		applied, err := s.applyReceipt(*signed, requester, now())
		if err != nil {
			return nil, &DonorError{DonorID: d.route.DonorID, Err: fmt.Errorf("%w: %w", ErrReceiptRejected, err)}
		}
		resp.Stages = append(resp.Stages, PipelineStageResult{
			Stage: sharednode.ChainStage, SessionID: d.session, RequestID: requestID, LeaseID: d.lease,
			DonorID: d.route.DonorID, ReceiptID: applied.ReceiptID, Attempts: 1, Receipt: &applied,
		})
	}
	timing.CloseMs = lap()
	resp.Timing = timing
	return resp, nil
}

// runChain sends the prompt to the first donor, collects the reply and closes
// every stage. Any donor speaking up during the reply ends it.
func (s *Service) runChain(ctx context.Context, req ChainRequest, chainID string, maxTokens uint64,
	donors []*chainDonorState) ([]uint64, error) {
	ctx, fail := context.WithCancelCause(ctx)
	var readers sync.WaitGroup
	defer readers.Wait()
	defer fail(nil)
	// Later donors say nothing until they close, unless something went wrong.
	for _, d := range donors[1:] {
		readers.Add(1)
		go func() {
			defer readers.Done()
			msg, err := d.recv(ctx, sharedproto.TypeChainClosed)
			if err != nil {
				fail(donorFailed(donors, d, err))
				return
			}
			d.closed = msg
		}()
	}
	failure := func(err error) error {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	}

	first := donors[0]
	firstErr := func(err error) error { return donorFailed(donors, first, err) }
	spec, data := sharednode.ChainTokens(req.PromptTokens)
	if err := first.peer.SendMessage(ctx, &sharedproto.Message{
		Type: sharedproto.TypeStageInput, Lease: first.lease, Tensor: spec, Data: data, SHA256: sharedproto.HashBytes(data),
	}); err != nil {
		return nil, failure(firstErr(fmt.Errorf("%w: send prompt: %w", ErrChainFailed, err)))
	}
	stall := time.Duration(req.StallTimeoutMs) * time.Millisecond
	if stall == 0 {
		stall = defaultChainStall
	}
	var out []uint64
	// Slots without tokens do not show that the reply is still coming, but a
	// token waits for the next slot, so one slot more is allowed.
	last := time.Now()
	progress := last.Add(firstTokenWait(stall, len(req.PromptTokens)))
	giveUp := progress
	ended := false
	for {
		rctx, cancel := context.WithDeadline(ctx, giveUp)
		msg, err := first.peer.RecvMessage(rctx)
		stalled := rctx.Err() == context.DeadlineExceeded
		cancel()
		switch {
		case err != nil && context.Cause(ctx) != nil:
			return nil, context.Cause(ctx)
		case err != nil && stalled:
			return nil, firstErr(fmt.Errorf("%w: the reply stopped arriving", ErrTimeout))
		case err != nil:
			return nil, firstErr(fmt.Errorf("%w: %w", ErrChainFailed, err))
		case msg.Type == sharedproto.TypeChainClosed:
			first.closed = msg
		case msg.Type == sharedproto.TypeStageOutput:
			tokens, end, err := sharednode.ReplyFromChain(msg.Tensor, msg.Data)
			if err != nil || uint64(len(out)+len(tokens)) > maxTokens || ended && (!end || len(tokens) > 0) {
				return nil, firstErr(fmt.Errorf("%w: bad output", ErrChainFailed))
			}
			if ended {
				continue
			}
			now := time.Now()
			if end {
				// The rest is filler. Only the request's deadline bounds it.
				ended, giveUp = true, now.Add(sharedproto.MaxDeadlineMs*time.Millisecond)
				if len(tokens) > 0 {
					out = append(out, tokens...)
					if req.OnTokens != nil {
						req.OnTokens(tokens)
					}
				}
				req.OnEnd(slices.Clone(out), nil)
				stopFinish := s.finishEarly(ctx, req.Finish, first, chainID)
				defer stopFinish()
				continue
			}
			if len(tokens) == 0 {
				giveUp, last = progress.Add(min(now.Sub(last), stall)), now
				continue
			}
			progress = now.Add(stall)
			giveUp, last = progress, now
			out = append(out, tokens...)
			if req.OnTokens != nil {
				req.OnTokens(tokens)
			}
			continue
		case msg.Type == sharedproto.TypeStageError:
			// The first stage also fails when a later one stops. A later donor
			// whose worker exited says so within moments, and then it is the
			// one a retry must leave out.
			if msg.Code == sharedproto.ErrCodeStageFailed {
				select {
				case <-ctx.Done():
					return nil, context.Cause(ctx)
				case <-time.After(chainStepGrace):
				}
			}
			return nil, firstErr(&reportedError{msg.Code})
		default:
			return nil, firstErr(fmt.Errorf("%w: unexpected %s", ErrChainFailed, msg.Type))
		}
		break
	}
	for _, d := range donors[1:] {
		if err := d.peer.SendMessage(ctx, &sharedproto.Message{
			Type: sharedproto.TypeChainClose, Lease: d.lease, Chain: chainID,
		}); err != nil {
			return nil, failure(&DonorError{DonorID: d.route.DonorID, Err: fmt.Errorf("%w: chain_close: %w", ErrChainFailed, err)})
		}
	}
	closing, cancel := context.WithTimeout(context.Background(), stall)
	defer cancel()
	defer context.AfterFunc(closing, func() {
		if closing.Err() == context.DeadlineExceeded {
			fail(fmt.Errorf("%w: a donor did not close", ErrTimeout))
		}
	})()
	readers.Wait()
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	return out, nil
}

// finishEarly asks the first donor to stop sending filler once finish is closed.
// The function it returns ends the wait for that.
func (s *Service) finishEarly(ctx context.Context, finish <-chan struct{}, first *chainDonorState, chainID string) func() {
	waiting, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-finish:
			// Fails harmlessly if the filler has just ended. Not cut off by the
			// end of the wait: a message half sent would block the session.
			_ = first.peer.SendMessage(ctx, &sharedproto.Message{
				Type: sharedproto.TypeChainClose, Lease: first.lease, Chain: chainID,
			})
		case <-waiting.Done():
		}
	}()
	return func() { cancel(); <-done }
}

// failedChain is the stage_cancel reason for a chain that will not finish.
const failedChain = "relay_lost"

// cancelChain tells every donor that accepted to stop, even after ctx ended.
func cancelChain(ctx context.Context, donors []*chainDonorState, reason string) {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer stop()
	var wg sync.WaitGroup
	for _, d := range donors {
		if d.peer == nil || d.lease == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Fails harmlessly for a donor whose session already ended.
			_ = d.peer.SendMessage(ctx, &sharedproto.Message{
				Type: sharedproto.TypeStageCancel, Lease: d.lease, Reason: reason,
			})
		}()
	}
	wg.Wait()
}

// firstTokenWait is how long a chain may take over a prompt before the
// requester gives up on it. The request's deadline still applies.
func firstTokenWait(stall time.Duration, prompt int) time.Duration {
	return chainFirstTokenStalls*stall + time.Duration(prompt)*stall/chainPromptStall
}
