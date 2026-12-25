package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	mathrand "math/rand/v2"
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
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

// EmbedRequest is the strict Shared embeddings request body (09 §5.3.1).
// One forward, one sealed vector frame; no sampling fields.
type EmbedRequest struct {
	Manifest     string   `json:"manifest"`
	TemplateHash string   `json:"templateHash"`
	SessionID    string   `json:"sessionId,omitempty"`
	Input        []uint64 `json:"input"`
	MaxContext   uint64   `json:"maxContext,omitempty"`
	DeadlineMs   uint64   `json:"deadlineMs,omitempty"`
	// OutputDim, when >0, pins the signed output_dim of the donor model.
	OutputDim           int                    `json:"outputDim,omitempty"`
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

// EmbedResponse is metadata plus the pooled vector. The vector is returned to
// the loopback API caller only; it is never logged, receipted or persisted.
type EmbedResponse struct {
	Manifest  string `json:"manifest"`
	RequestID string `json:"requestId"`
	SessionID string `json:"sessionId"`
	LeaseID   string `json:"leaseId"`
	DonorID   string `json:"donorId"`
	Dim       int    `json:"dim"`
	// Vector is the pooled embedding; the API layer copies it to the local
	// caller and callers must ZeroEmbedVector after use.
	Vector    []float32                `json:"-"`
	ReceiptID string                   `json:"receiptId"`
	Receipt   *reciprocity.ApplyResult `json:"receipt"`
	Labels    *rolecert.Labels         `json:"labels,omitempty"`
}

// How long an embedding request keeps trying a busy donor, and one that no
// tracker lists, which happens for a moment between a donor's sessions.
const (
	embedRetryPause    = 200 * time.Millisecond
	embedRetryMaxPause = 500 * time.Millisecond
	embedNoRouteWindow = 1500 * time.Millisecond
	embedBusyWindow    = 15 * time.Second
)

// RequestEmbedShared performs one route selection + relay-only Shared
// embedding request and applies the resulting receipt. A donor serves one
// request at a time, so while it is busy or opening its next session the
// request is tried again for a short while. Activity metadata is
// model id, token count and dim only — never text or vectors (08).
func (s *Service) RequestEmbedShared(ctx context.Context, req EmbedRequest) (*EmbedResponse, error) {
	start := time.Now()
	resp, err := s.requestEmbedShared(ctx, req)
	if s != nil && s.Activity != nil {
		event := activity.Event{Kind: "shared_request", DurationMs: time.Since(start).Milliseconds()}
		if manifestRE.MatchString(req.Manifest) {
			event.Manifest = req.Manifest
		}
		if err == nil && resp != nil {
			event.Outcome = "completed"
			event.Lease = resp.LeaseID
			event.Tokens = uint64(len(req.Input))
		} else {
			event.Outcome, event.Reason = sharedFailureActivity(err)
			if event.Outcome == "completed" {
				event.Outcome = "failed"
				event.Reason = "relay_error"
			}
		}
		_ = s.Activity.Add(event)
	}
	return resp, err
}

func (s *Service) requestEmbedShared(ctx context.Context, req EmbedRequest) (*EmbedResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.DeadlineMs <= sharedproto.MaxDeadlineMs {
		deadline := sharednode.DefaultDeadlineMs * time.Millisecond
		if req.DeadlineMs > 0 {
			deadline = time.Duration(req.DeadlineMs) * time.Millisecond
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, deadline)
		defer cancel()
	}
	start := time.Now()
	var busy error
	for pause := embedRetryPause; ; pause = min(2*pause, embedRetryMaxPause) {
		resp, err := s.requestEmbedSharedOpts(ctx, req, requestOptions{})
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		window := embedNoRouteWindow
		switch {
		case len(req.Routes) > 0: // only discovery finds the donor's next session
			return nil, err
		case errors.Is(err, sharednode.ErrNotStarted):
			busy = err
		case !errors.Is(err, ErrNoRoute):
			return nil, err
		}
		if busy != nil {
			window = embedBusyWindow
		}
		if time.Since(start)+pause > window {
			if busy != nil {
				return nil, busy
			}
			return nil, err
		}
		// Uneven pauses keep waiting requesters from trying all at once.
		if err := s.pause(ctx, pause/2+mathrand.N(pause/2)); err != nil {
			return nil, err
		}
	}
}

func (s *Service) requestEmbedSharedOpts(ctx context.Context, req EmbedRequest, opts requestOptions) (*EmbedResponse, error) {
	if s == nil || s.Ledger == nil {
		return nil, ErrInvalidRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !manifestRE.MatchString(req.Manifest) || !templateHashRE.MatchString(req.TemplateHash) ||
		len(req.Input) == 0 || len(req.Input) > sharedproto.MaxTokensPerFrame ||
		req.OutputDim < 0 || (len(req.Routes) == 0 && len(s.TrackerURLs) == 0) {
		return nil, ErrInvalidRequest
	}
	for _, tok := range req.Input {
		if tok > math.MaxUint32 {
			return nil, ErrInvalidRequest
		}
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
	validateSession := req.SessionID
	if validateSession == "" {
		validateSession = "session-validate-0001"
	}
	if err := sharedproto.Validate(&sharedproto.Message{
		Type: sharedproto.TypeEmbedOffer, Man: req.Manifest, Req: "req-validate-00000000",
		MaxContext: maxContext, DeadlineMs: deadlineMs,
		Session: validateSession, RelayTicket: "relay-ticket-validation",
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
	sel := Request{
		Manifest: req.Manifest, SessionID: req.SessionID, Routes: req.Routes,
		RequiredMemoryBytes: req.RequiredMemoryBytes, MinBandwidthMbps: req.MinBandwidthMbps,
		MaxRTTMs: req.MaxRTTMs, ManifestSigned: req.ManifestSigned,
	}
	if len(req.Routes) == 0 {
		routes, derr := s.discoverRoutes(reqCtx, req.Manifest, "model", now)
		if derr != nil {
			if reqCtx.Err() != nil {
				return nil, reqCtx.Err()
			}
			return nil, derr
		}
		sel.Routes = routes
	}
	chosen, err := s.selectRoute(sel, "model", contextLen, batch, now)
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
	labels := s.routeLabelsFor(sel, chosen, now)
	if err := sharedproto.Validate(&sharedproto.Message{
		Type: sharedproto.TypeEmbedOffer, Man: req.Manifest, Req: "req-validate-00000000",
		MaxContext: maxContext, DeadlineMs: deadlineMs,
		Session: sessionID, RelayTicket: chosen.RelayTicket,
	}); err != nil {
		return nil, ErrInvalidRequest
	}
	_, reqKey, err := ed25519.GenerateKey(rand.Reader)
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
	resp, err := sharednode.RequestEmbed(ctx, peer, sharednode.EmbedRequest{
		Manifest: req.Manifest, TemplateHash: req.TemplateHash, SessionID: sessionID,
		RelayTicket: chosen.RelayTicket, Input: req.Input,
		MaxContext: maxContext, DeadlineMs: deadlineMs, OutputDim: req.OutputDim,
		RequesterKey: reqKey, DonorID: chosen.DonorID, Queue: s.Queue, Now: nowFn,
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
		applied, err = s.Ledger.ApplyAsRequester(*resp.Receipt, requesterID, nowFn())
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrReceiptRejected, err)
		}
	}
	if !opts.skipSpot {
		s.scheduleEmbedSpotCheck(req, chosen.DonorID, resp.LeaseID, resp.Vector)
	}
	out := &EmbedResponse{
		Manifest: req.Manifest, RequestID: resp.RequestID, SessionID: sessionID,
		LeaseID: resp.LeaseID, DonorID: chosen.DonorID,
		Dim: resp.Dim, Vector: resp.Vector,
		ReceiptID: applied.ReceiptID, Receipt: &applied, Labels: labels,
	}
	if opts.skipReceiptApply {
		out.Receipt = nil
	}
	return out, nil
}

// scheduleEmbedSpotCheck enqueues a best-effort alternate-donor re-embed
// (09 §5.3.1). A full queue or missing alternate route never fails the
// already-completed user request.
func (s *Service) scheduleEmbedSpotCheck(req EmbedRequest, donorID, leaseID string, vec []float32) {
	if s == nil || s.EmbedSpot == nil || len(vec) == 0 {
		return
	}
	_, _ = s.EmbedSpot.Submit(audit.EmbedSpotCandidate{
		Manifest: req.Manifest, TemplateHash: req.TemplateHash,
		Donor: donorID, Lease: leaseID,
		Input: append([]uint64(nil), req.Input...),
		// The expected copy is wiped inside the runtime after compare.
		Expected:   append([]float32(nil), vec...),
		MaxContext: req.MaxContext, DeadlineMs: req.DeadlineMs, OutputDim: req.OutputDim,
	})
}

// ReplayEmbedSpot re-embeds the same input on another donor via a fresh
// ephemeral conversation key and relay-only session. The replay receipt is
// ignored (not applied) and the returned vector is caller-owned (wipe after).
func (s *Service) ReplayEmbedSpot(ctx context.Context, replay audit.EmbedSpotReplay) (audit.EmbedSpotObservation, error) {
	if s == nil || s.Ledger == nil || len(replay.Input) == 0 {
		return audit.EmbedSpotObservation{}, fmt.Errorf("%w: invalid embed service", audit.ErrEmbedSpotInput)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	routes, err := s.replayRoutes(ctx, replay.Manifest, "model", replay.Donor, now)
	if err != nil {
		return audit.EmbedSpotObservation{}, fmt.Errorf("%w: %v", audit.ErrEmbedSpotInput, err)
	}
	req := EmbedRequest{
		Manifest: replay.Manifest, TemplateHash: replay.TemplateHash,
		Input:      append([]uint64(nil), replay.Input...),
		MaxContext: replay.MaxContext, DeadlineMs: replay.DeadlineMs,
		OutputDim: replay.OutputDim, Routes: routes,
		ManifestSigned: true,
	}
	resp, err := s.requestEmbedSharedOpts(ctx, req, requestOptions{skipSpot: true, skipReceiptApply: true})
	if err != nil {
		return audit.EmbedSpotObservation{}, err
	}
	if resp == nil {
		return audit.EmbedSpotObservation{}, fmt.Errorf("%w: empty embed replay", audit.ErrEmbedSpotInput)
	}
	return audit.EmbedSpotObservation{ReplayDonor: resp.DonorID, Vector: resp.Vector}, nil
}
