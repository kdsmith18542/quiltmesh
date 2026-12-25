package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

func sharedTopKToAudit(entries []sharedproto.TopKEntry) []audit.TopKStep {
	if len(entries) == 0 {
		return nil
	}
	out := make([]audit.TopKStep, len(entries))
	for i, e := range entries {
		out[i] = audit.TopKStep{
			Step: e.Step, Tokens: append([]uint64(nil), e.Tokens...),
			Logprobs: append([]int64(nil), e.Logprobs...),
		}
	}
	return out
}

func (s *Service) scheduleSpotCheck(req Request, stage, donorID string, resp *sharednode.WholeResponse,
	maxTokens, maxContext, deadlineMs uint64, sampling sharedproto.Sampling) {
	if s == nil || s.Spot == nil || resp == nil || stage != "model" || len(resp.TopK) == 0 || len(resp.OutputTokens) == 0 {
		return
	}
	candidate := audit.SpotCandidate{
		Manifest: req.Manifest, TemplateHash: req.TemplateHash, Stage: stage,
		Donor: donorID, Lease: resp.LeaseID, Steps: uint64(len(resp.OutputTokens)),
		PromptTokens: append([]uint64(nil), req.PromptTokens...),
		MaxTokens:    maxTokens, MaxContext: maxContext, DeadlineMs: deadlineMs,
		Sampling: audit.SpotSampling{
			TemperatureMilli: sampling.TemperatureMilli, TopPMilli: sampling.TopPMilli,
			TopK: sampling.TopK, Seed: sampling.Seed,
		},
		Expected: sharedTopKToAudit(resp.TopK),
	}
	// Spot-check scheduling is best-effort visibility: a full queue or missing
	// replay data never fails the already-completed user request. Runtime stats
	// record dropped/no-data counts as metadata only.
	_, _ = s.Spot.Submit(candidate)
}

// ReplaySpot replays one assigned whole-model spot check against a different
// donor via a fresh ephemeral conversation key and relay-only session. Replay
// receipts are verified but not applied to the local ledger (spot-check
// overhead is not double-counted); prompts/token values stay in memory.
func (s *Service) ReplaySpot(ctx context.Context, replay audit.SpotReplay) (audit.SpotObservation, error) {
	if s == nil || s.Ledger == nil {
		return audit.SpotObservation{}, fmt.Errorf("%w: invalid service", audit.ErrSpotReplayUnavailable)
	}
	if replay.Stage != "" && replay.Stage != "model" {
		return audit.SpotObservation{}, fmt.Errorf("%w: stage replay unsupported", audit.ErrSpotReplayUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	routes, err := s.replayRoutes(ctx, replay.Manifest, "model", replay.Request.Donor, now)
	if err != nil {
		return audit.SpotObservation{}, fmt.Errorf("%w: %v", audit.ErrSpotReplayUnavailable, err)
	}
	req := Request{
		Manifest: replay.Manifest, TemplateHash: replay.TemplateHash,
		PromptTokens: append([]uint64(nil), replay.PromptTokens...),
		MaxTokens:    replay.MaxTokens, MaxContext: replay.MaxContext, DeadlineMs: replay.DeadlineMs,
		Sampling: Sampling{
			TemperatureMilli: replay.Sampling.TemperatureMilli, TopPMilli: replay.Sampling.TopPMilli,
			TopK: replay.Sampling.TopK, Seed: replay.Sampling.Seed,
		},
		Stage:  "model",
		Routes: routes,
	}
	resp, err := s.requestShared(ctx, req, requestOptions{skipSpot: true, skipReceiptApply: true})
	if err != nil {
		if errors.Is(err, ErrNoRoute) || errors.Is(err, ErrInvalidRequest) || errors.Is(err, ErrDiscoveryUnavailable) {
			return audit.SpotObservation{}, fmt.Errorf("%w: %v", audit.ErrSpotReplayUnavailable, err)
		}
		return audit.SpotObservation{}, err
	}
	if resp == nil || len(resp.TopK) == 0 {
		return audit.SpotObservation{}, fmt.Errorf("%w: no topk logprobs", audit.ErrSpotReplayUnavailable)
	}
	return audit.SpotObservation{
		ReplayDonor: resp.DonorID,
		TopK:        sharedTopKToAudit(resp.TopK),
	}, nil
}

func (s *Service) replayRoutes(ctx context.Context, manifest, stage, excludeDonor string, now time.Time) ([]warmroute.RouteEntry, error) {
	var routes []warmroute.RouteEntry
	var err error
	if s.SpotRoutes != nil {
		routes, err = s.SpotRoutes(ctx, manifest, stage, excludeDonor, now)
	} else {
		routes, err = s.discoverRoutes(ctx, manifest, stage, now)
	}
	if err != nil {
		return nil, err
	}
	filtered := make([]warmroute.RouteEntry, 0, len(routes))
	for _, r := range routes {
		if r.Manifest != manifest || r.Stage != stage || r.DonorID == excludeDonor {
			continue
		}
		if s.Denied != nil && s.Denied(r.DonorID) {
			continue
		}
		if s.RelayAllowed != nil && !s.RelayAllowed(r.RelayURL, now) {
			continue
		}
		filtered = append(filtered, r)
	}
	if len(filtered) == 0 {
		return nil, ErrNoRoute
	}
	return filtered, nil
}

func stageSpecDigestFallback(tensors []sharedproto.StageTensor) (string, error) {
	if len(tensors) == 0 {
		return "", ErrInvalidRequest
	}
	if len(tensors) == 1 {
		return pipelineSpecDigest(tensors[0].Tensor)
	}
	specs := make([]sharedproto.TensorSpec, len(tensors))
	for i := range tensors {
		specs[i] = tensors[i].Tensor
	}
	return pipelineSpecDigest(specs)
}

// ReplayStageSpot replays one completed pipeline stage hidden-state/logit
// check against another donor via a fresh ephemeral conversation key and
// relay-only stage session. The replay receipt is ignored (not applied), probe
// inputs/expected outputs stay in memory, and results are metadata-only.
func (s *Service) ReplayStageSpot(ctx context.Context, replay audit.StageSpotReplay) (audit.StageSpotObservation, error) {
	if s == nil || s.Ledger == nil || replay.Stage == "" {
		return audit.StageSpotObservation{}, fmt.Errorf("%w: invalid stage service", audit.ErrStageSpotReplayUnavail)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	routes, err := s.replayRoutes(ctx, replay.Manifest, replay.Stage, replay.Donor, now)
	if err != nil {
		return audit.StageSpotObservation{}, fmt.Errorf("%w: %v", audit.ErrStageSpotReplayUnavail, err)
	}
	var route warmroute.RouteEntry
	foundRoute := false
	for _, r := range routes {
		if r.Manifest != replay.Manifest || r.Stage != replay.Stage || r.DonorID == replay.Donor || r.Direct {
			continue
		}
		if r.RelayURL == "" || r.RelayTicket == "" {
			continue
		}
		route = r
		foundRoute = true
		break
	}
	if !foundRoute {
		return audit.StageSpotObservation{}, fmt.Errorf("%w: no alternate stage route", audit.ErrStageSpotReplayUnavail)
	}
	inputDigest := replay.InputSpecDigest
	if inputDigest == "" {
		inputDigest, err = stageSpecDigestFallback(replay.Inputs)
		if err != nil {
			return audit.StageSpotObservation{}, fmt.Errorf("%w: invalid replay input spec", audit.ErrStageSpotReplayUnavail)
		}
	}
	outputDigest := replay.OutputSpecDigest
	if outputDigest == "" {
		outputDigest, err = stageSpecDigestFallback(replay.Expected)
		if err != nil {
			return audit.StageSpotObservation{}, fmt.Errorf("%w: invalid replay output spec", audit.ErrStageSpotReplayUnavail)
		}
	}
	_, reqKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return audit.StageSpotObservation{}, fmt.Errorf("%w: requester key unavailable", audit.ErrStageSpotReplayUnavail)
	}
	sessionID := route.SessionID
	if sessionID == "" {
		sessionID, err = randomSessionID()
		if err != nil {
			return audit.StageSpotObservation{}, fmt.Errorf("%w: session unavailable", audit.ErrStageSpotReplayUnavail)
		}
	}
	peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
		RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: sessionID,
		Role: relaywire.RoleRequester, Mode: sharedflow.ModePipeline, HTTP: s.HTTP, Now: nowFn,
		RelayClock: s.Now == nil, PeerID: route.DonorID,
	})
	if err != nil {
		return audit.StageSpotObservation{}, err
	}
	resp, reqErr := sharednode.RequestStage(ctx, peer, sharednode.StageRequest{
		Manifest: replay.Manifest, Stage: replay.Stage, SessionID: sessionID,
		RelayTicket: route.RelayTicket, Inputs: replay.Inputs,
		InputSpecDigest: inputDigest, OutputSpecDigest: outputDigest,
		MaxSteps: 1, DeadlineMs: replay.DeadlineMs, ContextLen: replay.ContextLen, Batch: 1,
		RequesterKey: reqKey, DonorID: route.DonorID, Queue: s.Queue, Now: nowFn,
	})
	peer.Close()
	if reqErr != nil {
		return audit.StageSpotObservation{}, reqErr
	}
	if resp == nil || len(resp.Outputs) == 0 {
		return audit.StageSpotObservation{}, fmt.Errorf("%w: empty stage replay output", audit.ErrStageSpotReplayUnavail)
	}
	return audit.StageSpotObservation{ReplayDonor: route.DonorID, Outputs: resp.Outputs}, nil
}
