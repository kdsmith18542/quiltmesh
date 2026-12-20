// Package pipeline implements stage/expert pipeline descriptor and DAG
// validation primitives from 09-shared-inference-routing.md §2.2/§9: ONNX
// op-allowlist checks (no control-flow/custom ops), fixed tensor specs,
// compression allowlist, acyclic stage edges with tensor compatibility,
// MoE expert-slice coverage metadata and per-stage file-size footprints.
// The actual ONNX executor is not implemented here.
package pipeline

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/canonical"
)

const (
	SchemaVersion      = 0
	VariantFormat      = "onnx"
	MaxStages          = 64
	MaxEdges           = 256
	MaxTensors         = 64
	MaxOps             = 128
	MaxContribOps      = 64
	MaxDescriptorBytes = 256 << 10
	// MaxDecodeSteps bounds requester-driven decode steps for stateful
	// pipeline requests.
	MaxDecodeSteps = 8
	// MaxStageStateBytes bounds the sum of fixed-shape explicit state tensors
	// (hidden/KV) declared by one stage, leaving protocol headroom for data
	// tensors.
	MaxStageStateBytes = 32 << 20
)

var (
	ErrInvalidDescriptor = errors.New("pipeline: invalid descriptor")
	ErrInvalidTensor     = errors.New("pipeline: invalid tensor spec")
	ErrDisallowedOp      = errors.New("pipeline: op is not allowlisted")
	ErrInvalidDAG        = errors.New("pipeline: invalid stage DAG")
	ErrTensorMismatch    = errors.New("pipeline: edge tensor mismatch")
	ErrInvalidExpert     = errors.New("pipeline: invalid expert slicing")
	ErrCompression       = errors.New("pipeline: unsupported compression")
	ErrMissingFile       = errors.New("pipeline: referenced file missing")
	ErrInvalidState      = errors.New("pipeline: invalid state tensor binding")
)

var (
	stageRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	fileRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	opRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	tensorRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,127}$`)
	stateRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

const (
	StateKindHidden = "hidden"
	StateKindKV     = "kv"
)

var dtypeBytes = map[string]uint64{
	"f32": 4, "f16": 2, "bf16": 2, "i8": 1, "u8": 1,
	"i16": 2, "u16": 2, "i32": 4, "u32": 4, "i64": 8, "u64": 8,
	"q8_0": 1, "q4_0": 1,
}

// StandardOps is the data-only ai.onnx op allowlist. Control-flow, sequence,
// I/O and custom ops are intentionally absent and always rejected.
var StandardOps = map[string]bool{
	"Abs": true, "Add": true, "ArgMax": true, "AveragePool": true, "BatchNormalization": true,
	"Cast": true, "Clip": true, "Concat": true, "Constant": true, "Conv": true,
	"Einsum": true, "Elu": true, "Erf": true, "Exp": true, "Expand": true,
	"Flatten": true, "Gather": true, "Gelu": true, "HardSigmoid": true, "LayerNormalization": true,
	"LeakyRelu": true, "Log": true, "MatMul": true, "Max": true, "MaxPool": true,
	"Mean": true, "Min": true, "Mul": true, "Neg": true, "Pad": true,
	"Pow": true, "Range": true, "Reciprocal": true, "ReduceMean": true, "ReduceSum": true,
	"Relu": true, "Reshape": true, "RMSNormalization": true, "RotaryEmbedding": true, "ScatterND": true,
	"Shape": true, "Sigmoid": true, "Silu": true, "Slice": true, "Softmax": true,
	"Split": true, "Sqrt": true, "Squeeze": true, "Sub": true, "Sum": true,
	"Tanh": true, "Tile": true, "Transpose": true, "Unsqueeze": true, "Where": true,
	"Gemm": true, "InstanceNormalization": true, "GroupNormalization": true, "Dropout": true,
}

var forbiddenOps = map[string]bool{
	"If": true, "Loop": true, "Scan": true, "Call": true, "SequenceEmpty": true,
	"SequenceConstruct": true, "SequenceAt": true, "SequenceInsert": true, "SequenceErase": true,
	"SequenceLength": true, "SplitToSequence": true, "ConcatFromSequence": true,
	"Placeholder": true, "PythonOp": true,
}

type ShapeDim struct {
	Fixed    uint64 `json:"fixed,omitempty"`
	Sequence bool   `json:"sequence,omitempty"`
}

type TensorSpec struct {
	Name     string     `json:"name"`
	DType    string     `json:"dtype"`
	Shape    []ShapeDim `json:"shape"`
	Optional bool       `json:"optional,omitempty"`
}

type Stage struct {
	ID          string       `json:"id"`
	Order       uint32       `json:"order"`
	GraphFile   string       `json:"graph_file"`
	WeightFiles []string     `json:"weight_files,omitempty"`
	Inputs      []TensorSpec `json:"inputs"`
	Outputs     []TensorSpec `json:"outputs"`
	Ops         []string     `json:"ops"`
	Compression string       `json:"compression,omitempty"`
	MaxBatch    uint32       `json:"max_batch"`
	ContextMax  uint32       `json:"context_max"`
	// States declares explicit fixed-shape hidden/KV state tensor pairs that
	// the requester carries across decode steps by mapping each output tensor
	// back into the same binding's input on the next step. State tensors are
	// not DAG edge-wired and are zero-initialized for step 1.
	States []StateBinding `json:"states,omitempty"`
}

// StateBinding pairs one explicit stage state input with the state output
// that replaces it on the next decode step. Kind is "hidden" or "kv".
type StateBinding struct {
	Key    string `json:"key"`
	Kind   string `json:"kind"`
	Input  string `json:"input"`
	Output string `json:"output"`
}

type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type ExpertSlice struct {
	StageID    string `json:"stage_id"`
	ExpertFrom uint32 `json:"expert_from"`
	ExpertTo   uint32 `json:"expert_to"`
}

type ExpertGroup struct {
	Layer        string        `json:"layer"`
	RouterStage  string        `json:"router_stage"`
	CombineStage string        `json:"combine_stage"`
	ExpertCount  uint32        `json:"expert_count"`
	GroupSize    uint32        `json:"group_size"`
	Slices       []ExpertSlice `json:"slices"`
	// RoutingTensor optionally names the router-stage output integer tensor
	// carrying selected expert IDs. When empty, a unique integer router output
	// is inferred at requester runtime.
	RoutingTensor string `json:"routing_tensor,omitempty"`
	// TopK is the number of expert IDs per token in RoutingTensor (default 1).
	TopK uint32 `json:"top_k,omitempty"`
}

// IsIntegerDType reports whether dtype is an integer stage tensor dtype.
func IsIntegerDType(dtype string) bool {
	switch dtype {
	case "i8", "u8", "i16", "u16", "i32", "u32", "i64", "u64":
		return true
	default:
		return false
	}
}

type Descriptor struct {
	Schema             int      `json:"schema"`
	VariantFormat      string   `json:"variant_format"`
	Stages             []Stage  `json:"stages"`
	Edges              []Edge   `json:"edges"`
	AllowedCompression []string `json:"allowed_compression"`
	// AllowedContribOps is the descriptor-bound (thus signed-manifest-bound)
	// allowlist of ONNX Runtime contrib ops as "domain:OpType". Standard and
	// forbidden ops may never be listed here.
	AllowedContribOps []string      `json:"allowed_contrib_ops,omitempty"`
	Experts           []ExpertGroup `json:"experts,omitempty"`
}

type ValidateOptions struct {
	// AllowedFiles maps manifest file path -> byte size; required files must
	// exist and stage footprints are checked against these sizes.
	AllowedFiles map[string]uint64
	// AllowedContribOps is the explicit signed contrib-op allowlist.
	AllowedContribOps []string
}

var allowedCompressions = map[string]bool{"none": true, "zstd": true, "lz4": true}

// ValidateTensor validates one descriptor tensor spec (bounds/dtype/shape).
func ValidateTensor(t TensorSpec) error {
	_, err := validateTensor(t)
	return err
}

func validateTensor(t TensorSpec) (uint64, error) {
	if !tensorRE.MatchString(t.Name) {
		return 0, ErrInvalidTensor
	}
	esize, ok := dtypeBytes[t.DType]
	if !ok {
		return 0, ErrInvalidTensor
	}
	if len(t.Shape) == 0 || len(t.Shape) > 8 {
		return 0, ErrInvalidTensor
	}
	elems := uint64(1)
	seqSeen := false
	for _, d := range t.Shape {
		if d.Sequence {
			if seqSeen {
				return 0, ErrInvalidTensor
			}
			seqSeen = true
			continue
		}
		if d.Fixed == 0 || d.Fixed > (1<<31) {
			return 0, ErrInvalidTensor
		}
		if elems > (uint64(1)<<40)/d.Fixed {
			return 0, ErrInvalidTensor
		}
		elems *= d.Fixed
	}
	if seqSeen {
		// Sequence axis dynamic; footprint cannot be bounded here.
		return 0, nil
	}
	if elems > (uint64(1)<<40)/esize {
		return 0, ErrInvalidTensor
	}
	return elems * esize, nil
}

func tensorsCompatible(a, b TensorSpec) bool {
	if a.DType != b.DType || len(a.Shape) != len(b.Shape) {
		return false
	}
	for i := range a.Shape {
		if a.Shape[i] != b.Shape[i] {
			return false
		}
	}
	return true
}

func validFileName(name string) bool {
	if !fileRE.MatchString(name) || strings.Contains(name, "..") {
		return false
	}
	return true
}

func fixedShape(shape []ShapeDim) bool {
	for _, d := range shape {
		if d.Sequence || d.Fixed == 0 {
			return false
		}
	}
	return len(shape) > 0
}

// ValidateStageStates validates one stage's explicit fixed-shape hidden/KV
// state bindings against its declared inputs/outputs.
func ValidateStageStates(st *Stage) error {
	if len(st.States) == 0 {
		return nil
	}
	if len(st.States) > MaxTensors {
		return ErrInvalidState
	}
	inputs := make(map[string]TensorSpec, len(st.Inputs))
	for _, t := range st.Inputs {
		inputs[t.Name] = t
	}
	outputs := make(map[string]TensorSpec, len(st.Outputs))
	for _, t := range st.Outputs {
		outputs[t.Name] = t
	}
	seenKeys := map[string]bool{}
	usedInputs := map[string]bool{}
	usedOutputs := map[string]bool{}
	totalBytes := uint64(0)
	for _, b := range st.States {
		if !stateRE.MatchString(b.Key) || strings.Contains(b.Key, "..") || seenKeys[b.Key] {
			return ErrInvalidState
		}
		if b.Kind != StateKindHidden && b.Kind != StateKindKV {
			return ErrInvalidState
		}
		in, okIn := inputs[b.Input]
		out, okOut := outputs[b.Output]
		if !okIn || !okOut || usedInputs[b.Input] || usedOutputs[b.Output] || !tensorsCompatible(in, out) {
			return ErrInvalidState
		}
		if !fixedShape(in.Shape) || !fixedShape(out.Shape) {
			return ErrInvalidState
		}
		bytes, err := validateTensor(in)
		if err != nil || bytes == 0 || bytes > MaxStageStateBytes || totalBytes > MaxStageStateBytes-bytes {
			return ErrInvalidState
		}
		totalBytes += bytes
		seenKeys[b.Key] = true
		usedInputs[b.Input] = true
		usedOutputs[b.Output] = true
	}
	return nil
}

// Validate checks descriptor structure, op allowlist, file presence, DAG
// acyclicity and edge tensor compatibility, compression allowlist and MoE
// expert coverage.
func Validate(d *Descriptor, opts ValidateOptions) error {
	if d == nil || d.Schema != SchemaVersion || d.VariantFormat != VariantFormat {
		return ErrInvalidDescriptor
	}
	if len(d.Stages) == 0 || len(d.Stages) > MaxStages || len(d.Edges) > MaxEdges {
		return ErrInvalidDescriptor
	}
	comp := map[string]bool{"none": true}
	for _, c := range d.AllowedCompression {
		if !allowedCompressions[c] || comp[c] && c != "none" {
			return ErrCompression
		}
		comp[c] = true
	}
	contrib := map[string]bool{}
	addContrib := func(ops []string) error {
		if len(ops) > MaxContribOps {
			return ErrDisallowedOp
		}
		for _, op := range ops {
			domain, name, hasColon := strings.Cut(op, ":")
			if !hasColon || domain == "" || domain == "ai.onnx" || name == "" || strings.Count(op, ":") != 1 ||
				!opRE.MatchString(op) || StandardOps[op] || StandardOps[name] || forbiddenOps[op] || forbiddenOps[name] || contrib[op] {
				return ErrDisallowedOp
			}
			contrib[op] = true
		}
		return nil
	}
	if err := addContrib(d.AllowedContribOps); err != nil {
		return err
	}
	if err := addContrib(opts.AllowedContribOps); err != nil {
		return err
	}
	byStage := map[string]*Stage{}
	for i := range d.Stages {
		st := &d.Stages[i]
		if !stageRE.MatchString(st.ID) || byStage[st.ID] != nil {
			return ErrInvalidDescriptor
		}
		byStage[st.ID] = st
		if !validFileName(st.GraphFile) || st.MaxBatch == 0 || st.ContextMax == 0 {
			return ErrInvalidDescriptor
		}
		if opts.AllowedFiles != nil {
			if _, ok := opts.AllowedFiles[st.GraphFile]; !ok {
				return ErrMissingFile
			}
		}
		seenWeights := map[string]bool{}
		for _, wf := range st.WeightFiles {
			if !validFileName(wf) || seenWeights[wf] {
				return ErrInvalidDescriptor
			}
			seenWeights[wf] = true
			if opts.AllowedFiles != nil {
				if _, ok := opts.AllowedFiles[wf]; !ok {
					return ErrMissingFile
				}
			}
		}
		if st.Compression != "" && !comp[st.Compression] {
			return ErrCompression
		}
		if len(st.Ops) == 0 || len(st.Ops) > MaxOps {
			return ErrDisallowedOp
		}
		seenOps := map[string]bool{}
		for _, op := range st.Ops {
			if !opRE.MatchString(op) || seenOps[op] || forbiddenOps[op] {
				return ErrDisallowedOp
			}
			seenOps[op] = true
			if !StandardOps[op] && !contrib[op] {
				return ErrDisallowedOp
			}
		}
		if len(st.Inputs) == 0 || len(st.Outputs) == 0 || len(st.Inputs) > MaxTensors || len(st.Outputs) > MaxTensors {
			return ErrInvalidTensor
		}
		seenT := map[string]bool{}
		for _, t := range append(append([]TensorSpec(nil), st.Inputs...), st.Outputs...) {
			if _, err := validateTensor(t); err != nil {
				return err
			}
			if seenT[t.Name] {
				return ErrInvalidTensor
			}
			seenT[t.Name] = true
		}
		if err := ValidateStageStates(st); err != nil {
			return err
		}
	}
	// Edges: unique, no self-loops, endpoints exist; tensor compatibility.
	// State-bound tensor names are excluded: state flows across decode steps
	// via a stage's own binding, not along DAG edges.
	stateInputs := make(map[string]map[string]bool, len(d.Stages))
	stateOutputs := make(map[string]map[string]bool, len(d.Stages))
	for _, st := range d.Stages {
		inSet := map[string]bool{}
		outSet := map[string]bool{}
		for _, b := range st.States {
			inSet[b.Input] = true
			outSet[b.Output] = true
		}
		stateInputs[st.ID] = inSet
		stateOutputs[st.ID] = outSet
	}
	seenEdges := map[string]bool{}
	adj := map[string][]string{}
	indeg := map[string]int{}
	for _, st := range d.Stages {
		indeg[st.ID] = 0
	}
	for _, e := range d.Edges {
		if e.From == e.To {
			return ErrInvalidDAG
		}
		from, ok1 := byStage[e.From]
		to, ok2 := byStage[e.To]
		if !ok1 || !ok2 {
			return ErrInvalidDAG
		}
		key := e.From + "\x00" + e.To
		if seenEdges[key] {
			return ErrInvalidDAG
		}
		seenEdges[key] = true
		// At least one output tensor of From must feed a matching input of To.
		matched := false
		for _, out := range from.Outputs {
			if stateOutputs[e.From][out.Name] {
				continue
			}
			for _, in := range to.Inputs {
				if stateInputs[e.To][in.Name] {
					continue
				}
				if out.Name == in.Name {
					if !tensorsCompatible(out, in) {
						return ErrTensorMismatch
					}
					matched = true
				}
			}
		}
		if !matched {
			return ErrTensorMismatch
		}
		adj[e.From] = append(adj[e.From], e.To)
		indeg[e.To]++
	}
	// Kahn topological sort catches cycles.
	queue := make([]string, 0, len(d.Stages))
	for _, st := range d.Stages {
		if indeg[st.ID] == 0 {
			queue = append(queue, st.ID)
		}
	}
	visited := 0
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		visited++
		for _, next := range adj[id] {
			indeg[next]--
			if indeg[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if visited != len(d.Stages) {
		return ErrInvalidDAG
	}
	// MoE expert slicing validation: exact coverage 0..ExpertCount, valid
	// router/combine stages distinct, slices reference existing stages.
	for _, eg := range d.Experts {
		if !stageRE.MatchString(eg.Layer) || eg.ExpertCount == 0 || eg.ExpertCount > 1<<20 ||
			eg.GroupSize == 0 || eg.GroupSize > eg.ExpertCount || eg.TopK > eg.ExpertCount {
			return ErrInvalidExpert
		}
		if byStage[eg.RouterStage] == nil || byStage[eg.CombineStage] == nil || eg.RouterStage == eg.CombineStage {
			return ErrInvalidExpert
		}
		if eg.RoutingTensor != "" {
			var rt *TensorSpec
			for i := range byStage[eg.RouterStage].Outputs {
				if byStage[eg.RouterStage].Outputs[i].Name == eg.RoutingTensor {
					rt = &byStage[eg.RouterStage].Outputs[i]
					break
				}
			}
			if rt == nil || !IsIntegerDType(rt.DType) {
				return ErrInvalidExpert
			}
		}
		if len(eg.Slices) == 0 {
			return ErrInvalidExpert
		}
		covered := uint32(0)
		sliceStages := map[string]bool{}
		for _, sl := range eg.Slices {
			if byStage[sl.StageID] == nil || sliceStages[sl.StageID] || sl.ExpertTo <= sl.ExpertFrom ||
				sl.ExpertTo > eg.ExpertCount || sl.ExpertFrom != covered || sl.StageID == eg.RouterStage || sl.StageID == eg.CombineStage {
				return ErrInvalidExpert
			}
			sliceStages[sl.StageID] = true
			covered = sl.ExpertTo
		}
		if covered != eg.ExpertCount {
			return ErrInvalidExpert
		}
	}
	return nil
}

// StageFootprints returns metadata file bytes referenced by each stage.
func StageFootprints(d *Descriptor, fileSizes map[string]uint64) (map[string]uint64, error) {
	if d == nil {
		return nil, ErrInvalidDescriptor
	}
	out := make(map[string]uint64, len(d.Stages))
	for _, st := range d.Stages {
		var total uint64
		for _, name := range append([]string{st.GraphFile}, st.WeightFiles...) {
			size, ok := fileSizes[name]
			if !ok {
				return nil, ErrMissingFile
			}
			if size > ^uint64(0)-total {
				return nil, ErrInvalidDescriptor
			}
			total += size
		}
		out[st.ID] = total
	}
	return out, nil
}

// Digest returns sha256:<hex> over canonical JSON of the descriptor.
func Digest(d *Descriptor) (string, error) {
	if d == nil {
		return "", ErrInvalidDescriptor
	}
	raw, err := canonical.JSON(d)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Decode strict-decodes descriptor JSON with unknown-field/trailing/size
// rejection. Call Validate afterwards with file/op options.
func Decode(raw []byte) (*Descriptor, error) {
	if len(raw) == 0 || len(raw) > MaxDescriptorBytes {
		return nil, ErrInvalidDescriptor
	}
	var d Descriptor
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return nil, ErrInvalidDescriptor
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidDescriptor
	}
	return &d, nil
}

// SortedStageIDs returns stage ids in topological-friendly order field order.
func SortedStageIDs(d *Descriptor) []string {
	if d == nil {
		return nil
	}
	out := make([]string, len(d.Stages))
	for i, st := range d.Stages {
		out[i] = st.ID
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
