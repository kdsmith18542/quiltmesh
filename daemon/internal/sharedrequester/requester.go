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
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"time"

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
	ErrInvalidRequest  = errors.New("sharedrequester: invalid request")
	ErrNoRoute         = errors.New("sharedrequester: no eligible relay-only route")
	ErrReceiptRejected = errors.New("sharedrequester: receipt rejected")
)

var templateHashRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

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
}

// Service executes Shared requester requests using explicit route hints. It
// never reads a local model file and never persists prompt/output tokens.
type Service struct {
	Ledger *reciprocity.Ledger
	Denied func(donorID string) bool
	HTTP   *http.Client
	Now    func() time.Time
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
	return chosen, nil
}

// RequestShared performs one route selection + relay-only Shared request and
// applies the resulting receipt as an inbound local-requester receipt.
func (s *Service) RequestShared(ctx context.Context, req Request) (*Response, error) {
	if s == nil || s.Ledger == nil {
		return nil, ErrInvalidRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Manifest == "" || !templateHashRE.MatchString(req.TemplateHash) || len(req.PromptTokens) == 0 ||
		len(req.PromptTokens) > sharedproto.MaxTokensPerFrame || len(req.Routes) == 0 {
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
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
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
	sampling := sharedproto.Sampling{
		TemperatureMilli: req.Sampling.TemperatureMilli, TopPMilli: req.Sampling.TopPMilli,
		TopK: req.Sampling.TopK, Seed: req.Sampling.Seed,
	}
	// Validate all offer fields before opening a relay connection so malformed
	// requests fail as client errors rather than after a round trip.
	if err := sharedproto.Validate(&sharedproto.Message{
		Type: sharedproto.TypeGenOffer, Man: req.Manifest, Req: "req-validate-00000000",
		MaxTokens: maxTokens, MaxContext: maxContext, DeadlineMs: deadlineMs,
		Session: sessionID, RelayTicket: chosen.RelayTicket, Sampling: sampling,
	}); err != nil {
		return nil, ErrInvalidRequest
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(deadlineMs)*time.Millisecond)
	defer cancel()
	_, reqKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, ErrInvalidRequest
	}
	peer, err := sharednet.OpenPeer(reqCtx, sharednet.PeerConfig{
		RelayURL: chosen.RelayURL, RelayTicket: chosen.RelayTicket, SessionID: sessionID,
		Role: relaywire.RoleRequester, Mode: sharedflow.ModeWhole,
		HTTP: s.HTTP, Now: nowFn,
	})
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, reqCtx.Err()
		}
		return nil, err
	}
	defer peer.Close()
	resp, err := sharednode.RequestWhole(reqCtx, peer, sharednode.WholeRequest{
		Manifest: req.Manifest, TemplateHash: req.TemplateHash, SessionID: sessionID,
		RelayTicket: chosen.RelayTicket, PromptTokens: req.PromptTokens,
		MaxTokens: maxTokens, MaxContext: maxContext, DeadlineMs: deadlineMs,
		Sampling: sampling, RequesterKey: reqKey, DonorID: chosen.DonorID, Now: nowFn,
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
	requesterID := identity.NodeID(reqKey.Public().(ed25519.PublicKey))
	applied, err := s.Ledger.ApplyAsRequester(*resp.Receipt, requesterID, nowFn())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReceiptRejected, err)
	}
	return &Response{
		Manifest: req.Manifest, RequestID: resp.RequestID, SessionID: sessionID,
		LeaseID: resp.LeaseID, DonorID: chosen.DonorID, OutputTokens: resp.OutputTokens,
		Batches: resp.Batches, ReceiptID: applied.ReceiptID, Receipt: &applied,
	}, nil
}
