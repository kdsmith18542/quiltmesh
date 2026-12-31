package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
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

const defaultStageAttemptTimeoutMs = 5000

var (
	// ErrUnsupportedPipeline rejects unsupported pipeline shapes (MoE expert
	// groups, multiple roots/sinks, or malformed tensor wiring).
	ErrUnsupportedPipeline = errors.New("sharedrequester: unsupported pipeline")
	// ErrUnsupportedOutput rejects malformed or unsupported final stage
	// tensors (only integer token IDs or finite float f16/bf16/f32 logits are
	// accepted).
	ErrUnsupportedOutput = errors.New("sharedrequester: unsupported pipeline output")
	// ErrTimeout indicates a single stage attempt exceeded its bound.
	ErrTimeout = errors.New("sharedrequester: stage attempt timeout")
)

// PipelineRequest is the requester-side pipeline-stage text/token path. The
// signed manifest descriptor fixes the stage DAG and tensor boundaries; the
// single root input carries prompt token IDs and the single sink output
// returns output token IDs. Intermediate stages may have named multi-input/
// multi-output tensors and branching/fan-in wiring.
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
	// MaxAttempts bounds recompute/retry attempts per stage on donor churn
	// (default 2, max 4). Retries reuse the same input checkpoint reference and
	// select another eligible donor.
	MaxAttempts int
	// StageAttemptTimeoutMs bounds one stage attempt (handshake, input send,
	// compute and output receive) so a killed or unresponsive donor is detected
	// and recomputed on an alternate route. Zero uses the default 5 s; the
	// effective bound is also capped by the overall request deadline.
	StageAttemptTimeoutMs uint64
	// DecodeSteps runs the pipeline for explicit stateful decode steps
	// (default 1, max pipeline.MaxDecodeSteps). Step > 1 feeds the last token
	// of the previous step's sink output into the root token input and carries
	// each stage's declared hidden/KV state tensors across steps.
	DecodeSteps uint64
	// Sampling configures requester-side decoding when the sink emits float
	// logits (f16/bf16/f32). Zero temperature is deterministic argmax.
	Sampling Sampling
}

// PipelineStageResult is metadata + the applied ledger receipt for one stage.
type PipelineStageResult struct {
	Stage         string `json:"stage"`
	SessionID     string `json:"sessionId"`
	RequestID     string `json:"requestId"`
	LeaseID       string `json:"leaseId"`
	DonorID       string `json:"donorId"`
	ReceiptID     string `json:"receiptId"`
	CheckpointRef string `json:"checkpointRef,omitempty"`
	Attempts      int    `json:"attempts,omitempty"`
	// Step is the 1-based decode step when DecodeSteps > 1 (omitted for
	// legacy single-step requests).
	Step    uint32                   `json:"step,omitempty"`
	Receipt *reciprocity.ApplyResult `json:"receipt"`
	Labels  *rolecert.Labels         `json:"labels,omitempty"`
}

// PipelineResponse is the requester-visible pipeline result.
type PipelineResponse struct {
	Manifest     string   `json:"manifest"`
	OutputTokens []uint64 `json:"outputTokens"`
	// DecodeSteps and StepOutputs are present only for multi-step stateful
	// requests (DecodeSteps > 1).
	DecodeSteps int                   `json:"decodeSteps,omitempty"`
	StepOutputs [][]uint64            `json:"stepOutputs,omitempty"`
	Stages      []PipelineStageResult `json:"stages"`
	// Timing is set for a completed chain.
	Timing *ChainTiming `json:"timing,omitempty"`
}

// ChainTiming says where a chain reply's time went, as the requester saw it.
// It holds durations only and stays on the requester's PC.
type ChainTiming struct {
	// RouteMs covers finding a chain and waiting in line for one.
	RouteMs int64 `json:"routeMs"`
	// FailedMs covers earlier chains of this request that failed, and Failed
	// counts them.
	FailedMs int64 `json:"failedMs,omitempty"`
	Failed   int   `json:"failed,omitempty"`
	// Prepared says the chain was set up before the message was sent, so this
	// reply did not wait for OfferMs or SetupMs.
	Prepared bool `json:"prepared,omitempty"`
	// OfferMs covers opening every donor's session and its answer to the offer.
	OfferMs int64 `json:"offerMs"`
	// SetupMs covers linking the donors and loading their layers.
	SetupMs int64 `json:"setupMs"`
	// FirstTokenMs runs from sending the prompt to the first tokens.
	FirstTokenMs int64 `json:"firstTokenMs"`
	// DecodeMs runs from the first tokens to the last.
	DecodeMs int64 `json:"decodeMs"`
	// Pass describes the gaps between the messages of the reply. Each holds
	// what one pass over the chain produced. Absent for a one-message reply.
	Pass *PassTiming `json:"pass,omitempty"`
	// CloseMs covers closing the stages and exchanging receipts.
	CloseMs int64 `json:"closeMs"`
	// StageSetupMs is each stage's own part of SetupMs, in chain order.
	StageSetupMs []int64 `json:"stageSetupMs"`
}

// PassTiming says how far apart the tokens of a reply arrived and how much that
// varied. A donor that sends on a beat hides how long its passes really took.
type PassTiming struct {
	Count int     `json:"count"`
	P50Ms float64 `json:"p50Ms"`
	P90Ms float64 `json:"p90Ms"`
	P95Ms float64 `json:"p95Ms"`
	MaxMs float64 `json:"maxMs"`
	// ByTokens splits the passes by how many tokens they produced.
	ByTokens []PassTokens `json:"byTokens"`
}

// PassTokens is the passes that produced Tokens tokens.
type PassTokens struct {
	Tokens int     `json:"tokens"`
	Count  int     `json:"count"`
	P50Ms  float64 `json:"p50Ms"`
}

// passSample is one pass: its tokens, and the time since the one before.
type passSample struct {
	tokens int
	took   time.Duration
}

func summarizePasses(samples []passSample) *PassTiming {
	if len(samples) == 0 {
		return nil
	}
	all := make([]time.Duration, 0, len(samples))
	byTokens := map[int][]time.Duration{}
	for _, s := range samples {
		all = append(all, s.took)
		byTokens[s.tokens] = append(byTokens[s.tokens], s.took)
	}
	// Nearest rank: the smallest value with at least pct% at or below it.
	at := func(sorted []time.Duration, pct int) float64 {
		return float64(sorted[(len(sorted)*pct+99)/100-1].Microseconds()) / 1000
	}
	slices.Sort(all)
	out := &PassTiming{Count: len(all), P50Ms: at(all, 50), P90Ms: at(all, 90), P95Ms: at(all, 95), MaxMs: at(all, 100)}
	for _, n := range slices.Sorted(maps.Keys(byTokens)) {
		took := byTokens[n]
		slices.Sort(took)
		out.ByTokens = append(out.ByTokens, PassTokens{Tokens: n, Count: len(took), P50Ms: at(took, 50)})
	}
	return out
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

type stageInputBinding struct {
	Pattern    pipeline.TensorSpec
	External   bool
	FromStage  string
	FromTensor string
	// StateKey is non-empty for a declared hidden/KV state input carried
	// across decode steps instead of wired from a DAG edge.
	StateKey string
}

type plannedStage struct {
	Stage      pipeline.Stage
	Inputs     []stageInputBinding
	Root       bool
	Sink       bool
	SliceGroup int
	SinkOutput string
}

type plannedExpertGroup struct {
	Group         pipeline.ExpertGroup
	RoutingTensor string
}

type pipelineExecution struct {
	Stages []plannedStage
	Groups []plannedExpertGroup
}

// buildPipelineExecution validates a descriptor DAG for requester
// orchestration. It supports multi-input/multi-output stages and branching
// DAGs with a unique root stage receiving the prompt token tensor and a unique
// sink stage producing the final single integer token tensor. MoE expert
// routing remains outside this path.
func buildPipelineExecution(d *pipeline.Descriptor) (*pipelineExecution, error) {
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
	byID := make(map[string]*pipeline.Stage, len(d.Stages))
	stateInputKeys := make(map[string]map[string]string, len(d.Stages))
	stateOutputKeys := make(map[string]map[string]string, len(d.Stages))
	for i := range d.Stages {
		st := &d.Stages[i]
		if len(st.Inputs) == 0 || len(st.Outputs) == 0 ||
			len(st.Inputs) > sharedproto.MaxStageTensors || len(st.Outputs) > sharedproto.MaxStageTensors {
			return nil, ErrUnsupportedPipeline
		}
		byID[st.ID] = st
		inKeys := make(map[string]string, len(st.States))
		outKeys := make(map[string]string, len(st.States))
		for _, sb := range st.States {
			inKeys[sb.Input] = sb.Key
			outKeys[sb.Output] = sb.Key
		}
		stateInputKeys[st.ID] = inKeys
		stateOutputKeys[st.ID] = outKeys
	}
	indeg := make(map[string]int, len(d.Stages))
	outdeg := make(map[string]int, len(d.Stages))
	outgoing := make(map[string][]string, len(d.Stages))
	for i := range d.Stages {
		id := d.Stages[i].ID
		indeg[id] = 0
		outdeg[id] = 0
	}
	for _, e := range d.Edges {
		if _, ok := byID[e.From]; !ok {
			return nil, ErrUnsupportedPipeline
		}
		if _, ok := byID[e.To]; !ok {
			return nil, ErrUnsupportedPipeline
		}
		indeg[e.To]++
		outdeg[e.From]++
		outgoing[e.From] = append(outgoing[e.From], e.To)
	}
	var roots, sinks []string
	for i := range d.Stages {
		id := d.Stages[i].ID
		if indeg[id] == 0 {
			roots = append(roots, id)
		}
		if outdeg[id] == 0 {
			sinks = append(sinks, id)
		}
	}
	if len(roots) != 1 || len(sinks) != 1 {
		return nil, ErrUnsupportedPipeline
	}
	rootID, sinkID := roots[0], sinks[0]
	rootDataInputs := 0
	for i := range byID[rootID].Inputs {
		if stateInputKeys[rootID][byID[rootID].Inputs[i].Name] == "" {
			rootDataInputs++
		}
	}
	sinkDataOutputs := 0
	for i := range byID[sinkID].Outputs {
		if stateOutputKeys[sinkID][byID[sinkID].Outputs[i].Name] == "" {
			sinkDataOutputs++
		}
	}
	if rootDataInputs != 1 || sinkDataOutputs != 1 {
		return nil, ErrUnsupportedPipeline
	}
	// Deterministic Kahn topological order (descriptor Order then ID).
	less := func(a, b string) bool {
		sa, sb := byID[a], byID[b]
		if sa.Order != sb.Order {
			return sa.Order < sb.Order
		}
		return a < b
	}
	ready := []string{rootID}
	orderIDs := make([]string, 0, len(d.Stages))
	indegWork := make(map[string]int, len(indeg))
	for k, v := range indeg {
		indegWork[k] = v
	}
	for len(ready) > 0 {
		sort.Slice(ready, func(i, j int) bool { return less(ready[i], ready[j]) })
		id := ready[0]
		ready = ready[1:]
		orderIDs = append(orderIDs, id)
		next := append([]string(nil), outgoing[id]...)
		for _, to := range next {
			indegWork[to]--
			if indegWork[to] == 0 {
				ready = append(ready, to)
			}
		}
	}
	if len(orderIDs) != len(d.Stages) {
		return nil, ErrUnsupportedPipeline
	}
	planned := make(map[string]*plannedStage, len(d.Stages))
	for i := range d.Stages {
		st := &d.Stages[i]
		ps := &plannedStage{Stage: *st, Root: st.ID == rootID, Sink: st.ID == sinkID, SliceGroup: -1}
		ps.Inputs = make([]stageInputBinding, len(st.Inputs))
		for j := range st.Inputs {
			ps.Inputs[j].Pattern = st.Inputs[j]
			ps.Inputs[j].StateKey = stateInputKeys[st.ID][st.Inputs[j].Name]
		}
		if ps.Sink {
			for _, out := range st.Outputs {
				if stateOutputKeys[st.ID][out.Name] == "" {
					ps.SinkOutput = out.Name
					break
				}
			}
		}
		planned[st.ID] = ps
	}
	rootExternalSet := false
	for j := range planned[rootID].Inputs {
		if planned[rootID].Inputs[j].StateKey == "" {
			planned[rootID].Inputs[j].External = true
			rootExternalSet = true
			break
		}
	}
	if !rootExternalSet {
		return nil, ErrUnsupportedPipeline
	}
	for _, e := range d.Edges {
		from := byID[e.From]
		to := planned[e.To]
		matched := false
		for _, out := range from.Outputs {
			if stateOutputKeys[e.From][out.Name] != "" {
				continue
			}
			for j := range to.Inputs {
				b := &to.Inputs[j]
				if b.StateKey != "" {
					continue
				}
				in := b.Pattern
				if out.Name != in.Name {
					continue
				}
				if !pipelineTensorCompatible(out, in) {
					return nil, ErrUnsupportedPipeline
				}
				if b.External || b.FromStage != "" {
					return nil, ErrUnsupportedPipeline
				}
				b.FromStage = e.From
				b.FromTensor = out.Name
				matched = true
			}
		}
		if !matched {
			return nil, ErrUnsupportedPipeline
		}
	}
	for _, id := range orderIDs {
		ps := planned[id]
		for j := range ps.Inputs {
			b := &ps.Inputs[j]
			if b.StateKey != "" {
				continue
			}
			if b.External && ps.Root {
				continue
			}
			if b.External || b.FromStage == "" || b.FromTensor == "" {
				return nil, ErrUnsupportedPipeline
			}
		}
	}
	// MoE expert groups: each slice stage is conditional on the router stage's
	// routing tensor and fans out only to selected slices; the combine stage
	// receives all slice outputs (zero-filled for unselected slices).
	execGroups := make([]plannedExpertGroup, len(d.Experts))
	sliceGroup := make(map[string]int)
	groupSpecial := make(map[string]bool)
	for gi := range d.Experts {
		groupSpecial[d.Experts[gi].RouterStage] = true
		groupSpecial[d.Experts[gi].CombineStage] = true
	}
	for gi := range d.Experts {
		eg := d.Experts[gi]
		if len(byID[eg.RouterStage].States) > 0 || len(byID[eg.CombineStage].States) > 0 {
			return nil, ErrUnsupportedPipeline
		}
		router := byID[eg.RouterStage]
		routingName := eg.RoutingTensor
		if routingName == "" {
			matches := 0
			for _, out := range router.Outputs {
				if pipeline.IsIntegerDType(out.DType) {
					routingName = out.Name
					matches++
				}
			}
			if matches != 1 {
				return nil, ErrUnsupportedPipeline
			}
		}
		foundRouting := false
		for _, out := range router.Outputs {
			if out.Name == routingName && pipeline.IsIntegerDType(out.DType) {
				foundRouting = true
				break
			}
		}
		if !foundRouting {
			return nil, ErrUnsupportedPipeline
		}
		execGroups[gi] = plannedExpertGroup{Group: eg, RoutingTensor: routingName}
		for _, sl := range eg.Slices {
			if groupSpecial[sl.StageID] {
				return nil, ErrUnsupportedPipeline
			}
			if _, dup := sliceGroup[sl.StageID]; dup {
				return nil, ErrUnsupportedPipeline
			}
			sliceGroup[sl.StageID] = gi
			ps := planned[sl.StageID]
			if ps == nil || len(ps.Inputs) == 0 || len(ps.Stage.States) > 0 {
				return nil, ErrUnsupportedPipeline
			}
			for j := range ps.Inputs {
				b := ps.Inputs[j]
				if b.StateKey != "" {
					return nil, ErrUnsupportedPipeline
				}
				if b.External || b.FromStage != eg.RouterStage {
					return nil, ErrUnsupportedPipeline
				}
			}
			hasToCombine := false
			for _, e := range d.Edges {
				if e.From != sl.StageID {
					continue
				}
				if e.To != eg.CombineStage {
					return nil, ErrUnsupportedPipeline
				}
				hasToCombine = true
			}
			if !hasToCombine {
				return nil, ErrUnsupportedPipeline
			}
		}
	}
	for id, gi := range sliceGroup {
		planned[id].SliceGroup = gi
	}
	ordered := make([]plannedStage, 0, len(orderIDs))
	for _, id := range orderIDs {
		ordered = append(ordered, *planned[id])
	}
	return &pipelineExecution{Stages: ordered, Groups: execGroups}, nil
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

func decodeIntegerTensor(actual sharedproto.TensorSpec, data []byte) ([]uint64, error) {
	if !pipeline.IsIntegerDType(actual.DType) {
		return nil, ErrUnsupportedOutput
	}
	esize, ok := pipelineDTypeSize(actual.DType)
	if !ok || esize == 0 || len(data) == 0 || uint64(len(data))%esize != 0 {
		return nil, ErrUnsupportedOutput
	}
	count := len(data) / int(esize)
	values := make([]uint64, 0, count)
	for off := 0; off < len(data); off += int(esize) {
		var v uint64
		switch actual.DType {
		case "i8":
			x := int8(data[off])
			if x < 0 {
				return nil, ErrUnsupportedOutput
			}
			v = uint64(x)
		case "u8":
			v = uint64(data[off])
		case "i16":
			x := int16(binary.LittleEndian.Uint16(data[off:]))
			if x < 0 {
				return nil, ErrUnsupportedOutput
			}
			v = uint64(x)
		case "u16":
			v = uint64(binary.LittleEndian.Uint16(data[off:]))
		case "i32":
			x := int32(binary.LittleEndian.Uint32(data[off:]))
			if x < 0 {
				return nil, ErrUnsupportedOutput
			}
			v = uint64(x)
		case "u32":
			v = uint64(binary.LittleEndian.Uint32(data[off:]))
		case "i64":
			x := int64(binary.LittleEndian.Uint64(data[off:]))
			if x < 0 {
				return nil, ErrUnsupportedOutput
			}
			v = uint64(x)
		case "u64":
			v = binary.LittleEndian.Uint64(data[off:])
		default:
			return nil, ErrUnsupportedOutput
		}
		values = append(values, v)
	}
	if len(values) == 0 {
		return nil, ErrUnsupportedOutput
	}
	return values, nil
}

func selectExpertSlices(actual sharedproto.TensorSpec, data []byte, group pipeline.ExpertGroup) (map[string]bool, error) {
	values, err := decodeIntegerTensor(actual, data)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid MoE routing tensor", ErrUnsupportedOutput)
	}
	topK := int(group.TopK)
	if topK == 0 {
		topK = 1
	}
	if topK > int(group.ExpertCount) || len(values)%topK != 0 {
		return nil, fmt.Errorf("%w: invalid MoE top-k routing", ErrUnsupportedOutput)
	}
	selectedExperts := map[uint32]bool{}
	for i := 0; i < len(values); i += topK {
		seen := map[uint64]bool{}
		for j := 0; j < topK; j++ {
			v := values[i+j]
			if v >= uint64(group.ExpertCount) || seen[v] {
				return nil, fmt.Errorf("%w: invalid MoE expert selection", ErrUnsupportedOutput)
			}
			seen[v] = true
			selectedExperts[uint32(v)] = true
		}
	}
	if len(selectedExperts) == 0 {
		return nil, fmt.Errorf("%w: empty MoE expert selection", ErrUnsupportedOutput)
	}
	selectedSlices := map[string]bool{}
	for _, slice := range group.Slices {
		for expert := range selectedExperts {
			if expert >= slice.ExpertFrom && expert < slice.ExpertTo {
				selectedSlices[slice.StageID] = true
				break
			}
		}
	}
	if len(selectedSlices) == 0 {
		return nil, fmt.Errorf("%w: no MoE slice selected", ErrUnsupportedOutput)
	}
	return selectedSlices, nil
}

func synthesizeZeroSliceOutputs(planned plannedStage, stageOutputs map[string]map[string]sharedproto.StageTensor) (map[string]sharedproto.StageTensor, error) {
	var template sharedproto.TensorSpec
	for _, binding := range planned.Inputs {
		if binding.FromStage == "" {
			continue
		}
		producer, ok := stageOutputs[binding.FromStage]
		if !ok {
			continue
		}
		out, ok := producer[binding.FromTensor]
		if !ok {
			continue
		}
		template = out.Tensor
		break
	}
	if template.Name == "" {
		return nil, ErrUnsupportedPipeline
	}
	outputs := make(map[string]sharedproto.StageTensor, len(planned.Stage.Outputs))
	total := uint64(0)
	for _, pattern := range planned.Stage.Outputs {
		if len(pattern.Shape) != len(template.Shape) {
			return nil, ErrUnsupportedPipeline
		}
		shape := make([]uint64, len(pattern.Shape))
		elems := uint64(1)
		for i, dim := range pattern.Shape {
			if dim.Sequence {
				if template.Shape[i] == 0 {
					return nil, ErrUnsupportedPipeline
				}
				shape[i] = template.Shape[i]
			} else {
				shape[i] = dim.Fixed
			}
			if shape[i] == 0 || elems > (uint64(1)<<40)/shape[i] {
				return nil, ErrUnsupportedPipeline
			}
			elems *= shape[i]
		}
		esize, ok := pipelineDTypeSize(pattern.DType)
		if !ok || esize == 0 || elems > (sharedproto.MaxStageTensorBytes-total)/esize {
			return nil, ErrUnsupportedPipeline
		}
		bytes := elems * esize
		total += bytes
		spec := sharedproto.TensorSpec{Name: pattern.Name, DType: pattern.DType, Shape: shape}
		if _, err := sharedproto.ValidateTensorSpec(spec); err != nil {
			return nil, ErrUnsupportedPipeline
		}
		data := make([]byte, bytes)
		if err := sharedproto.ValidateStageTensorData(spec, data); err != nil {
			return nil, ErrUnsupportedPipeline
		}
		outputs[pattern.Name] = sharedproto.StageTensor{Tensor: spec, Data: data}
	}
	if len(outputs) != len(planned.Stage.Outputs) {
		return nil, ErrUnsupportedPipeline
	}
	return outputs, nil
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
	maxAttempts := req.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = 2
	}
	if maxAttempts < 1 || maxAttempts > 4 {
		return nil, ErrInvalidRequest
	}
	attemptTimeoutMs := req.StageAttemptTimeoutMs
	if attemptTimeoutMs == 0 {
		attemptTimeoutMs = defaultStageAttemptTimeoutMs
	}
	if attemptTimeoutMs > sharedproto.MaxDeadlineMs {
		return nil, ErrInvalidRequest
	}
	attemptTimeout := time.Duration(attemptTimeoutMs) * time.Millisecond
	decodeSteps := req.DecodeSteps
	if decodeSteps == 0 {
		decodeSteps = 1
	}
	if decodeSteps > pipeline.MaxDecodeSteps || uint64(len(req.PromptTokens))+decodeSteps-1 > maxContext {
		return nil, ErrInvalidRequest
	}
	sampler, err := newPipelineSampler(req.Sampling)
	if err != nil {
		return nil, err
	}
	execPlan, err := buildPipelineExecution(req.Descriptor)
	if err != nil {
		return nil, err
	}
	order := execPlan.Stages
	if len(req.StageMemory) == 0 {
		return nil, ErrInvalidRequest
	}
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(deadlineMs)*time.Millisecond)
	defer cancel()
	requirements := make([]warmroute.StageRequirement, 0, len(order))
	for _, st := range order {
		mem := req.StageMemory[st.Stage.ID]
		if mem == 0 {
			return nil, ErrInvalidRequest
		}
		ctxLen := maxContext
		if st.Stage.ContextMax > 0 && uint64(st.Stage.ContextMax) < ctxLen {
			ctxLen = uint64(st.Stage.ContextMax)
		}
		if ctxLen == 0 || ctxLen > math.MaxUint32 || uint64(len(req.PromptTokens))+decodeSteps-1 > ctxLen || st.Stage.MaxBatch == 0 {
			return nil, ErrInvalidRequest
		}
		requirements = append(requirements, warmroute.StageRequirement{
			ID: st.Stage.ID, MemoryBytes: mem, ContextLen: uint32(ctxLen), Batch: 1,
		})
	}
	edges := make([][2]string, 0, len(req.Descriptor.Edges))
	for _, e := range req.Descriptor.Edges {
		edges = append(edges, [2]string{e.From, e.To})
	}
	// failedDonors tracks donors that failed a stage attempt and applies to
	// every retry and later decode step of this request, so a dead donor is
	// not selected again while its tracker route is still cached.
	failedDonors := map[string]bool{}
	claim := sharednet.NewClaim() // retries and later decode steps may reopen a session
	buildWarmPlan := func(at time.Time) ([]warmroute.RouteEntry, []warmroute.RouteEntry, error) {
		routes := append([]warmroute.RouteEntry(nil), req.Routes...)
		if len(routes) == 0 {
			for _, st := range order {
				found, derr := s.discoverRoutes(reqCtx, req.Manifest, st.Stage.ID, at)
				if derr != nil {
					if reqCtx.Err() != nil {
						return nil, nil, reqCtx.Err()
					}
					return nil, nil, derr
				}
				routes = append(routes, found...)
			}
		}
		if s.Denied != nil || s.RelayAllowed != nil || len(failedDonors) > 0 {
			filtered := routes[:0]
			for _, r := range routes {
				if failedDonors[r.DonorID] {
					continue
				}
				if s.Denied != nil && s.Denied(r.DonorID) {
					continue
				}
				if s.RelayAllowed != nil && !s.RelayAllowed(r.RelayURL, at) {
					continue
				}
				filtered = append(filtered, r)
			}
			routes = filtered
		}
		plan, perr := warmroute.Build(warmroute.PlanRequest{
			Manifest: req.Manifest, Mode: warmroute.ModePipeline,
			Stages: requirements, Edges: edges,
			MinBandwidthMbps: req.MinBandwidthMbps, MaxRTTMs: req.MaxRTTMs,
		}, routes, at)
		if perr != nil {
			if errors.Is(perr, warmroute.ErrInvalidRequest) {
				return nil, nil, ErrInvalidRequest
			}
			return nil, nil, ErrNoRoute
		}
		if len(plan.Routes) != len(order) {
			return nil, nil, ErrNoRoute
		}
		ordered := make([]warmroute.RouteEntry, len(order))
		for i := range order {
			if plan.Routes[i].Stage != order[i].Stage.ID || plan.Routes[i].Entry.Direct {
				return nil, nil, ErrNoRoute
			}
			if s.Denied != nil && s.Denied(plan.Routes[i].Entry.DonorID) {
				return nil, nil, ErrNoRoute
			}
			if s.RelayAllowed != nil && !s.RelayAllowed(plan.Routes[i].Entry.RelayURL, at) {
				return nil, nil, ErrNoRoute
			}
			ordered[i] = plan.Routes[i].Entry
		}
		return ordered, routes, nil
	}
	reqKey, err := s.newRequesterKey()
	if err != nil {
		return nil, ErrInvalidRequest
	}
	requesterID := identity.NodeID(reqKey.Public().(ed25519.PublicKey))
	resp := &PipelineResponse{Manifest: req.Manifest, Stages: make([]PipelineStageResult, 0, len(order)*int(decodeSteps))}
	if decodeSteps > 1 {
		resp.DecodeSteps = int(decodeSteps)
	}
	persistentState := make(map[string]map[string]sharedproto.StageTensor)
	defer func() { wipeStageState(persistentState) }()
	var prevTokens []uint64
	for step := uint64(1); step <= decodeSteps; step++ {
		orderedPlan, candidateRoutes, err := buildWarmPlan(nowFn().UTC())
		if err != nil {
			return nil, err
		}
		stageOutputs := make(map[string]map[string]sharedproto.StageTensor, len(order))
		groupSelected := make([]map[string]bool, len(execPlan.Groups))
		stageRoutes := make(map[string]warmroute.RouteEntry, len(order))
		for i := range order {
			stageRoutes[order[i].Stage.ID] = orderedPlan[i]
		}
		usedDonors := map[string]bool{}
		nextState := make(map[string]map[string]sharedproto.StageTensor, len(order))
		var stepTokens []uint64
		for i, planned := range order {
			st := planned.Stage
			if planned.SliceGroup >= 0 {
				selected := groupSelected[planned.SliceGroup]
				if selected == nil {
					return nil, ErrUnsupportedPipeline
				}
				if !selected[st.ID] {
					zeros, zerr := synthesizeZeroSliceOutputs(planned, stageOutputs)
					if zerr != nil {
						return nil, zerr
					}
					stageOutputs[st.ID] = zeros
					continue
				}
			}
			route := stageRoutes[st.ID]
			inputs := make([]sharedproto.StageTensor, len(planned.Inputs))
			digestSpecs := make([]sharedproto.TensorSpec, len(planned.Inputs))
			for j, binding := range planned.Inputs {
				switch {
				case binding.StateKey != "":
					if step == 1 {
						in, zerr := zeroStateTensor(binding.Pattern)
						if zerr != nil {
							return nil, zerr
						}
						inputs[j] = in
					} else {
						byKey, ok := persistentState[st.ID]
						if !ok {
							return nil, ErrUnsupportedPipeline
						}
						prev, ok := byKey[binding.StateKey]
						if !ok {
							return nil, ErrUnsupportedPipeline
						}
						spec, serr := stateInputTensor(binding.Pattern, prev.Tensor)
						if serr != nil {
							return nil, serr
						}
						if sharedproto.ValidateStageTensorData(spec, prev.Data) != nil {
							return nil, ErrUnsupportedPipeline
						}
						inputs[j] = sharedproto.StageTensor{Tensor: spec, Data: append([]byte(nil), prev.Data...)}
					}
				case binding.External:
					if reqCtx.Err() != nil {
						return nil, reqCtx.Err()
					}
					tokens := req.PromptTokens
					if step > 1 {
						if len(prevTokens) == 0 {
							return nil, ErrUnsupportedPipeline
						}
						tokens = []uint64{prevTokens[len(prevTokens)-1]}
					}
					spec, data, ierr := encodeFirstInput(binding.Pattern, tokens)
					if ierr != nil {
						return nil, ierr
					}
					inputs[j] = sharedproto.StageTensor{Tensor: spec, Data: data}
				default:
					producer, ok := stageOutputs[binding.FromStage]
					if !ok {
						return nil, ErrUnsupportedPipeline
					}
					out, ok := producer[binding.FromTensor]
					if !ok {
						return nil, ErrUnsupportedPipeline
					}
					spec, serr := nextStageInput(binding.Pattern, out.Tensor)
					if serr != nil {
						return nil, serr
					}
					if sharedproto.ValidateStageTensorData(spec, out.Data) != nil {
						return nil, ErrUnsupportedPipeline
					}
					inputs[j] = sharedproto.StageTensor{Tensor: spec, Data: append([]byte(nil), out.Data...)}
				}
				digestSpecs[j] = inputs[j].Tensor
			}
			var inputDigest, outputDigest string
			if len(inputs) == 1 {
				inputDigest, err = pipelineSpecDigest(inputs[0].Tensor)
			} else {
				inputDigest, err = pipelineSpecDigest(digestSpecs)
			}
			if err != nil {
				return nil, err
			}
			if len(st.Outputs) == 1 {
				outputDigest, err = pipelineSpecDigest(st.Outputs[0])
			} else {
				outputDigest, err = pipelineSpecDigest(st.Outputs)
			}
			if err != nil {
				return nil, err
			}
			ctxLen := requirements[i].ContextLen
			mem := req.StageMemory[st.ID]
			inputCheckpoint := stageCheckpointRef("in", st.ID, inputs)
			attempts := 0
			var stageResp *sharednode.StageResponse
			var stageOut map[string]sharedproto.StageTensor
			var stageSessionID string
			var stageErr error
			var resume sharednode.StageResume
			defer func() { resume.Zero() }()
			for attempts < maxAttempts {
				if reqCtx.Err() != nil {
					return nil, reqCtx.Err()
				}
				attempts++
				sessionID := route.SessionID
				if sessionID == "" {
					sessionID, err = randomSessionID()
					if err != nil {
						return nil, ErrInvalidRequest
					}
				}
				attemptCtx, attemptCancel := context.WithTimeout(reqCtx, attemptTimeout)
				peer, err := sharednet.OpenPeer(attemptCtx, sharednet.PeerConfig{
					RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: sessionID,
					Role: relaywire.RoleRequester, Mode: sharedflow.ModePipeline, HTTP: s.HTTP, Now: nowFn,
					PeerID: route.DonorID, Claim: claim,
				})
				if err != nil {
					attemptExpired := attemptCtx.Err() == context.DeadlineExceeded
					attemptCancel()
					if reqCtx.Err() != nil {
						return nil, reqCtx.Err()
					}
					if attemptExpired {
						err = fmt.Errorf("%w: %v", ErrTimeout, err)
					}
					stageErr = err
				} else {
					respAttempt, nextResume, reqErr := sharednode.RequestStageResuming(attemptCtx, peer, sharednode.StageRequest{
						Manifest: req.Manifest, Stage: st.ID, SessionID: sessionID, RelayTicket: route.RelayTicket,
						Inputs: inputs, InputSpecDigest: inputDigest, OutputSpecDigest: outputDigest,
						MaxSteps: 1, DeadlineMs: deadlineMs, ContextLen: uint64(ctxLen), Batch: 1,
						RequesterKey: reqKey, DonorID: route.DonorID, Queue: s.Queue,
						CheckpointRef: inputCheckpoint, Compression: st.Compression, Now: nowFn,
					}, resume)
					attemptExpired := attemptCtx.Err() == context.DeadlineExceeded
					attemptCancel()
					peer.Close()
					resume = nextResume
					nextResume = sharednode.StageResume{}
					if reqErr != nil {
						if reqCtx.Err() != nil {
							return nil, reqCtx.Err()
						}
						if attemptExpired {
							reqErr = fmt.Errorf("%w: %v", ErrTimeout, reqErr)
						}
						stageErr = reqErr
					} else if respAttempt == nil || respAttempt.Receipt == nil {
						stageErr = ErrReceiptRejected
					} else if len(respAttempt.Outputs) != len(st.Outputs) {
						stageErr = ErrUnsupportedOutput
					} else {
						actualByName := make(map[string]sharedproto.StageTensor, len(respAttempt.Outputs))
						valid := true
						for _, out := range respAttempt.Outputs {
							if _, dup := actualByName[out.Tensor.Name]; dup {
								valid = false
								stageErr = ErrUnsupportedOutput
								break
							}
							actualByName[out.Tensor.Name] = out
						}
						if valid {
							outMap := make(map[string]sharedproto.StageTensor, len(st.Outputs))
							for _, want := range st.Outputs {
								actual, ok := actualByName[want.Name]
								if !ok {
									stageErr = ErrUnsupportedOutput
									valid = false
									break
								}
								if verr := validateStageOutput(actual.Tensor, actual.Data, want); verr != nil {
									stageErr = verr
									valid = false
									break
								}
								outMap[want.Name] = sharedproto.StageTensor{Tensor: actual.Tensor, Data: append([]byte(nil), actual.Data...)}
							}
							if valid {
								stageResp = respAttempt
								stageOut = outMap
								stageSessionID = sessionID
								stageErr = nil
							}
						}
					}
				}
				if stageErr == nil {
					break
				}
				if attempts >= maxAttempts {
					return nil, stageErr
				}
				failedDonors[route.DonorID] = true
				exclude := map[string]bool{}
				for id := range usedDonors {
					exclude[id] = true
				}
				for id := range failedDonors {
					exclude[id] = true
				}
				for id, r := range stageRoutes {
					if id != st.ID {
						exclude[r.DonorID] = true
					}
				}
				nextRoute, rerr := s.selectRetryStageRoute(req, candidateRoutes, st.ID, mem, ctxLen, exclude, nowFn().UTC())
				if rerr != nil {
					return nil, stageErr
				}
				route = nextRoute
				stageRoutes[st.ID] = route
			}
			if stageErr != nil {
				return nil, stageErr
			}
			labelReq := Request{Manifest: req.Manifest, TemplateHash: req.TemplateHash, ManifestSigned: req.ManifestSigned}
			applied, err := s.applyReceipt(*stageResp.Receipt, requesterID, nowFn())
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrReceiptRejected, err)
			}
			orderedOut := make([]sharedproto.StageTensor, len(st.Outputs))
			for oi, want := range st.Outputs {
				orderedOut[oi] = stageOut[want.Name]
			}
			outputCheckpoint := stageCheckpointRef("out", st.ID, orderedOut)
			stageResult := PipelineStageResult{
				Stage: st.ID, SessionID: stageSessionID, RequestID: stageResp.RequestID,
				LeaseID: stageResp.LeaseID, DonorID: route.DonorID,
				ReceiptID: applied.ReceiptID, CheckpointRef: outputCheckpoint, Attempts: attempts,
				Receipt: &applied, Labels: s.routeLabelsFor(labelReq, route, nowFn().UTC()),
			}
			if decodeSteps > 1 {
				stageResult.Step = uint32(step)
			}
			resp.Stages = append(resp.Stages, stageResult)
			if s.StageSpot != nil && stageHasFloatOutput(orderedOut) {
				_, _ = s.StageSpot.Submit(audit.StageSpotCandidate{
					Manifest: req.Manifest, Stage: st.ID, Donor: route.DonorID, Lease: stageResp.LeaseID,
					ContextLen: uint64(ctxLen), DeadlineMs: deadlineMs,
					InputSpecDigest: inputDigest, OutputSpecDigest: outputDigest,
					Inputs: inputs, Expected: orderedOut,
				})
			}
			usedDonors[route.DonorID] = true
			stageOutputs[st.ID] = stageOut
			if len(st.States) > 0 {
				byKey := make(map[string]sharedproto.StageTensor, len(st.States))
				for _, sb := range st.States {
					out, ok := stageOut[sb.Output]
					if !ok {
						return nil, ErrUnsupportedPipeline
					}
					byKey[sb.Key] = sharedproto.StageTensor{Tensor: out.Tensor, Data: append([]byte(nil), out.Data...)}
				}
				nextState[st.ID] = byKey
			}
			for gi := range execPlan.Groups {
				group := execPlan.Groups[gi]
				if group.Group.RouterStage != st.ID {
					continue
				}
				routing, ok := stageOut[group.RoutingTensor]
				if !ok {
					return nil, fmt.Errorf("%w: MoE routing tensor missing", ErrUnsupportedOutput)
				}
				selected, serr := selectExpertSlices(routing.Tensor, routing.Data, group.Group)
				if serr != nil {
					return nil, serr
				}
				groupSelected[gi] = selected
			}
			if planned.Sink {
				final, ok := stageOut[planned.SinkOutput]
				if !ok {
					return nil, ErrUnsupportedPipeline
				}
				var want pipeline.TensorSpec
				found := false
				for _, pattern := range st.Outputs {
					if pattern.Name == planned.SinkOutput {
						want = pattern
						found = true
						break
					}
				}
				if !found {
					return nil, ErrUnsupportedPipeline
				}
				tokens, derr := sampler.decode(final.Tensor, final.Data, want)
				if derr != nil {
					return nil, derr
				}
				stepTokens = tokens
			}
		}
		if len(stepTokens) == 0 {
			return nil, ErrUnsupportedPipeline
		}
		if decodeSteps > 1 {
			resp.StepOutputs = append(resp.StepOutputs, append([]uint64(nil), stepTokens...))
		}
		prevTokens = append([]uint64(nil), stepTokens...)
		wipeStageState(persistentState)
		persistentState = nextState
	}
	resp.OutputTokens = append([]uint64(nil), prevTokens...)
	return resp, nil
}

func stateInputTensor(pattern pipeline.TensorSpec, actual sharedproto.TensorSpec) (sharedproto.TensorSpec, error) {
	if actual.DType != pattern.DType || len(actual.Shape) != len(pattern.Shape) {
		return sharedproto.TensorSpec{}, ErrUnsupportedPipeline
	}
	shape := make([]uint64, len(pattern.Shape))
	for i, dim := range pattern.Shape {
		if dim.Sequence || dim.Fixed == 0 || actual.Shape[i] != dim.Fixed {
			return sharedproto.TensorSpec{}, ErrUnsupportedPipeline
		}
		shape[i] = actual.Shape[i]
	}
	spec := sharedproto.TensorSpec{Name: pattern.Name, DType: pattern.DType, Shape: shape}
	if _, err := sharedproto.ValidateTensorSpec(spec); err != nil {
		return sharedproto.TensorSpec{}, ErrUnsupportedPipeline
	}
	return spec, nil
}

func zeroStateTensor(pattern pipeline.TensorSpec) (sharedproto.StageTensor, error) {
	if len(pattern.Shape) == 0 {
		return sharedproto.StageTensor{}, ErrUnsupportedPipeline
	}
	shape := make([]uint64, len(pattern.Shape))
	elems := uint64(1)
	for i, dim := range pattern.Shape {
		if dim.Sequence || dim.Fixed == 0 {
			return sharedproto.StageTensor{}, ErrUnsupportedPipeline
		}
		shape[i] = dim.Fixed
		if elems > (uint64(1)<<40)/dim.Fixed {
			return sharedproto.StageTensor{}, ErrUnsupportedPipeline
		}
		elems *= dim.Fixed
	}
	esize, ok := pipelineDTypeSize(pattern.DType)
	if !ok || esize == 0 || elems > sharedproto.MaxStageTensorBytes/esize {
		return sharedproto.StageTensor{}, ErrUnsupportedPipeline
	}
	spec := sharedproto.TensorSpec{Name: pattern.Name, DType: pattern.DType, Shape: shape}
	if _, err := sharedproto.ValidateTensorSpec(spec); err != nil {
		return sharedproto.StageTensor{}, ErrUnsupportedPipeline
	}
	data := make([]byte, elems*esize)
	if err := sharedproto.ValidateStageTensorData(spec, data); err != nil {
		return sharedproto.StageTensor{}, ErrUnsupportedPipeline
	}
	return sharedproto.StageTensor{Tensor: spec, Data: data}, nil
}

func wipeStageState(state map[string]map[string]sharedproto.StageTensor) {
	for _, byKey := range state {
		for key, tensor := range byKey {
			for i := range tensor.Data {
				tensor.Data[i] = 0
			}
			byKey[key] = tensor
		}
	}
}

func stageCheckpointRef(phase, stageID string, tensors []sharedproto.StageTensor) string {
	h := sha256.New()
	_, _ = h.Write([]byte("quiltmesh/stage-checkpoint/v0\x00"))
	_, _ = h.Write([]byte(phase))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(stageID))
	_, _ = h.Write([]byte{0})
	ordered := append([]sharedproto.StageTensor(nil), tensors...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Tensor.Name < ordered[j].Tensor.Name })
	var buf [8]byte
	putU64 := func(v uint64) {
		binary.BigEndian.PutUint64(buf[:], v)
		_, _ = h.Write(buf[:])
	}
	for _, t := range ordered {
		putU64(uint64(len(t.Tensor.Name)))
		_, _ = h.Write([]byte(t.Tensor.Name))
		putU64(uint64(len(t.Tensor.DType)))
		_, _ = h.Write([]byte(t.Tensor.DType))
		putU64(uint64(len(t.Tensor.Shape)))
		for _, d := range t.Tensor.Shape {
			putU64(d)
		}
		putU64(uint64(len(t.Data)))
		sum := sha256.Sum256(t.Data)
		_, _ = h.Write(sum[:])
	}
	return "ckpt:" + hex.EncodeToString(h.Sum(nil))
}

func (s *Service) selectRetryStageRoute(req PipelineRequest, routes []warmroute.RouteEntry, stageID string,
	mem uint64, ctxLen uint32, exclude map[string]bool, now time.Time) (warmroute.RouteEntry, error) {
	candidates := make([]warmroute.RouteEntry, 0, len(routes))
	for _, r := range routes {
		if r.Stage != stageID || exclude[r.DonorID] {
			continue
		}
		if s.Denied != nil && s.Denied(r.DonorID) {
			continue
		}
		if s.RelayAllowed != nil && !s.RelayAllowed(r.RelayURL, now) {
			continue
		}
		candidates = append(candidates, r)
	}
	if len(candidates) == 0 {
		return warmroute.RouteEntry{}, ErrNoRoute
	}
	plan, err := warmroute.Build(warmroute.PlanRequest{
		Manifest: req.Manifest, Mode: warmroute.ModeWhole,
		Stages:           []warmroute.StageRequirement{{ID: stageID, MemoryBytes: mem, ContextLen: ctxLen, Batch: 1}},
		MinBandwidthMbps: req.MinBandwidthMbps, MaxRTTMs: req.MaxRTTMs,
	}, candidates, now)
	if err != nil || len(plan.Routes) != 1 || plan.Routes[0].Entry.Direct {
		return warmroute.RouteEntry{}, ErrNoRoute
	}
	return plan.Routes[0].Entry, nil
}
