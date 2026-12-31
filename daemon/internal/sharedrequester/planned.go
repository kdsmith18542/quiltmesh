package sharedrequester

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

var (
	// ErrSharedFull reports that Shared mode is full right now: the tracker's
	// line is full, an address already holds its limit, or the wait timed out.
	ErrSharedFull = errors.New("sharedrequester: shared mode is full")
	// ErrPartialReply wraps a reply that failed after tokens had arrived. The
	// tokens already streamed stay with the caller; no retry is attempted.
	ErrPartialReply = errors.New("sharedrequester: partial reply")
)

const (
	plannedMaxWait       = 5 * time.Minute
	plannedRetryDefault  = 5 * time.Second
	plannedRelayFullWait = 5 * time.Second
	// plannedReuseAsks bounds how often a tracker is asked for the donors of a
	// chain that lost a link, plannedRetryDefault apart. They need a moment to
	// be listed again.
	plannedReuseAsks = 6
)

// NoRouteError reports that even all helping and busy donors cannot run the
// model. Needed is the estimated number of donors still missing.
type NoRouteError struct{ Needed int }

func (e *NoRouteError) Error() string {
	if e == nil || e.Needed < 1 {
		return "sharedrequester: no eligible relay-only route"
	}
	return fmt.Sprintf("sharedrequester: no route, %d more donors needed", e.Needed)
}

func (e *NoRouteError) Unwrap() error { return ErrNoRoute }

// DonorError names the donor whose stage failed. Chain failures wrap it so a
// planned request can retry without that donor before any text arrives.
type DonorError struct {
	DonorID string
	// Others are the chain's other donors when the failure does not show
	// which of them caused it.
	Others []string
	Err    error
}

func (e *DonorError) Error() string {
	if e == nil {
		return "sharedrequester: donor failed"
	}
	if e.DonorID == "" {
		return fmt.Sprintf("sharedrequester: donor failed: %v", e.Err)
	}
	return fmt.Sprintf("sharedrequester: donor %s: %v", e.DonorID, e.Err)
}

func (e *DonorError) Unwrap() error { return e.Err }

// PlannedRequest is a reply on a chain of donors the tracker planned.
type PlannedRequest struct {
	Model        chainplan.Model
	TemplateHash string
	PromptTokens []uint64
	MaxTokens    uint64
	DeadlineMs   uint64
	Sampling     Sampling
	// Chat names the conversation this is a reply in, so that its donors can
	// keep what they computed for the next one. Empty keeps nothing.
	Chat     string
	OnTokens func([]uint64)
	OnWait   func(position int)
	// OnConnect is called once a route has been verified and the chain is
	// about to connect to its donors.
	OnConnect func()
}

type plannedHop struct {
	ann        tracker.RouteAnnounceRequest
	start, end int
	maintainer *rolecert.VerifiedCertificate
}

type plannedAsk struct {
	stages       []plannedHop
	ticket       string
	trackerURL   string
	position     int
	retrySeconds int
	reason       string
	needed       int
}

// validatePlanned checks the request and fills in first-version defaults.
func (s *Service) validatePlanned(req PlannedRequest) (maxTokens, deadlineMs uint64, err error) {
	if s == nil || s.Ledger == nil || req.Model.Layers <= 0 ||
		!manifestRE.MatchString(req.Model.Manifest) || !templateHashRE.MatchString(req.TemplateHash) ||
		len(req.PromptTokens) == 0 || len(req.PromptTokens) > sharedproto.MaxTokensPerFrame ||
		len(req.PromptTokens) > chainplan.ContextTokens {
		return 0, 0, ErrInvalidRequest
	}
	for _, tok := range req.PromptTokens {
		if tok > math.MaxUint32 {
			return 0, 0, ErrInvalidRequest
		}
	}
	maxTokens = req.MaxTokens
	if maxTokens == 0 {
		maxTokens = sharednode.DefaultMaxTokens
	}
	if maxTokens > chainplan.MaxReplyTokens {
		return 0, 0, ErrInvalidRequest
	}
	deadlineMs = req.DeadlineMs
	if deadlineMs == 0 {
		deadlineMs = sharednode.DefaultDeadlineMs
	}
	if deadlineMs > sharedproto.MaxDeadlineMs ||
		req.Sampling.TemperatureMilli > 10000 || req.Sampling.TopPMilli > 1000 || req.Sampling.TopK > 10000 {
		return 0, 0, ErrInvalidRequest
	}
	return maxTokens, deadlineMs, nil
}

// RequestPlannedChain asks trackers for a chain that runs req.Model, verifies
// every signed announcement and stage range, and runs the existing chain
// request. It joins the waiting line when everything is busy, treats a full
// relay as busy, and retries once without a donor that fails before text
// arrives. When any donor of the chain may have caused the failure, the retry
// leaves out all of them if enough others are free. A donor that reported a lost
// link may be used once more if there is no route without it. Without a planner
// endpoint it plans from the plain donor list.
func (s *Service) RequestPlannedChain(ctx context.Context, req PlannedRequest) (*PipelineResponse, error) {
	maxTokens, deadlineMs, err := s.validatePlanned(req)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.tails.cut(ctx)
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn()
	began := time.Now()
	var inFailed time.Duration // spent in chains that failed
	failedChains := 0
	var exclude, doubtful []string
	var ticket, ticketURL string
	retried := false
	var failure error // why the first chain failed
	// reuse counts the asks left for the donors of a chain that lost a link, and
	// ended holds its sessions, which a tracker may still list.
	reuse, reusing := 0, false
	var ended []string
	avoid := s.avoid.list(start)
	chat := chatID(req)
	chatKey, again := s.chats.open(chat, start)
	defer clear(chatKey)
	// A chain set up while the message was typed, if it suits the request.
	standby := s.standby.take(ctx, req, maxTokens, deadlineMs)
	defer func() { standby.drop() }()
	for {
		if err := ctx.Err(); err != nil {
			s.leavePlannedTicket(ticketURL, req.Model.Manifest, ticket)
			return nil, err
		}
		if nowFn().Sub(start) >= plannedMaxWait {
			s.leavePlannedTicket(ticketURL, req.Model.Manifest, ticket)
			return nil, ErrSharedFull
		}
		var ask plannedAsk
		ready := standby
		standby = nil
		if ready != nil {
			ask = ready.ask
		} else if ask, err = s.fetchPlannedRoute(ctx, req.Model, ticket, ticketURL, slices.Concat(exclude, doubtful, avoid), again, nowFn().UTC()); err != nil {
			s.leavePlannedTicket(ticketURL, req.Model.Manifest, ticket)
			return nil, err
		}
		ticket, ticketURL = ask.ticket, ask.trackerURL
		if len(avoid)+len(doubtful) > 0 && len(ask.stages) == 0 {
			// A doubtful donor is better than none. Those from before this
			// request come back first.
			if len(avoid) == 0 {
				doubtful = nil
			}
			avoid = nil
			continue
		}
		if reusing && (len(ask.stages) == 0 && ask.reason != "full" || endedStage(ask.stages, ended)) {
			if reuse--; reuse <= 0 {
				s.leavePlannedTicket(ticketURL, req.Model.Manifest, ticket)
				return nil, failure
			}
			if len(ask.stages) > 0 {
				s.leavePlannedTicket(ticketURL, req.Model.Manifest, ticket)
				ticket, ticketURL = "", ""
			}
			if err := s.pause(ctx, plannedRetryDefault); err != nil {
				s.leavePlannedTicket(ticketURL, req.Model.Manifest, ticket)
				return nil, err
			}
			continue
		}
		switch {
		case !reusing && lostLink(failure) && len(ask.stages) == 0 && ask.position <= 0 && ask.reason != "full":
			// No route without the donor that reported the link. Its connection
			// may be back.
			reusing, reuse, exclude = true, plannedReuseAsks, nil
			continue
		case failure != nil && len(ask.stages) == 0 && ask.position <= 0 && ask.reason != "full":
			// Without the donor that failed there is no chain. The missing
			// donor is not what went wrong.
			return nil, failure
		case ask.reason == "full":
			return nil, ErrSharedFull
		case ask.reason == "no_route":
			needed := ask.needed
			if needed < 1 {
				needed = 1
			}
			return nil, &NoRouteError{Needed: needed}
		case len(ask.stages) == 0 && ask.position > 0:
			if req.OnWait != nil {
				req.OnWait(ask.position)
			}
			d := time.Duration(ask.retrySeconds) * time.Second
			if d <= 0 {
				d = plannedRetryDefault
			}
			if err := s.pause(ctx, d); err != nil {
				s.leavePlannedTicket(ticketURL, req.Model.Manifest, ticket)
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, err
			}
			continue
		case len(ask.stages) > 0:
			if req.OnConnect != nil {
				req.OnConnect()
			}
			chainReq := plannedChainRequest(req, ask.stages, maxTokens, deadlineMs)
			var kept []chainplan.Stage
			if len(chatKey) > 0 && keepsChats(ask.stages) {
				chainReq.ChatKey, kept = slices.Clone(chatKey), plannedStages(ask.stages)
			}
			if ready != nil {
				chainReq.opened, chainReq.Sampling = ready.chain, ready.sampling
			}
			var sawToken bool
			var streamed []uint64
			chainReq.OnTokens = func(tokens []uint64) {
				if len(tokens) > 0 {
					sawToken = true
					streamed = append(streamed, tokens...)
				}
				if req.OnTokens != nil {
					req.OnTokens(tokens)
				}
			}
			leave := func() { s.leavePlannedTicket(ask.trackerURL, req.Model.Manifest, ticket) }
			tried := time.Now()
			resp, early, err := s.requestWithTail(ctx, chainReq, leave)
			if err == nil {
				if resp.Timing != nil {
					resp.Timing.RouteMs = (tried.Sub(began) - inFailed).Milliseconds()
					resp.Timing.FailedMs, resp.Timing.Failed = inFailed.Milliseconds(), failedChains
				}
				s.chats.ran(chat, kept, nowFn())
				if !early {
					leave()
				}
				markPlannedMaintainer(resp, ask.stages)
				return resp, nil
			}
			if ready != nil && !sawToken && ctx.Err() == nil {
				// It went stale while it waited. Start over as if there had
				// been none.
				leave()
				ticket, ticketURL = "", ""
				continue
			}
			inFailed += time.Since(tried)
			failedChains++
			if ctx.Err() != nil {
				s.leavePlannedTicket(ask.trackerURL, req.Model.Manifest, ticket)
				return nil, ctx.Err()
			}
			if !errors.Is(err, sharednet.ErrRelayFull) {
				again = nil // donors drop what they kept when a chain fails
				s.chats.ran(chat, nil, nowFn())
			}
			if errors.Is(err, sharednet.ErrRelayFull) && !sawToken {
				// A full relay is busy, not a failed donor: release the held
				// route, wait, and ask again.
				s.leavePlannedTicket(ask.trackerURL, req.Model.Manifest, ticket)
				ticket, ticketURL = "", ""
				if werr := s.pause(ctx, plannedRelayFullWait); werr != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					return nil, werr
				}
				continue
			}
			var donorErr *DonorError
			failed := errors.As(err, &donorErr) && donorErr.DonorID != ""
			// A failure that may be another donor's says nothing about this one.
			if failed && len(donorErr.Others) == 0 && !errors.Is(err, sharednode.ErrDeclined) {
				s.avoid.add(donorErr.DonorID, nowFn(), avoidFailedDonor)
			}
			if sawToken {
				s.leavePlannedTicket(ask.trackerURL, req.Model.Manifest, ticket)
				partial := &PipelineResponse{Manifest: req.Model.Manifest, OutputTokens: append([]uint64(nil), streamed...)}
				return partial, fmt.Errorf("%w: %w", ErrPartialReply, err)
			}
			if !retried && failed {
				retried, failure = true, err
				if !slices.Contains(exclude, donorErr.DonorID) {
					exclude = append(exclude, donorErr.DonorID)
				}
				doubtful = donorErr.Others
				for _, st := range ask.stages {
					ended = append(ended, st.ann.Hint.SessionID)
				}
				// Keep the ticket: asking again with it releases its hold and
				// plans without the failed donor (tracker allows two grants).
				continue
			}
			s.leavePlannedTicket(ask.trackerURL, req.Model.Manifest, ticket)
			return nil, err
		default:
			s.leavePlannedTicket(ask.trackerURL, req.Model.Manifest, ticket)
			return nil, ErrNoRoute
		}
	}
}

// lostLink reports whether a donor said that a link between donors was lost.
func lostLink(err error) bool {
	var reported *reportedError
	return errors.As(err, &reported) && reported.code == sharedproto.ErrCodeLinkLost
}

// endedStage reports whether a stage is still listed under one of the sessions.
func endedStage(stages []plannedHop, sessions []string) bool {
	return slices.ContainsFunc(stages, func(st plannedHop) bool {
		return slices.Contains(sessions, st.ann.Hint.SessionID)
	})
}

func (s *Service) pause(ctx context.Context, d time.Duration) error {
	if s.wait != nil {
		return s.wait(ctx, d)
	}
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Service) leavePlannedTicket(trackerURL, manifest, ticket string) {
	if s == nil || trackerURL == "" || ticket == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = tracker.NewClient(trackerURL, s.HTTP).LeaveChain(ctx, manifest, ticket)
}

func plannedChainRequest(req PlannedRequest, stages []plannedHop, maxTokens, deadlineMs uint64) ChainRequest {
	ranges := make([][2]uint64, len(stages))
	routes := make([]warmroute.RouteEntry, len(stages))
	for i, st := range stages {
		ranges[i] = [2]uint64{uint64(st.start), uint64(st.end)}
		routes[i] = st.ann.Hint.WarmRouteEntry()
	}
	return ChainRequest{
		Manifest: req.Model.Manifest, TemplateHash: req.TemplateHash,
		PromptTokens: append([]uint64(nil), req.PromptTokens...),
		LayerCount:   uint64(req.Model.Layers), Ranges: ranges, Routes: routes,
		MaxContext: chainplan.ContextTokens, MaxTokens: maxTokens, DeadlineMs: deadlineMs,
		Sampling: req.Sampling,
	}
}

func markPlannedMaintainer(resp *PipelineResponse, stages []plannedHop) {
	if resp == nil {
		return
	}
	for i := range resp.Stages {
		if i >= len(stages) || stages[i].maintainer == nil {
			continue
		}
		labels, err := rolecert.DeriveLabels(rolecert.LabelInput{
			Operator: stages[i].maintainer, SpotCheck: rolecert.SpotCheckNone,
		})
		if err == nil {
			resp.Stages[i].Labels = &labels
		}
	}
}

// MaintainerUsed reports whether any stage ran on a verified maintainer node.
func (r *PipelineResponse) MaintainerUsed() bool {
	if r == nil {
		return false
	}
	for _, st := range r.Stages {
		if st.Labels != nil && st.Labels.Verification.OperatorRole {
			return true
		}
	}
	return false
}

// fetchPlannedRoute asks configured trackers for a route, a line place or a
// reason, and falls back to planning from the plain donor list when no tracker
// can plan.
func (s *Service) fetchPlannedRoute(ctx context.Context, m chainplan.Model, ticket, ticketURL string, exclude []string, again []chainplan.Stage, now time.Time) (plannedAsk, error) {
	var urls []string
	if ticketURL != "" {
		urls = append(urls, ticketURL)
	}
	for _, base := range s.trackers.Order(s.TrackerURLs) {
		if ticketURL != "" && strings.TrimRight(base, "/") == strings.TrimRight(ticketURL, "/") {
			continue
		}
		urls = append(urls, base)
	}
	var lastErr error
	// A tracker that has just started knows no donors yet, so its "no route" is
	// final only when no other tracker has one. "Full" is: there is one line.
	noRoute := 0
	for _, base := range urls {
		if noRoute > 0 && s.trackers.Down(base) {
			break
		}
		tk := ""
		if ticketURL != "" && strings.TrimRight(base, "/") == strings.TrimRight(ticketURL, "/") {
			tk = ticket
		}
		var resp tracker.ChainResponse
		err := s.trackers.Ask(ctx, base, s.HTTP, func(ctx context.Context, cli *tracker.Client) (err error) {
			resp, err = cli.Chain(ctx, m.Manifest, tk, exclude, again, chainplan.ContextTokens)
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return plannedAsk{}, ctx.Err()
			}
			lastErr = err
			continue
		}
		switch {
		case len(resp.Stages) > 0:
			stages, err := s.checkChainStages(m, resp.Stages, exclude, now)
			if err != nil {
				lastErr = err
				continue
			}
			return plannedAsk{stages: stages, ticket: resp.Ticket, trackerURL: base}, nil
		case resp.Ticket != "" && resp.Position > 0:
			return plannedAsk{ticket: resp.Ticket, trackerURL: base, position: resp.Position, retrySeconds: resp.RetrySeconds}, nil
		case resp.Reason == "full":
			return plannedAsk{reason: "full"}, nil
		case resp.Reason == "no_route":
			if needed := max(1, resp.Needed); noRoute == 0 || needed < noRoute {
				noRoute = needed
			}
		default:
			lastErr = errors.New("tracker returned neither a chain, a line place nor a reason")
		}
	}
	if noRoute > 0 {
		return plannedAsk{reason: "no_route", needed: noRoute}, nil
	}
	stages, needed, err := s.localPlannedRoute(ctx, m, exclude, again, now)
	if err == nil {
		return plannedAsk{stages: stages}, nil
	}
	if errors.Is(err, ErrNoRoute) {
		return plannedAsk{reason: "no_route", needed: needed}, nil
	}
	if lastErr != nil && errors.Is(err, ErrDiscoveryUnavailable) {
		return plannedAsk{}, fmt.Errorf("%w: %v", err, lastErr)
	}
	return plannedAsk{}, err
}

// checkChainStages verifies the tracker's proposed stages against the signed
// announcements they carry and the model being requested.
func (s *Service) checkChainStages(m chainplan.Model, stages []tracker.ChainStage, exclude []string, now time.Time) ([]plannedHop, error) {
	if len(stages) < 2 || len(stages) > sharedproto.MaxChainStages || m.Layers <= 0 {
		return nil, errors.New("chain has an invalid number of stages")
	}
	out := make([]plannedHop, 0, len(stages))
	seen := map[string]bool{}
	next := 0
	relay := ""
	for _, st := range stages {
		if err := tracker.VerifyRouteAnnounce(st.Announce, now); err != nil {
			return nil, err
		}
		h := st.Announce.Hint
		if h.Manifest != m.Manifest || h.Stage != tracker.ChainStageID {
			return nil, errors.New("stage announcement is for another model or stage")
		}
		if uint64(h.ContextMax) < chainplan.ContextTokens {
			return nil, errors.New("stage donor supports too little context")
		}
		if s.Denied != nil && s.Denied(h.DonorID) {
			return nil, errors.New("stage donor is denied")
		}
		if slices.Contains(exclude, h.DonorID) {
			return nil, errors.New("stage donor is excluded")
		}
		if seen[h.DonorID] {
			return nil, errors.New("donor appears twice in a chain")
		}
		seen[h.DonorID] = true
		hs, he := int(h.LayerStart), int(h.LayerEnd)
		ss, se := int(st.LayerStart), int(st.LayerEnd)
		if hs < 0 || he > m.Layers || hs >= he || (hs == 0 && he == m.Layers) ||
			m.ValidateRun(uint64(hs), uint64(he)) != nil {
			return nil, errors.New("invalid donor layer range")
		}
		if ss < hs || se > he || ss >= se || se > m.Layers || ss != next ||
			m.ValidateRun(uint64(ss), uint64(se)) != nil {
			return nil, errors.New("stage range is outside its announcement or leaves a gap")
		}
		next = se
		if relay == "" {
			relay = h.RelayURL
		} else if h.RelayURL != relay {
			return nil, errors.New("chain stages use more than one relay")
		}
		var cert *rolecert.VerifiedCertificate
		if h.OperatorCert != "" {
			cert = s.verifiedMaintainerHint(h, now)
		}
		out = append(out, plannedHop{ann: st.Announce, start: ss, end: se, maintainer: cert})
	}
	if next != m.Layers {
		return nil, errors.New("chain does not cover every layer")
	}
	if s.RelayAllowed != nil && !s.RelayAllowed(relay, now) {
		return nil, errors.New("relay is not allowed")
	}
	return out, nil
}

// verifiedMaintainerHint verifies a maintainer's operator certificate against
// the signed hint, including layer fields bound into the possession proof.
func (s *Service) verifiedMaintainerHint(h tracker.RouteHint, now time.Time) *rolecert.VerifiedCertificate {
	if s == nil || s.OperatorTrust == nil || h.OperatorCert == "" || h.OperatorPossession == "" {
		return nil
	}
	rawCert, certErr := base64.StdEncoding.DecodeString(h.OperatorCert)
	rawSig, sigErr := base64.StdEncoding.DecodeString(h.OperatorPossession)
	if certErr != nil || sigErr != nil {
		return nil
	}
	env, err := rolecert.DecodeEnvelope(rawCert)
	if err != nil {
		return nil
	}
	v, err := s.OperatorTrust.VerifyRouteOperator(env, tracker.RoutePossessionContext(h), rawSig, now)
	if err != nil || v.NodeKeyID() != h.DonorID ||
		(v.Certificate.Role != rolecert.RoleBoost && v.Certificate.Role != rolecert.RolePremium) {
		return nil
	}
	return v
}

// localPlannedRoute plans from the signed chain hints the trackers list,
// using the same chainplan.Fastest as the tracker, or again if its donors are listed. It returns ErrNoRoute with
// the number of donors still needed when no full route exists.
func (s *Service) localPlannedRoute(ctx context.Context, m chainplan.Model, exclude []string, again []chainplan.Stage, now time.Time) ([]plannedHop, int, error) {
	if len(s.TrackerURLs) == 0 {
		return nil, 0, ErrInvalidRequest
	}
	queried, responded := false, false
	var lastErr error
	var candidates []plannedHop
	seen := map[string]bool{}
	for _, base := range s.trackers.Order(s.TrackerURLs) {
		if responded && s.trackers.Down(base) {
			break
		}
		queried = true
		var resp tracker.RouteResponse
		err := s.trackers.Ask(ctx, base, s.HTTP, func(ctx context.Context, cli *tracker.Client) (err error) {
			resp, err = cli.Routes(ctx, m.Manifest, tracker.ChainStageID)
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			lastErr = err
			continue
		}
		responded = true
		for _, ann := range resp.Routes {
			if err := tracker.VerifyRouteAnnounce(ann, now); err != nil {
				continue
			}
			h := ann.Hint
			if h.Manifest != m.Manifest || h.Stage != tracker.ChainStageID {
				continue
			}
			if uint64(h.ContextMax) < chainplan.ContextTokens {
				continue
			}
			if s.Denied != nil && s.Denied(h.DonorID) || slices.Contains(exclude, h.DonorID) {
				continue
			}
			hs, he := int(h.LayerStart), int(h.LayerEnd)
			if hs < 0 || he > m.Layers || hs >= he || (hs == 0 && he == m.Layers) ||
				m.ValidateRun(uint64(hs), uint64(he)) != nil {
				continue
			}
			if s.RelayAllowed != nil && !s.RelayAllowed(h.RelayURL, now) {
				continue
			}
			var cert *rolecert.VerifiedCertificate
			if h.OperatorCert != "" {
				cert = s.verifiedMaintainerHint(h, now)
			}
			key := strings.Join([]string{h.DonorID, h.RelayURL, fmt.Sprint(hs), fmt.Sprint(he), h.SessionID, h.RelayTicket}, "\x00")
			if seen[key] {
				continue
			}
			seen[key] = true
			candidates = append(candidates, plannedHop{ann: ann, start: hs, end: he, maintainer: cert})
		}
	}
	if !queried {
		return nil, 0, ErrInvalidRequest
	}
	if !responded {
		if lastErr != nil {
			return nil, 0, fmt.Errorf("%w: %v", ErrDiscoveryUnavailable, lastErr)
		}
		return nil, 0, ErrDiscoveryUnavailable
	}
	if len(candidates) == 0 {
		return nil, max(1, chainplan.Needed(m, nil)), ErrNoRoute
	}
	donors := make([]chainplan.Donor, 0, len(candidates))
	for _, c := range candidates {
		h := c.ann.Hint
		donors = append(donors, chainplan.Donor{
			ID: h.DonorID, RelayURL: h.RelayURL, Start: c.start, End: c.end, Maintainer: c.maintainer != nil,
			RTTMs: h.RTTMs, Caps: h.CapsClass, Chats: int(min(h.QueuePosition, 1<<10)),
		})
	}
	stages, ok := again, chainplan.Again(m.Layers, donors, again)
	if !ok {
		stages, ok = chainplan.Fastest(m.Layers, donors)
	}
	if !ok {
		covered := make([]chainplan.Coverage, 0, len(candidates))
		for _, c := range candidates {
			covered = append(covered, chainplan.Coverage{
				Run:       chainplan.Run{Manifest: m.Manifest, Start: c.start, End: c.end},
				Volunteer: c.maintainer == nil,
			})
		}
		return nil, max(1, chainplan.Needed(m, covered)), ErrNoRoute
	}
	byDonorRelay := map[string][]plannedHop{}
	triedRelay := map[string]bool{}
	for _, c := range candidates {
		key := c.ann.Hint.DonorID + "\x00" + c.ann.Hint.RelayURL
		byDonorRelay[key] = append(byDonorRelay[key], c)
	}
	for _, c := range candidates {
		if c.ann.Hint.DonorID != stages[0].DonorID {
			continue
		}
		relay := c.ann.Hint.RelayURL
		if triedRelay[relay] {
			continue
		}
		triedRelay[relay] = true
		mapped := make([]plannedHop, 0, len(stages))
		good := true
		for _, st := range stages {
			found := false
			if m.ValidateRun(uint64(st.Start), uint64(st.End)) != nil {
				good = false
				break
			}
			for _, cand := range byDonorRelay[st.DonorID+"\x00"+relay] {
				if cand.start <= st.Start && cand.end >= st.End {
					mapped = append(mapped, plannedHop{ann: cand.ann, start: st.Start, end: st.End, maintainer: cand.maintainer})
					found = true
					break
				}
			}
			if !found {
				good = false
				break
			}
		}
		if good {
			return mapped, 0, nil
		}
	}
	return nil, 1, ErrNoRoute
}
