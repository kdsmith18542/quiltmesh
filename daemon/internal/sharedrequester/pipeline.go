package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

var (
	// ErrUnsupportedPipeline rejects pipeline shapes outside the sequential
	// single-tensor stage path (branching DAGs, MoE expert groups).
	ErrUnsupportedPipeline = errors.New("sharedrequester: unsupported pipeline")
	// ErrUnsupportedOutput rejects final stage tensors that are not integer
	// token IDs (for example logits pending the ONNX sampling runtime).
	ErrUnsupportedOutput = errors.New("sharedrequester: unsupported pipeline output")
)

// PipelineRequest is the requester-side pipeline-stage text/token path. The
// signed manifest descriptor fixes the stage chain and tensor boundary; the
// initial input tensor carries prompt token IDs and the final stage returns
// output token IDs.
type PipelineRequest struct {
	Manifest         string
	TemplateHash     string
	PromptTokens     []uint64
	Descriptor       *pipeline.Descriptor
	MaxContext       uint64
	DeadlineMs       uint64
	Routes           []warmroute.RouteEntry
	StageMemory      map[string]uint64
	MinBandwidthMbps float64
	MaxRTTMs         uint64
	ManifestSigned   bool
}

// PipelineStageResult is metadata + the applied ledger receipt for one stage.
type PipelineStageResult struct {
	Stage     string                   `json:"stage"`
	SessionID string                   `json:"sessionId"`
	RequestID string                   `json:"requestId"`
	LeaseID   string                   `json:"leaseId"`
	DonorID   string                   `json:"donorId"`
	ReceiptID string                   `json:"receiptId"`
	Receipt   *reciprocity.ApplyResult `json:"receipt"`
	Labels    *rolecert.Labels         `json:"labels,omitempty"`
}

// PipelineResponse is the requester-visible pipeline result.
type PipelineResponse struct {
	Manifest     string                `json:"manifest"`
	OutputTokens []uint64              `json:"outputTokens"`
	Stages       []PipelineStageResult `json:"stages"`
}

// RequestPipelineShared executes a signed-manifest pipeline sequentially over
// relay-only stage sessions, applies each stage receipt to the local ledger,
// and records metadata-only activity. Prompt/output tokens never reach logs.
func (s *Service) RequestPipelineShared(ctx context.Context, req PipelineRequest) (*PipelineResponse, error) {
	start := time.Now()
	resp, err := s.requestPipelineShared(ctx, req)
	if s != nil && s.Activity != nil {
		event := activity.Event{Kind: "shared_request", DurationMs: time.Since(start).Milliseconds()}
		if manifestRE.MatchString(req.Manifest) {
			event.Manifest = req.Manifest
		}
		if err == nil && resp != nil {
			event.Outcome = "completed"
			event.Tokens = uint64(len(resp.OutputTokens))
			if len(resp.Stages) > 0 {
				event.Lease = resp.Stages[len(resp.Stages)-1].LeaseID
			}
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

// pipelineStageOrder validates that d is a linear, single-input/single-output
// stage chain and returns its stages in execution order.
func pipelineStageOrder(d *pipeline.Descriptor) ([]pipeline.Stage, error) {
	if d == nil {
		return nil, ErrInvalidRequest
	}
	if err := pipeline.Validate(d, pipeline.ValidateOptions{}); err != nil {
		if errors.Is(err, pipeline.ErrDisallowedOp) || errors.Is(err, pipeline.ErrInvalidDAG) ||
			errors.Is(err, pipeline.ErrTensorMismatch) || errors.Is(err, pipeline.ErrCompression) ||
			errors.Is(err, pipeline.ErrInvalidTensor) || errors.Is(err, pipeline.ErrInvalidDescriptor) {
			return nil, fmt.Errorf("%w: %v", ErrUnsupportedPipeline, err)
		}
		return nil, ErrUnsupportedPipeline
	}
	if len(d.Experts) > 0 {
		return nil, ErrUnsupportedPipeline
	}
	byID := make(map[string]*pipeline.Stage, len(d.Stages))
	for i := range d.Stages {
		st := &d.Stages[i]
		if len(st.Inputs) != 1 || len(st.Outputs) != 1 {
			return nil, ErrUnsupportedPipeline
		}
		byID[st.ID] = st
	}
	if len(d.Edges) != len(d.Stages)-1 {
		return nil, ErrUnsupportedPipeline
	}
	outEdge := make(map[string]string, len(d.Stages))
	inEdge := make(map[string]string, len(d.Stages))
	for _, e := range d.Edges {
		if _, ok := byID[e.From]; !ok {
			return nil, ErrUnsupportedPipeline
		}
		if _, ok := byID[e.To]; !ok {
			return nil, ErrUnsupportedPipeline
		}
		if _, dup := outEdge[e.From]; dup {
			return nil, ErrUnsupportedPipeline
		}
		if _, dup := inEdge[e.To]; dup {
			return nil, ErrUnsupportedPipeline
		}
		outEdge[e.From] = e.To
		inEdge[e.To] = e.From
	}
	var startID string
	for id := range byID {
		if _, has := inEdge[id]; !has {
			if startID != "" {
				return nil, ErrUnsupportedPipeline
			}
			startID = id
		}
	}
	if startID == "" {
		return nil, ErrUnsupportedPipeline
	}
	order := make([]pipeline.Stage, 0, len(d.Stages))
	seen := map[string]bool{}
	for id := startID; id != ""; {
		if seen[id] {
			return nil, ErrUnsupportedPipeline
		}
		seen[id] = true
		st := byID[id]
		order = append(order, *st)
		next, ok := outEdge[id]
		if !ok {
			break
		}
		// Adjacent stage tensors must agree on name/dtype/rank/fixed dims.
		prevOut := st.Outputs[0]
		nextIn := byID[next].Inputs[0]
		if !pipelineTensorCompatible(prevOut, nextIn) {
			return nil, ErrUnsupportedPipeline
		}
		id = next
	}
	if len(order) != len(d.Stages) {
		return nil, ErrUnsupportedPipeline
	}
	return order, nil
}

func pipelineTensorCompatible(a, b pipeline.TensorSpec) bool {
	if a.Name != b.Name || a.DType != b.DType || len(a.Shape) != len(b.Shape) {
		return false
	}
	for i := range a.Shape {
		if a.Shape[i] != b.Shape[i] {
			return false
		}
	}
	return true
}

func pipelineDTypeSize(dtype string) (uint64, bool) {
	switch dtype {
	case "i8", "u8", "q8_0", "q4_0":
		return 1, true
	case "i16", "u16", "f16", "bf16":
		return 2, true
	case "i32", "u32", "f32":
		return 4, true
	case "i64", "u64":
		return 8, true
	default:
		return 0, false
	}
}

func pipelineSpecDigest(v any) (string, error) {
	raw, err := manifest.CanonicalJSON(v)
	if err != nil {
		return "", ErrInvalidRequest
	}
	return sharedproto.HashBytes(raw), nil
}

func concretizeFirstInput(spec pipeline.TensorSpec, tokenLen int) (sharedproto.TensorSpec, []byte, error) {
	if tokenLen <= 0 || tokenLen > sharedproto.MaxTokensPerFrame || spec.DType != "i64" {
		return sharedproto.TensorSpec{}, nil, ErrInvalidRequest
	}
	shape := make([]uint64, 0, len(spec.Shape))
	seqSeen := false
	elems := uint64(1)
	for _, dim := range spec.Shape {
		if dim.Sequence {
			if seqSeen {
				return sharedproto.TensorSpec{}, nil, ErrUnsupportedPipeline
			}
			seqSeen = true
			shape = append(shape, uint64(tokenLen))
			elems *= uint64(tokenLen)
		} else {
			if dim.Fixed != 1 {
				return sharedproto.TensorSpec{}, nil, ErrUnsupportedPipeline
			}
			shape = append(shape, dim.Fixed)
			elems *= dim.Fixed
		}
	}
	if !seqSeen || elems != uint64(tokenLen) {
		return sharedproto.TensorSpec{}, nil, ErrUnsupportedPipeline
	}
	return sharedproto.TensorSpec{Name: spec.Name, DType: "i64", Shape: shape}, nil, nil
}

func encodeFirstInput(spec pipeline.TensorSpec, tokens []uint64) (sharedproto.TensorSpec, []byte, error) {
	tensor, _, err := concretizeFirstInput(spec, len(tokens))
	if err != nil {
		return sharedproto.TensorSpec{}, nil, err
	}
	data := make([]byte, len(tokens)*8)
	for i, tok := range tokens {
		if tok > math.MaxUint32 {
			return sharedproto.TensorSpec{}, nil, ErrInvalidRequest
		}
		binary.LittleEndian.PutUint64(data[i*8:(i+1)*8], tok)
	}
	return tensor, data, nil
}

func validateStageOutput(actual sharedproto.TensorSpec, data []byte, want pipeline.TensorSpec) error {
	if actual.Name != want.Name || actual.DType != want.DType || len(actual.Shape) != len(want.Shape) {
		return ErrUnsupportedOutput
	}
	var elems uint64 = 1
	for i, dim := range want.Shape {
		if actual.Shape[i] == 0 || actual.Shape[i] > math.MaxUint32 {
			return ErrUnsupportedOutput
		}
		if dim.Sequence {
			// dynamic dimension; concrete value comes from the donor output
		} else if actual.Shape[i] != dim.Fixed {
			return ErrUnsupportedOutput
		}
		if elems > (uint64(1)<<40)/actual.Shape[i] {
			return ErrUnsupportedOutput
		}
		elems *= actual.Shape[i]
	}
	esize, ok := pipelineDTypeSize(actual.DType)
	if !ok || elems > (uint64(1)<<40)/esize {
		return ErrUnsupportedOutput
	}
	if uint64(len(data)) != elems*esize || len(data) == 0 {
		return ErrUnsupportedOutput
	}
	return nil
}

func nextStageInput(want pipeline.TensorSpec, actual sharedproto.TensorSpec) (sharedproto.TensorSpec, error) {
	if actual.Name != want.Name || actual.DType != want.DType || len(actual.Shape) != len(want.Shape) {
		return sharedproto.TensorSpec{}, ErrUnsupportedPipeline
	}
	shape := make([]uint64, len(actual.Shape))
	for i, dim := range want.Shape {
		if !dim.Sequence && dim.Fixed != actual.Shape[i] {
			return sharedproto.TensorSpec{}, ErrUnsupportedPipeline
		}
		shape[i] = actual.Shape[i]
	}
	return sharedproto.TensorSpec{Name: want.Name, DType: want.DType, Shape: shape}, nil
}

func decodeTokenOutput(actual sharedproto.TensorSpec, data []byte, want pipeline.TensorSpec) ([]uint64, error) {
	if err := validateStageOutput(actual, data, want); err != nil {
		return nil, err
	}
	esize, _ := pipelineDTypeSize(actual.DType)
	var tokens []uint64
	switch actual.DType {
	case "i8", "u8", "i16", "u16", "i32", "u32", "i64", "u64":
	default:
		return nil, ErrUnsupportedOutput
	}
	if esize == 0 || uint64(len(data))%esize != 0 {
		return nil, ErrUnsupportedOutput
	}
	count := len(data) / int(esize)
	if count == 0 || count > sharedproto.MaxTokensPerFrame {
		return nil, ErrUnsupportedOutput
	}
	tokens = make([]uint64, 0, count)
	for off := 0; off < len(data); off += int(esize) {
		var v uint64
		switch actual.DType {
		case "i8":
			s := int8(data[off])
			if s < 0 {
				return nil, ErrUnsupportedOutput
			}
			v = uint64(s)
		case "u8":
			v = uint64(data[off])
		case "i16":
			s := int16(binary.LittleEndian.Uint16(data[off:]))
			if s < 0 {
				return nil, ErrUnsupportedOutput
			}
			v = uint64(s)
		case "u16":
			v = uint64(binary.LittleEndian.Uint16(data[off:]))
		case "i32":
			s := int32(binary.LittleEndian.Uint32(data[off:]))
			if s < 0 {
				return nil, ErrUnsupportedOutput
			}
			v = uint64(s)
		case "u32":
			v = uint64(binary.LittleEndian.Uint32(data[off:]))
		case "i64":
			s := int64(binary.LittleEndian.Uint64(data[off:]))
			if s < 0 {
				return nil, ErrUnsupportedOutput
			}
			v = uint64(s)
		case "u64":
			v = binary.LittleEndian.Uint64(data[off:])
		}
		if v > math.MaxUint32 {
			return nil, ErrUnsupportedOutput
		}
		tokens = append(tokens, v)
	}
	return tokens, nil
}

func (s *Service) requestPipelineShared(ctx context.Context, req PipelineRequest) (*PipelineResponse, error) {
	if s == nil || s.Ledger == nil {
		return nil, ErrInvalidRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !manifestRE.MatchString(req.Manifest) || !templateHashRE.MatchString(req.TemplateHash) ||
		len(req.PromptTokens) == 0 || len(req.PromptTokens) > sharedproto.MaxTokensPerFrame ||
		(len(req.Routes) == 0 && len(s.TrackerURLs) == 0) || req.Descriptor == nil {
		return nil, ErrInvalidRequest
	}
	for _, tok := range req.PromptTokens {
		if tok > math.MaxUint32 {
			return nil, ErrInvalidRequest
		}
	}
	maxContext := req.MaxContext
	if maxContext == 0 {
		maxContext = 1024
	}
	if maxContext > (1<<24) || uint64(len(req.PromptTokens)) > maxContext {
		return nil, ErrInvalidRequest
	}
	deadlineMs := req.DeadlineMs
	if deadlineMs == 0 {
		deadlineMs = sharednode.DefaultDeadlineMs
	}
	if deadlineMs > sharedproto.MaxDeadlineMs {
		return nil, ErrInvalidRequest
	}
	order, err := pipelineStageOrder(req.Descriptor)
	if err != nil {
		return nil, err
	}
	if len(req.StageMemory) == 0 {
		return nil, ErrInvalidRequest
	}
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(deadlineMs)*time.Millisecond)
	defer cancel()
	now := nowFn().UTC()

	routes := append([]warmroute.RouteEntry(nil), req.Routes...)
	if len(routes) == 0 {
		for _, st := range order {
			found, derr := s.discoverRoutes(reqCtx, req.Manifest, st.ID, now)
			if derr != nil {
				if reqCtx.Err() != nil {
					return nil, reqCtx.Err()
				}
				return nil, derr
			}
			routes = append(routes, found...)
		}
	}
	if s.Denied != nil || s.RelayAllowed != nil {
		filtered := routes[:0]
		for _, r := range routes {
			if s.Denied != nil && s.Denied(r.DonorID) {
				continue
			}
			if s.RelayAllowed != nil && !s.RelayAllowed(r.RelayURL, now) {
				continue
			}
			filtered = append(filtered, r)
		}
		routes = filtered
	}
	requirements := make([]warmroute.StageRequirement, 0, len(order))
	for _, st := range order {
		mem := req.StageMemory[st.ID]
		if mem == 0 {
			return nil, ErrInvalidRequest
		}
		ctxLen := maxContext
		if st.ContextMax > 0 && uint64(st.ContextMax) < ctxLen {
			ctxLen = uint64(st.ContextMax)
		}
		if ctxLen == 0 || ctxLen > math.MaxUint32 || uint64(len(req.PromptTokens)) > ctxLen || st.MaxBatch == 0 {
			return nil, ErrInvalidRequest
		}
		requirements = append(requirements, warmroute.StageRequirement{
			ID: st.ID, MemoryBytes: mem, ContextLen: uint32(ctxLen), Batch: 1,
		})
	}
	edges := make([][2]string, 0, len(req.Descriptor.Edges))
	for _, e := range req.Descriptor.Edges {
		edges = append(edges, [2]string{e.From, e.To})
	}
	plan, err := warmroute.Build(warmroute.PlanRequest{
		Manifest: req.Manifest, Mode: warmroute.ModePipeline,
		Stages: requirements, Edges: edges,
		MinBandwidthMbps: req.MinBandwidthMbps, MaxRTTMs: req.MaxRTTMs,
	}, routes, now)
	if err != nil {
		if errors.Is(err, warmroute.ErrInvalidRequest) {
			return nil, ErrInvalidRequest
		}
		return nil, ErrNoRoute
	}
	if len(plan.Routes) != len(order) {
		return nil, ErrNoRoute
	}
	for i := range order {
		if plan.Routes[i].Stage != order[i].ID || plan.Routes[i].Entry.Direct {
			return nil, ErrNoRoute
		}
		if s.Denied != nil && s.Denied(plan.Routes[i].Entry.DonorID) {
			return nil, ErrNoRoute
		}
		if s.RelayAllowed != nil && !s.RelayAllowed(plan.Routes[i].Entry.RelayURL, now) {
			return nil, ErrNoRoute
		}
	}

	_, reqKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, ErrInvalidRequest
	}
	requesterID := identity.NodeID(reqKey.Public().(ed25519.PublicKey))
	firstDesc := order[0].Inputs[0]
	inputSpec, inputData, err := encodeFirstInput(firstDesc, req.PromptTokens)
	if err != nil {
		return nil, err
	}
	resp := &PipelineResponse{Manifest: req.Manifest, Stages: make([]PipelineStageResult, 0, len(order))}
	for i, st := range order {
		route := plan.Routes[i].Entry
		sessionID := route.SessionID
		if sessionID == "" {
			sessionID, err = randomSessionID()
			if err != nil {
				return nil, ErrInvalidRequest
			}
		}
		inputDigest, err := pipelineSpecDigest(inputSpec)
		if err != nil {
			return nil, err
		}
		outputDigest, err := pipelineSpecDigest(st.Outputs[0])
		if err != nil {
			return nil, err
		}
		ctxLen := requirements[i].ContextLen
		peer, err := sharednet.OpenPeer(reqCtx, sharednet.PeerConfig{
			RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: sessionID,
			Role: relaywire.RoleRequester, Mode: sharedflow.ModePipeline, HTTP: s.HTTP, Now: nowFn,
		})
		if err != nil {
			if reqCtx.Err() != nil {
				return nil, reqCtx.Err()
			}
			return nil, err
		}
		stageResp, reqErr := sharednode.RequestStage(reqCtx, peer, sharednode.StageRequest{
			Manifest: req.Manifest, Stage: st.ID, SessionID: sessionID, RelayTicket: route.RelayTicket,
			Input: inputSpec, InputData: inputData,
			InputSpecDigest: inputDigest, OutputSpecDigest: outputDigest,
			MaxSteps: 1, DeadlineMs: deadlineMs, ContextLen: uint64(ctxLen), Batch: 1,
			RequesterKey: reqKey, DonorID: route.DonorID, Now: nowFn,
		})
		peer.Close()
		if reqErr != nil {
			if reqCtx.Err() != nil {
				return nil, reqCtx.Err()
			}
			return nil, reqErr
		}
		if err := validateStageOutput(stageResp.Output, stageResp.OutputData, st.Outputs[0]); err != nil {
			return nil, err
		}
		if stageResp.Receipt == nil {
			return nil, ErrReceiptRejected
		}
		applied, err := s.Ledger.ApplyAsRequester(*stageResp.Receipt, requesterID, nowFn())
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrReceiptRejected, err)
		}
		labelReq := Request{Manifest: req.Manifest, TemplateHash: req.TemplateHash, ManifestSigned: req.ManifestSigned}
		resp.Stages = append(resp.Stages, PipelineStageResult{
			Stage: st.ID, SessionID: sessionID, RequestID: stageResp.RequestID,
			LeaseID: stageResp.LeaseID, DonorID: route.DonorID,
			ReceiptID: applied.ReceiptID, Receipt: &applied, Labels: s.routeLabelsFor(labelReq, route, now),
		})
		if i == len(order)-1 {
			tokens, err := decodeTokenOutput(stageResp.Output, stageResp.OutputData, st.Outputs[0])
			if err != nil {
				return nil, err
			}
			resp.OutputTokens = tokens
			break
		}
		next, err := nextStageInput(order[i+1].Inputs[0], stageResp.Output)
		if err != nil {
			return nil, err
		}
		inputSpec = next
		inputData = append([]byte(nil), stageResp.OutputData...)
	}
	return resp, nil
}
