// Package sharedrequester implements the daemon-side Shared-mode requester:
// it selects a relay-only warm route, opens a sharednet HTTPS relay peer with
// fresh conversation keys, drives sharednode.RequestWhole (including over-wire
// signed receipt exchange), and applies the verified receipt to the local
// reciprocity ledger. Denied/voided donors and leases fail closed.
package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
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

const maxDiscoveredRoutes = 256

var (
	ErrInvalidRequest = errors.New("sharedrequester: invalid request")
	// ErrDeadlineTooShort is an ErrInvalidRequest: a whole-model deadline
	// below 8.2 s leaves no time to stream output.
	ErrDeadlineTooShort     = fmt.Errorf("%w: deadline too short to stream output", ErrInvalidRequest)
	ErrNoRoute              = errors.New("sharedrequester: no eligible relay-only route")
	ErrReceiptRejected      = errors.New("sharedrequester: receipt rejected")
	ErrDiscoveryUnavailable = errors.New("sharedrequester: tracker discovery unavailable")
)

var (
	templateHashRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	manifestRE     = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
)

// Sampling mirrors the wire sampling fields in API camelCase JSON.
type Sampling struct {
	TemperatureMilli uint64 `json:"temperatureMilli,omitempty"`
	TopPMilli        uint64 `json:"topPMilli,omitempty"`
	TopK             uint64 `json:"topK,omitempty"`
	Seed             uint64 `json:"seed,omitempty"`
}

// Request is the strict POST /api/shared/chat body.
type Request struct {
	Manifest            string                 `json:"manifest"`
	TemplateHash        string                 `json:"templateHash"`
	SessionID           string                 `json:"sessionId,omitempty"`
	PromptTokens        []uint64               `json:"promptTokens"`
	MaxTokens           uint64                 `json:"maxTokens,omitempty"`
	MaxContext          uint64                 `json:"maxContext,omitempty"`
	DeadlineMs          uint64                 `json:"deadlineMs,omitempty"`
	Sampling            Sampling               `json:"sampling,omitempty"`
	Stage               string                 `json:"stage,omitempty"`
	RequiredMemoryBytes uint64                 `json:"requiredMemoryBytes,omitempty"`
	RequiredContextLen  uint32                 `json:"requiredContextLen,omitempty"`
	RequiredBatch       uint64                 `json:"requiredBatch,omitempty"`
	MinBandwidthMbps    float64                `json:"minBandwidthMbps,omitempty"`
	MaxRTTMs            uint64                 `json:"maxRttMs,omitempty"`
	Routes              []warmroute.RouteEntry `json:"routes"`
	// ManifestSigned is set by the daemon from the verified catalogue entry;
	// it is not accepted from the strict HTTP JSON body.
	ManifestSigned bool `json:"-"`
}

// Response is metadata plus output tokens; the verified receipt is applied to
// the local ledger and only its metadata result is returned.
type Response struct {
	Manifest     string                   `json:"manifest"`
	RequestID    string                   `json:"requestId"`
	SessionID    string                   `json:"sessionId"`
	LeaseID      string                   `json:"leaseId"`
	DonorID      string                   `json:"donorId"`
	OutputTokens []uint64                 `json:"outputTokens"`
	Batches      int                      `json:"batches"`
	ReceiptID    string                   `json:"receiptId"`
	Receipt      *reciprocity.ApplyResult `json:"receipt"`
	Labels       *rolecert.Labels         `json:"labels,omitempty"`
	// TopK is in-memory replay/audit data only and is never serialized or
	// persisted; it is not part of the HTTP API response.
	TopK []sharedproto.TopKEntry `json:"-"`
}

// Service executes Shared requester requests using explicit route hints. It
// never reads a local model file and never persists prompt/output tokens.
type Service struct {
	Ledger        *reciprocity.Ledger
	Denied        func(donorID string) bool
	HTTP          *http.Client
	Now           func() time.Time
	chainSetup    time.Duration // replaces sharedflow.ChainSetupTTL in tests
	TrackerURLs   []string
	trackers      tracker.Failover
	Activity      *activity.Log
	OperatorTrust *rolecert.RouteVerifier
	// RelayAllowed optionally pins relay endpoints to a verified relay
	// operator config. Routes whose relay URL does not match a currently valid
	// relay role certificate/revocation state are excluded.
	RelayAllowed func(relayURL string, now time.Time) bool
	// Queue optionally joins the donor's bounded queue before sending an
	// offer (required when the selected donor enforces queue/rate admission).
	Queue *sharednode.QueueRequest
	// Spot optionally schedules and replays spot checks for completed
	// whole-model leases that include top-k logprobs. Replay data stays in
	// memory and results are metadata-only.
	Spot *audit.SpotRuntime
	// EmbedSpot optionally schedules and replays alternate-donor re-embed
	// spot checks (cosine >= 0.999). Replay vectors stay in memory and
	// results are metadata-only.
	EmbedSpot *audit.EmbedSpotRuntime
	// StageSpot optionally schedules and replays hidden-state/logit spot
	// checks for completed pipeline stages with float outputs.
	StageSpot *audit.StageSpotRuntime
	// SpotRoutes optionally supplies alternate replay route hints (excluding
	// the given original donor); nil uses tracker discovery.
	SpotRoutes func(ctx context.Context, manifest, stage, excludeDonor string, now time.Time) ([]warmroute.RouteEntry, error)

	// wholeRouteAllowed overrides the maintainer check for whole-model
	// routes (unit tests only); nil means verifiedMaintainer.
	wholeRouteAllowed func(entry warmroute.RouteEntry, now time.Time) bool

	// wait pauses for a duration or until ctx ends; nil uses a timer. Tests
	// replace it to step a stubbed clock without sleeping.
	wait func(ctx context.Context, d time.Duration) error

	tails chainTails
	avoid avoidList
	chats warmChats
	// standby is a chain set up while a message is typed.
	standby standbyChains
}

// maintainerRoute reports whether a whole-model route may be used: only a
// verified maintainer node may serve a whole model.
func (s *Service) maintainerRoute(entry warmroute.RouteEntry, now time.Time) bool {
	if s.wholeRouteAllowed != nil {
		return s.wholeRouteAllowed(entry, now)
	}
	return s.verifiedMaintainer(entry, now) != nil
}

func randomSessionID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "session-" + hex.EncodeToString(b[:]), nil
}

func (s *Service) selectRoute(req Request, stage string, contextLen uint32, batch uint64, now time.Time) (warmroute.RouteEntry, error) {
	entries := make([]warmroute.RouteEntry, 0, len(req.Routes))
	for _, entry := range req.Routes {
		if s.Denied != nil && s.Denied(entry.DonorID) {
			continue
		}
		// A whole-model route is maintainer-only: volunteer donors run model
		// slices (pipeline stages) under their 10% caps and never load a
		// whole model, so a whole-model route without a verified maintainer
		// certificate is never used.
		if !s.maintainerRoute(entry, now) {
			continue
		}
		if s.RelayAllowed != nil && !s.RelayAllowed(entry.RelayURL, now) {
			continue
		}
		if req.SessionID != "" && entry.SessionID != "" && entry.SessionID != req.SessionID {
			continue
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return warmroute.RouteEntry{}, ErrNoRoute
	}
	plan, err := warmroute.Build(warmroute.PlanRequest{
		Manifest: req.Manifest, Mode: warmroute.ModeWhole,
		Stages: []warmroute.StageRequirement{{
			ID: stage, MemoryBytes: req.RequiredMemoryBytes, ContextLen: contextLen, Batch: batch,
		}},
		MinBandwidthMbps: req.MinBandwidthMbps, MaxRTTMs: req.MaxRTTMs,
	}, entries, now)
	if err != nil {
		if errors.Is(err, warmroute.ErrInvalidRequest) || errors.Is(err, warmroute.ErrInvalidPlan) {
			return warmroute.RouteEntry{}, ErrInvalidRequest
		}
		return warmroute.RouteEntry{}, ErrNoRoute
	}
	if len(plan.Routes) != 1 || plan.Routes[0].Entry.Direct {
		return warmroute.RouteEntry{}, ErrNoRoute
	}
	chosen := plan.Routes[0].Entry
	if s.Denied != nil && s.Denied(chosen.DonorID) {
		return warmroute.RouteEntry{}, ErrNoRoute
	}
	if s.RelayAllowed != nil && !s.RelayAllowed(chosen.RelayURL, now) {
		return warmroute.RouteEntry{}, ErrNoRoute
	}
	return chosen, nil
}

// verifiedMaintainer returns the verified maintainer (boost/premium role)
// certificate of a route entry, or nil when the entry carries no valid one
// for this requester's pinned operator roots.
func (s *Service) verifiedMaintainer(chosen warmroute.RouteEntry, now time.Time) *rolecert.VerifiedCertificate {
	if s == nil || s.OperatorTrust == nil || chosen.OperatorCert == "" || chosen.OperatorPossession == "" {
		return nil
	}
	rawCert, certErr := base64.StdEncoding.DecodeString(chosen.OperatorCert)
	rawSig, sigErr := base64.StdEncoding.DecodeString(chosen.OperatorPossession)
	if certErr != nil || sigErr != nil {
		return nil
	}
	env, err := rolecert.DecodeEnvelope(rawCert)
	if err != nil {
		return nil
	}
	ctx := tracker.RoutePossessionContext(tracker.RouteHint{
		Manifest: chosen.Manifest, Stage: chosen.Stage, DonorID: chosen.DonorID,
		RelayURL: chosen.RelayURL, RelayTicket: chosen.RelayTicket, SessionID: chosen.SessionID,
	})
	v, err := s.OperatorTrust.VerifyRouteOperator(env, ctx, rawSig, now)
	if err != nil || v.NodeKeyID() != chosen.DonorID ||
		(v.Certificate.Role != rolecert.RoleBoost && v.Certificate.Role != rolecert.RolePremium) {
		return nil
	}
	return v
}

func (s *Service) routeLabelsFor(req Request, chosen warmroute.RouteEntry, now time.Time) *rolecert.Labels {
	verified := s.verifiedMaintainer(chosen, now)
	labels, err := rolecert.DeriveLabels(rolecert.LabelInput{
		Operator: verified, ManifestSigned: req.ManifestSigned, SpotCheck: rolecert.SpotCheckNone,
	})
	if err != nil {
		return nil
	}
	return &labels
}

func (s *Service) discoverRoutes(ctx context.Context, manifest, stage string, now time.Time) ([]warmroute.RouteEntry, error) {
	out := make([]warmroute.RouteEntry, 0, 8)
	seen := map[string]bool{}
	lastErr := error(nil)
	responded := false
	queried := false
	for _, base := range s.trackers.Order(s.TrackerURLs) {
		if responded && s.trackers.Down(base) {
			break
		}
		queried = true
		var resp tracker.RouteResponse
		err := s.trackers.Ask(ctx, base, s.HTTP, func(ctx context.Context, cli *tracker.Client) (err error) {
			resp, err = cli.Routes(ctx, manifest, stage)
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			continue
		}
		responded = true
		for _, ann := range resp.Routes {
			if len(out) >= maxDiscoveredRoutes {
				break
			}
			if err := tracker.VerifyRouteAnnounce(ann, now); err != nil {
				continue
			}
			if ann.Hint.Manifest != manifest || ann.Hint.Stage != stage {
				continue
			}
			if s.Denied != nil && s.Denied(ann.Hint.DonorID) {
				continue
			}
			entry := ann.Hint.WarmRouteEntry()
			key := strings.Join([]string{entry.DonorID, entry.Stage, entry.SessionID, entry.RelayURL, entry.RelayTicket}, "\x00")
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, entry)
		}
	}
	if !queried {
		return nil, ErrInvalidRequest
	}
	if len(out) == 0 {
		if !responded && lastErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrDiscoveryUnavailable, lastErr)
		}
		return nil, ErrNoRoute
	}
	return out, nil
}

// FailureReason is the reason in the activity log for a request that failed.
func FailureReason(err error) string {
	_, reason := sharedFailureActivity(err)
	return reason
}

func sharedFailureActivity(err error) (outcome, reason string) {
	var reported *reportedError
	switch {
	case err == nil:
		return "completed", ""
	case errors.Is(err, context.Canceled):
		return "cancelled", "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "failed", "timeout"
	case errors.Is(err, ErrInvalidRequest):
		return "denied", "invalid_request"
	case errors.Is(err, ErrNoRoute):
		return "denied", "no_route"
	case errors.Is(err, ErrUnsupportedPipeline):
		return "denied", "unsupported_pipeline"
	case errors.Is(err, ErrUnsupportedOutput):
		return "failed", "unsupported_output"
	case errors.Is(err, ErrDiscoveryUnavailable):
		return "failed", "tracker_unavailable"
	case errors.Is(err, sharednode.ErrDeclined):
		return "denied", "declined"
	case errors.Is(err, reciprocity.ErrReceiptVoided):
		return "failed", "lease_voided"
	case errors.Is(err, reciprocity.ErrDuplicateReceipt):
		return "failed", "receipt_replayed"
	case errors.Is(err, ErrReceiptRejected):
		return "failed", "receipt_rejected"
	case errors.Is(err, ErrTimeout):
		return "failed", "timeout"
	case errors.As(err, &reported) && reported.code == sharedproto.ErrCodeLinkLost:
		return "failed", "link_lost"
	case errors.Is(err, ErrChainFailed) && !errors.Is(err, sharednet.ErrRelayRejected) && !errors.Is(err, sharednet.ErrRelayFull):
		return "failed", "donor_failed"
	default:
		return "failed", "relay_error"
	}
}

// newRequesterKey makes the key that signs one request. The ledger remembers it
// so that this PC's own donor does not count the work as done for others.
func (s *Service) newRequesterKey() (ed25519.PrivateKey, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	s.Ledger.AddOwnRequester(identity.NodeID(pub))
	return key, nil
}

// applyReceipt records a donor's receipt in the local ledger. A route may run
// through this PC's own donor: its receipt is checked but earns nothing, and
// the ledger, which refuses receipts from itself, is left as it is.
func (s *Service) applyReceipt(sr reciprocity.SignedReceipt, requesterID string, now time.Time) (reciprocity.ApplyResult, error) {
	if sr.Receipt.Donor != s.Ledger.LocalNode() {
		return s.Ledger.ApplyAsRequester(sr, requesterID, now)
	}
	r, id, err := sr.Verify()
	if err != nil {
		return reciprocity.ApplyResult{}, err
	}
	if r.Requester != requesterID {
		return reciprocity.ApplyResult{}, reciprocity.ErrNotParty
	}
	return reciprocity.ApplyResult{ReceiptID: id, Peer: r.Donor, Direction: "self_served", Units: r.Units}, nil
}

// RequestShared performs one route selection + relay-only Shared request and
// applies the resulting receipt as an inbound local-requester receipt. Only
// metadata (manifest digest, lease id, token count, duration/outcome) is
// recorded in the optional activity log, never prompt/reply content.
func (s *Service) RequestShared(ctx context.Context, req Request) (*Response, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	// A donor serves one request at a time, so while it is busy or opening its
	// next session the request is tried again for a short while.
	resp, err := retryNotStarted(ctx, s, len(req.Routes) == 0, func() (*Response, error) {
		return s.requestShared(ctx, req, requestOptions{})
	})
	if s != nil && s.Activity != nil {
		event := activity.Event{Kind: "shared_request", DurationMs: time.Since(start).Milliseconds()}
		if manifestRE.MatchString(req.Manifest) {
			event.Manifest = req.Manifest
		}
		if err == nil && resp != nil {
			event.Outcome = "completed"
			event.Lease = resp.LeaseID
			event.Tokens = uint64(len(resp.OutputTokens))
		} else {
			event.Outcome, event.Reason = sharedFailureActivity(err)
			if event.Outcome == "completed" {
				event.Outcome = "failed"
				event.Reason = "relay_error"
			}
		}
		// Activity logging is best-effort metadata-only visibility; failures
		// never affect the requester response.
		_ = s.Activity.Add(event)
	}
	return resp, err
}

type requestOptions struct {
	skipSpot         bool
	skipReceiptApply bool
}

func (s *Service) requestShared(ctx context.Context, req Request, opts requestOptions) (*Response, error) {
	if s == nil || s.Ledger == nil {
		return nil, ErrInvalidRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !manifestRE.MatchString(req.Manifest) || !templateHashRE.MatchString(req.TemplateHash) || len(req.PromptTokens) == 0 ||
		len(req.PromptTokens) > sharedproto.MaxTokensPerFrame ||
		(len(req.Routes) == 0 && len(s.TrackerURLs) == 0) {
		return nil, ErrInvalidRequest
	}
	for _, tok := range req.PromptTokens {
		if tok > math.MaxUint32 {
			return nil, ErrInvalidRequest
		}
	}
	stage := req.Stage
	if stage == "" {
		stage = "model"
	}
	contextLen := req.RequiredContextLen
	if contextLen == 0 {
		if req.MaxContext > 0 && req.MaxContext <= uint64(^uint32(0)) {
			contextLen = uint32(req.MaxContext)
		} else {
			contextLen = 1024
		}
	}
	batch := req.RequiredBatch
	if batch == 0 {
		batch = 1
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = sharednode.DefaultMaxTokens
	}
	maxContext := req.MaxContext
	if maxContext == 0 {
		maxContext = uint64(contextLen)
	}
	deadlineMs := req.DeadlineMs
	if deadlineMs == 0 {
		deadlineMs = sharednode.DefaultDeadlineMs
	}
	if deadlineMs > sharedproto.MaxDeadlineMs {
		return nil, ErrInvalidRequest
	}
	if !sharednode.WholeDeadlineOK(deadlineMs) {
		return nil, ErrDeadlineTooShort
	}
	sampling := sharedproto.Sampling{
		TemperatureMilli: req.Sampling.TemperatureMilli, TopPMilli: req.Sampling.TopPMilli,
		TopK: req.Sampling.TopK, Seed: req.Sampling.Seed,
	}
	validateSession := req.SessionID
	if validateSession == "" {
		validateSession = "session-validate-0001"
	}
	// Validate non-route offer fields before tracker discovery/route selection
	// so malformed requests fail promptly without network side effects.
	if err := sharedproto.Validate(&sharedproto.Message{
		Type: sharedproto.TypeGenOffer, Man: req.Manifest, Req: "req-validate-00000000",
		MaxTokens: maxTokens, MaxContext: maxContext, DeadlineMs: deadlineMs,
		Session: validateSession, RelayTicket: "relay-ticket-validation", Sampling: sampling,
	}); err != nil {
		return nil, ErrInvalidRequest
	}
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(deadlineMs)*time.Millisecond)
	defer cancel()
	if len(req.Routes) == 0 {
		routes, derr := s.discoverRoutes(reqCtx, req.Manifest, stage, now)
		if derr != nil {
			if reqCtx.Err() != nil {
				return nil, reqCtx.Err()
			}
			return nil, derr
		}
		req.Routes = routes
	}
	chosen, err := s.selectRoute(req, stage, contextLen, batch, now)
	if err != nil {
		return nil, err
	}
	sessionID := req.SessionID
	if sessionID == "" {
		sessionID = chosen.SessionID
	}
	if sessionID == "" {
		sessionID, err = randomSessionID()
		if err != nil {
			return nil, fmt.Errorf("%w: session id", ErrInvalidRequest)
		}
	}
	labels := s.routeLabelsFor(req, chosen, now)
	// Validate the final selected relay/session fields before connecting.
	if err := sharedproto.Validate(&sharedproto.Message{
		Type: sharedproto.TypeGenOffer, Man: req.Manifest, Req: "req-validate-00000000",
		MaxTokens: maxTokens, MaxContext: maxContext, DeadlineMs: deadlineMs,
		Session: sessionID, RelayTicket: chosen.RelayTicket, Sampling: sampling,
	}); err != nil {
		return nil, ErrInvalidRequest
	}
	reqKey, err := s.newRequesterKey()
	if err != nil {
		return nil, ErrInvalidRequest
	}
	peer, err := sharednet.OpenPeer(reqCtx, sharednet.PeerConfig{
		RelayURL: chosen.RelayURL, RelayTicket: chosen.RelayTicket, SessionID: sessionID,
		Role: relaywire.RoleRequester, Mode: sharedflow.ModeWhole,
		HTTP: s.HTTP, Now: nowFn, RelayClock: s.Now == nil, PeerID: chosen.DonorID,
	})
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, fmt.Errorf("%w: %w", sharednode.ErrNotStarted, err)
	}
	defer peer.Close()
	// The deadline bounds discovery, connecting and getting the input to the
	// donor; RequestWhole gives the output stream its own budget.
	inputBy, _ := reqCtx.Deadline()
	resp, err := sharednode.RequestWhole(ctx, peer, sharednode.WholeRequest{
		Manifest: req.Manifest, TemplateHash: req.TemplateHash, SessionID: sessionID,
		RelayTicket: chosen.RelayTicket, PromptTokens: req.PromptTokens,
		MaxTokens: maxTokens, MaxContext: maxContext, DeadlineMs: deadlineMs,
		Sampling: sampling, RequesterKey: reqKey, DonorID: chosen.DonorID, Queue: s.Queue, Now: nowFn,
		InputBy: inputBy,
	})
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, err
	}
	if resp.Receipt == nil {
		return nil, ErrReceiptRejected
	}
	var applied reciprocity.ApplyResult
	if !opts.skipReceiptApply {
		requesterID := identity.NodeID(reqKey.Public().(ed25519.PublicKey))
		applied, err = s.applyReceipt(*resp.Receipt, requesterID, nowFn())
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrReceiptRejected, err)
		}
	}
	out := &Response{
		Manifest: req.Manifest, RequestID: resp.RequestID, SessionID: sessionID,
		LeaseID: resp.LeaseID, DonorID: chosen.DonorID, OutputTokens: append([]uint64(nil), resp.OutputTokens...),
		Batches: resp.Batches, ReceiptID: applied.ReceiptID, Receipt: &applied, Labels: labels,
		TopK: resp.TopK,
	}
	if opts.skipReceiptApply {
		out.Receipt = nil
	}
	if !opts.skipSpot {
		s.scheduleSpotCheck(req, stage, chosen.DonorID, resp, maxTokens, maxContext, deadlineMs, sampling)
	}
	return out, nil
}
