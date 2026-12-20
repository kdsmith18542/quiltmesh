// Package onnx implements a strict, bounded structural validator for ONNX
// model files used by pipeline stage executors. It never executes graphs; it
// rejects control-flow/subgraph attributes, functions/training info, sparse
// tensors, non-allowlisted ops, oversized embedded tensors and external-data
// references outside the signed manifest's stage weight files before ONNX
// Runtime is allowed to load the graph.
package onnx

import (
	"bytes"
	"encoding/binary"
	"math"
	"errors"
	"regexp"
	"sort"
	"strings"
)

const (
	// MaxGraphBytes bounds one stage graph file. External-data weight files
	// are verified separately and are not part of the graph file.
	MaxGraphBytes = 32 << 20

	MaxNodes                = 16384
	MaxTensorProtos         = 16384
	MaxValueInfos           = 8192
	MaxAttributesPerNode    = 256
	MaxEmbeddedTensorBytes  = 1 << 20
	MaxEmbeddedGraphBytes   = 4 << 20
	MaxRank                 = 8
	MaxOpsetVersion         = 64
	MaxNodeNameBytes        = 256
	MaxOpNameBytes          = 128
	MaxDimParamBytes        = 128
	MaxExternalDataValueLen = 256
)

var (
	ErrInvalidGraph      = errors.New("onnx: invalid graph encoding")
	ErrDisallowedOp      = errors.New("onnx: op is not allowlisted")
	ErrDisallowedNode    = errors.New("onnx: node contains disallowed subgraph or attribute")
	ErrExternalWeight    = errors.New("onnx: external data reference is not an allowed stage weight file")
	ErrUnsupportedTensor = errors.New("onnx: unsupported tensor type or shape")
	ErrEmbeddedWeights   = errors.New("onnx: embedded tensor data exceeds stage graph policy")
	ErrGraphTooLarge     = errors.New("onnx: graph file exceeds size limit")
)

var (
	opNameRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	domainRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	weightRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	digitRE     = regexp.MustCompile(`^[0-9]{1,20}$`)
	checksumRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,127}$`)
	dtypeByName = map[uint64]string{
		1: "f32", 2: "u8", 3: "i8", 4: "u16", 5: "i16", 6: "i32",
		7: "i64", 10: "f16", 12: "u32", 13: "u64", 16: "bf16",
	}
)

// forbiddenOps are rejected even if an allowlist erroneously includes them.
// These are control-flow, sequence, custom/function or non-data ops.
var forbiddenOps = map[string]bool{
	"If": true, "Loop": true, "Scan": true, "Call": true,
	"SequenceEmpty": true, "SequenceConstruct": true, "SequenceAt": true,
	"SequenceInsert": true, "SequenceErase": true, "SequenceLength": true,
	"SplitToSequence": true, "ConcatFromSequence": true,
	"Placeholder": true, "PythonOp": true, "Custom": true,
	"StringNormalizer": true, "RegexFullMatch": true,
}

// Dim is one tensor dimension from a graph input/output declaration.
type Dim struct {
	Fixed   uint64
	Dynamic bool
	Param   string
}

// TensorType describes a graph input or output tensor.
type TensorType struct {
	Name  string
	DType string
	Shape []Dim
}

// ModelInfo is the validated metadata relevant to stage binding.
type ModelInfo struct {
	IRVersion       uint64
	Ops             []string
	Opsets          map[string]uint64
	Inputs          []TensorType
	Outputs         []TensorType
	ExternalWeights []string
	Nodes           int
	Initializers    int
}

// ValidateOptions constrains one stage graph against its signed manifest stage.
type ValidateOptions struct {
	// AllowedOps lists standard op names (for the default/ai.onnx domain) or
	// contrib ops as "domain:OpType".
	AllowedOps []string
	// AllowedWeightFiles lists the stage's signed external-data weight files.
	AllowedWeightFiles []string
}

type reader struct {
	b []byte
	i int
}

func (r *reader) done() bool { return r.i >= len(r.b) }

func (r *reader) varint() (uint64, error) {
	var v uint64
	for shift := uint(0); shift < 64; shift += 7 {
		if r.i >= len(r.b) {
			return 0, ErrInvalidGraph
		}
		c := r.b[r.i]
		r.i++
		if shift == 63 && c > 1 {
			return 0, ErrInvalidGraph
		}
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v, nil
		}
	}
	return 0, ErrInvalidGraph
}

func (r *reader) fixed(n int) ([]byte, error) {
	if n < 0 || r.i+n > len(r.b) || r.i+n < r.i {
		return nil, ErrInvalidGraph
	}
	out := r.b[r.i : r.i+n]
	r.i += n
	return out, nil
}

func (r *reader) bytes() ([]byte, error) {
	n, err := r.varint()
	if err != nil || n > uint64(len(r.b)-r.i) {
		return nil, ErrInvalidGraph
	}
	out := r.b[r.i : r.i+int(n)]
	r.i += int(n)
	return out, nil
}

func (r *reader) field() (int, int, error) {
	tag, err := r.varint()
	if err != nil {
		return 0, 0, err
	}
	num := tag >> 3
	wire := int(tag & 7)
	if num == 0 || num > (1<<29)-1 {
		return 0, 0, ErrInvalidGraph
	}
	if wire != 0 && wire != 1 && wire != 2 && wire != 5 {
		return 0, 0, ErrInvalidGraph
	}
	return int(num), wire, nil
}

func (r *reader) skip(wire int) error {
	switch wire {
	case 0:
		_, err := r.varint()
		return err
	case 1:
		_, err := r.fixed(8)
		return err
	case 5:
		_, err := r.fixed(4)
		return err
	case 2:
		_, err := r.bytes()
		return err
	default:
		return ErrInvalidGraph
	}
}

func expectWire(want, got int) error {
	if want != got {
		return ErrInvalidGraph
	}
	return nil
}

func parseSafeString(b []byte, max int) (string, error) {
	if len(b) > max || bytes.IndexByte(b, 0) >= 0 {
		return "", ErrInvalidGraph
	}
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return "", ErrInvalidGraph
		}
	}
	return string(b), nil
}

func normalizeOp(domain, op string) (string, error) {
	if !opNameRE.MatchString(op) {
		return "", ErrInvalidGraph
	}
	if domain == "" || domain == "ai.onnx" {
		return op, nil
	}
	if !domainRE.MatchString(domain) {
		return "", ErrInvalidGraph
	}
	return domain + ":" + op, nil
}

type modelParser struct {
	allowedOps     map[string]bool
	allowedWeights map[string]bool
	weightRefs     map[string]bool
	usedOps        map[string]bool
	opsetDomains   map[string]bool
	embeddedTotal  uint64
	nodes          int
	initializers   int
	valueInfos     int
	tensors        int
}

func newModelParser(opts ValidateOptions) (*modelParser, error) {
	allowed := make(map[string]bool, len(opts.AllowedOps))
	for _, raw := range opts.AllowedOps {
		op := strings.TrimSpace(raw)
		if op == "" || len(op) > MaxOpNameBytes {
			return nil, ErrDisallowedOp
		}
		var domain, name string
		if i := strings.IndexByte(op, ':'); i >= 0 {
			domain, name = op[:i], op[i+1:]
		} else {
			name = op
		}
		norm, err := normalizeOp(domain, name)
		if err != nil || forbiddenOps[name] || allowed[norm] {
			return nil, ErrDisallowedOp
		}
		allowed[norm] = true
	}
	if len(allowed) == 0 || len(opts.AllowedWeightFiles) > 256 {
		return nil, ErrDisallowedOp
	}
	weights := make(map[string]bool, len(opts.AllowedWeightFiles))
	for _, name := range opts.AllowedWeightFiles {
		if !weightRE.MatchString(name) || strings.Contains(name, "..") || weights[name] {
			return nil, ErrExternalWeight
		}
		weights[name] = true
	}
	return &modelParser{
		allowedOps: allowed, allowedWeights: weights,
		weightRefs: map[string]bool{}, usedOps: map[string]bool{}, opsetDomains: map[string]bool{},
	}, nil
}

// ValidateModel validates raw ModelProto bytes and returns graph metadata.
func ValidateModel(raw []byte, opts ValidateOptions) (*ModelInfo, error) {
	if len(raw) == 0 || len(raw) > MaxGraphBytes {
		if len(raw) > MaxGraphBytes {
			return nil, ErrGraphTooLarge
		}
		return nil, ErrInvalidGraph
	}
	p, err := newModelParser(opts)
	if err != nil {
		return nil, err
	}
	r := reader{b: raw}
	var irVersion uint64
	var graph []byte
	opsets := map[string]uint64{}
	haveIR, haveGraph := false, false
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return nil, err
		}
		switch num {
		case 1: // ir_version
			if err := expectWire(0, wire); err != nil || haveIR {
				return nil, ErrInvalidGraph
			}
			v, err := r.varint()
			if err != nil || v == 0 || v > 12 {
				return nil, ErrInvalidGraph
			}
			irVersion, haveIR = v, true
		case 2, 3, 4, 6: // producer_name/version, domain, doc_string
			if err := expectWire(2, wire); err != nil {
				return nil, err
			}
			if _, err := r.bytes(); err != nil {
				return nil, err
			}
		case 5: // model_version
			if err := expectWire(0, wire); err != nil {
				return nil, err
			}
			if _, err := r.varint(); err != nil {
				return nil, err
			}
		case 7: // graph
			if err := expectWire(2, wire); err != nil || haveGraph {
				return nil, ErrInvalidGraph
			}
			graph, err = r.bytes()
			if err != nil || len(graph) == 0 {
				return nil, ErrInvalidGraph
			}
			haveGraph = true
		case 8: // opset_import
			if err := expectWire(2, wire); err != nil {
				return nil, err
			}
			rawOpset, err := r.bytes()
			if err != nil {
				return nil, err
			}
			domain, version, err := parseOpset(rawOpset)
			if err != nil {
				return nil, err
			}
			if _, dup := opsets[domain]; dup || len(opsets) >= 16 {
				return nil, ErrInvalidGraph
			}
			opsets[domain] = version
			if domain == "" || domain == "ai.onnx" {
				p.opsetDomains["ai.onnx"] = true
			} else {
				p.opsetDomains[domain] = true
			}
		case 14: // metadata_props
			if err := expectWire(2, wire); err != nil {
				return nil, err
			}
			rawEntry, err := r.bytes()
			if err != nil {
				return nil, err
			}
			if err := parseStringStringEntry(rawEntry); err != nil {
				return nil, err
			}
		case 20, 25: // training_info, functions
			return nil, ErrDisallowedNode
		default:
			return nil, ErrInvalidGraph
		}
	}
	if !haveIR || !haveGraph || !p.opsetDomains["ai.onnx"] {
		return nil, ErrInvalidGraph
	}
	inputs, outputs, err := p.parseGraph(graph)
	if err != nil {
		return nil, err
	}
	if p.nodes == 0 || p.nodes > MaxNodes {
		return nil, ErrInvalidGraph
	}
	// Every allowed op should be referenced and nothing else may appear. This
	// binds the actual graph to the signed stage descriptor.
	ops := make([]string, 0, len(p.usedOps))
	for op := range p.usedOps {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	if len(ops) != len(p.allowedOps) {
		return nil, ErrDisallowedOp
	}
	for op := range p.usedOps {
		if !p.allowedOps[op] {
			return nil, ErrDisallowedOp
		}
	}
	weights := make([]string, 0, len(p.weightRefs))
	for w := range p.weightRefs {
		weights = append(weights, w)
	}
	sort.Strings(weights)
	return &ModelInfo{
		IRVersion: irVersion, Ops: ops, Opsets: opsets,
		Inputs: inputs, Outputs: outputs, ExternalWeights: weights,
		Nodes: p.nodes, Initializers: p.initializers,
	}, nil
}

func parseOpset(raw []byte) (string, uint64, error) {
	r := reader{b: raw}
	domain := ""
	var version uint64
	haveVersion, haveDomain := false, false
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return "", 0, err
		}
		switch num {
		case 1:
			if err := expectWire(2, wire); err != nil || haveDomain {
				return "", 0, ErrInvalidGraph
			}
			b, err := r.bytes()
			if err != nil {
				return "", 0, err
			}
			if len(b) > MaxOpNameBytes {
				return "", 0, ErrInvalidGraph
			}
			domain, err = parseSafeString(b, MaxOpNameBytes)
			if err != nil {
				return "", 0, err
			}
			if domain != "" && !domainRE.MatchString(domain) {
				return "", 0, ErrInvalidGraph
			}
			haveDomain = true
		case 2:
			if err := expectWire(0, wire); err != nil || haveVersion {
				return "", 0, ErrInvalidGraph
			}
			v, err := r.varint()
			if err != nil || v == 0 || v > MaxOpsetVersion {
				return "", 0, ErrInvalidGraph
			}
			version, haveVersion = v, true
		default:
			return "", 0, ErrInvalidGraph
		}
	}
	if !haveVersion {
		return "", 0, ErrInvalidGraph
	}
	_ = haveDomain
	return domain, version, nil
}

func parseStringStringEntry(raw []byte) error {
	r := reader{b: raw}
	var haveKey, haveVal bool
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return err
		}
		if num != 1 && num != 2 {
			return ErrInvalidGraph
		}
		if err := expectWire(2, wire); err != nil {
			return err
		}
		b, err := r.bytes()
		if err != nil {
			return err
		}
		if len(b) > MaxExternalDataValueLen {
			return ErrInvalidGraph
		}
		if _, err := parseSafeString(b, MaxExternalDataValueLen); err != nil {
			return err
		}
		if num == 1 {
			if haveKey {
				return ErrInvalidGraph
			}
			haveKey = true
		} else {
			if haveVal {
				return ErrInvalidGraph
			}
			haveVal = true
		}
	}
	if !haveKey || !haveVal {
		return ErrInvalidGraph
	}
	return nil
}

func (p *modelParser) parseGraph(raw []byte) ([]TensorType, []TensorType, error) {
	r := reader{b: raw}
	var inputs, outputs []TensorType
	haveName := false
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return nil, nil, err
		}
		switch num {
		case 1: // node
			if err := expectWire(2, wire); err != nil {
				return nil, nil, err
			}
			b, err := r.bytes()
			if err != nil {
				return nil, nil, err
			}
			p.nodes++
			if p.nodes > MaxNodes {
				return nil, nil, ErrInvalidGraph
			}
			if err := p.parseNode(b); err != nil {
				return nil, nil, err
			}
		case 2: // name
			if err := expectWire(2, wire); err != nil || haveName {
				return nil, nil, ErrInvalidGraph
			}
			b, err := r.bytes()
			if err != nil || len(b) > MaxNodeNameBytes {
				return nil, nil, ErrInvalidGraph
			}
			if _, err := parseSafeString(b, MaxNodeNameBytes); err != nil {
				return nil, nil, err
			}
			haveName = true
		case 5: // initializer
			if err := expectWire(2, wire); err != nil {
				return nil, nil, err
			}
			b, err := r.bytes()
			if err != nil {
				return nil, nil, err
			}
			p.initializers++
			if p.initializers > MaxTensorProtos || p.tensors >= MaxTensorProtos {
				return nil, nil, ErrInvalidGraph
			}
			if _, err := p.parseTensor(b); err != nil {
				return nil, nil, err
			}
		case 10: // doc_string
			if err := expectWire(2, wire); err != nil {
				return nil, nil, err
			}
			if _, err := r.bytes(); err != nil {
				return nil, nil, err
			}
		case 11, 12, 13: // input, output, value_info
			if err := expectWire(2, wire); err != nil {
				return nil, nil, err
			}
			b, err := r.bytes()
			if err != nil {
				return nil, nil, err
			}
			p.valueInfos++
			if p.valueInfos > MaxValueInfos {
				return nil, nil, ErrInvalidGraph
			}
			tt, err := parseValueInfo(b)
			if err != nil {
				return nil, nil, err
			}
			if num == 11 {
				inputs = append(inputs, tt)
			} else if num == 12 {
				outputs = append(outputs, tt)
			}
		case 14: // quantization_annotation
			if err := expectWire(2, wire); err != nil {
				return nil, nil, err
			}
			if _, err := r.bytes(); err != nil {
				return nil, nil, err
			}
		case 15: // sparse_initializer
			return nil, nil, ErrUnsupportedTensor
		case 16: // metadata_props
			if err := expectWire(2, wire); err != nil {
				return nil, nil, err
			}
			b, err := r.bytes()
			if err != nil || parseStringStringEntry(b) != nil {
				return nil, nil, ErrInvalidGraph
			}
		default:
			return nil, nil, ErrInvalidGraph
		}
	}
	if len(inputs) == 0 || len(outputs) == 0 || len(inputs)+len(outputs) > MaxValueInfos {
		return nil, nil, ErrInvalidGraph
	}
	names := map[string]bool{}
	for _, t := range append(append([]TensorType(nil), inputs...), outputs...) {
		if t.Name == "" || names[t.Name] {
			return nil, nil, ErrInvalidGraph
		}
		names[t.Name] = true
	}
	return inputs, outputs, nil
}

func (p *modelParser) parseNode(raw []byte) error {
	r := reader{b: raw}
	op := ""
	domain := ""
	haveOp := false
	attrs := 0
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return err
		}
		switch num {
		case 1, 2: // input/output names
			if err := expectWire(2, wire); err != nil {
				return err
			}
			b, err := r.bytes()
			if err != nil || len(b) > MaxNodeNameBytes {
				return ErrInvalidGraph
			}
			if len(b) > 0 {
				if _, err := parseSafeString(b, MaxNodeNameBytes); err != nil {
					return err
				}
			}
		case 3, 6: // name, doc_string
			if err := expectWire(2, wire); err != nil {
				return err
			}
			b, err := r.bytes()
			if err != nil || len(b) > MaxNodeNameBytes {
				return ErrInvalidGraph
			}
			if _, err := parseSafeString(b, MaxNodeNameBytes); err != nil {
				return err
			}
		case 4: // op_type
			if err := expectWire(2, wire); err != nil || haveOp {
				return ErrInvalidGraph
			}
			b, err := r.bytes()
			if err != nil || len(b) == 0 || len(b) > MaxOpNameBytes {
				return ErrInvalidGraph
			}
			op, err = parseSafeString(b, MaxOpNameBytes)
			if err != nil {
				return err
			}
			haveOp = true
		case 5: // attribute
			if err := expectWire(2, wire); err != nil {
				return err
			}
			b, err := r.bytes()
			if err != nil {
				return err
			}
			attrs++
			if attrs > MaxAttributesPerNode {
				return ErrInvalidGraph
			}
			if err := p.parseAttribute(b); err != nil {
				return err
			}
		case 7: // domain
			if err := expectWire(2, wire); err != nil {
				return err
			}
			b, err := r.bytes()
			if err != nil || len(b) > MaxOpNameBytes {
				return ErrInvalidGraph
			}
			domain, err = parseSafeString(b, MaxOpNameBytes)
			if err != nil {
				return err
			}
		case 8: // overload
			if err := expectWire(2, wire); err != nil {
				return err
			}
			return ErrDisallowedNode
		case 9: // metadata_props
			if err := expectWire(2, wire); err != nil {
				return err
			}
			b, err := r.bytes()
			if err != nil || parseStringStringEntry(b) != nil {
				return ErrInvalidGraph
			}
		default:
			return ErrInvalidGraph
		}
	}
	if !haveOp || op == "" {
		return ErrInvalidGraph
	}
	normDomain := domain
	if normDomain == "ai.onnx" {
		normDomain = ""
	}
	key, err := normalizeOp(normDomain, op)
	if err != nil {
		return err
	}
	if forbiddenOps[op] || !p.allowedOps[key] {
		return ErrDisallowedOp
	}
	if normDomain != "" && !p.opsetDomains[normDomain] {
		return ErrInvalidGraph
	}
	p.usedOps[key] = true
	return nil
}

func (p *modelParser) parseAttribute(raw []byte) error {
	r := reader{b: raw}
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return err
		}
		// onnx.proto3 AttributeProto field numbers.
		switch num {
		case 1: // name
			if err := expectWire(2, wire); err != nil {
				return err
			}
			if _, err := r.bytes(); err != nil {
				return err
			}
		case 2: // f
			if err := expectWire(5, wire); err != nil {
				return err
			}
			if _, err := r.fixed(4); err != nil {
				return err
			}
		case 3: // i
			if err := expectWire(0, wire); err != nil {
				return err
			}
			if _, err := r.varint(); err != nil {
				return err
			}
		case 4: // s
			if err := expectWire(2, wire); err != nil {
				return err
			}
			if _, err := r.bytes(); err != nil {
				return err
			}
		case 5, 22: // t, sparse_tensor
			if err := expectWire(2, wire); err != nil {
				return err
			}
			b, err := r.bytes()
			if err != nil {
				return err
			}
			if p.tensors >= MaxTensorProtos {
				return ErrInvalidGraph
			}
			if _, err := p.parseTensor(b); err != nil {
				return err
			}
		case 7: // floats
			if err := expectWire(2, wire); err != nil {
				if wire == 5 {
					if _, err := r.fixed(4); err != nil {
						return err
					}
					continue
				}
				return err
			}
			b, err := r.bytes()
			if err != nil || len(b)%4 != 0 {
				return ErrInvalidGraph
			}
		case 8: // ints
			if wire == 0 {
				if _, err := r.varint(); err != nil {
					return err
				}
				continue
			}
			if err := expectWire(2, wire); err != nil {
				return err
			}
			b, err := r.bytes()
			if err != nil {
				return err
			}
			rr := reader{b: b}
			for !rr.done() {
				if _, err := rr.varint(); err != nil {
					return err
				}
			}
		case 9: // strings
			if err := expectWire(2, wire); err != nil {
				return err
			}
			if _, err := r.bytes(); err != nil {
				return err
			}
		case 20: // type (AttributeType enum)
			if err := expectWire(0, wire); err != nil {
				return err
			}
			if _, err := r.varint(); err != nil {
				return err
			}
		case 6, 10, 11, 23: // graphs/tensors/strings lists, sparse_tensors
			return ErrDisallowedNode
		case 13: // doc_string
			if err := expectWire(2, wire); err != nil {
				return err
			}
			if _, err := r.bytes(); err != nil {
				return err
			}
		case 14, 15, 21: // type_proto, type_protos, ref_attr_name
			return ErrDisallowedNode
		default:
			return ErrInvalidGraph
		}
	}
	return nil
}

type tensorInfo struct {
	dataLocation uint64
	external     map[string]string
	hasLocation  bool
	hasEmbedded  bool
	embedded     uint64
}

func (p *modelParser) parseTensor(raw []byte) (tensorInfo, error) {
	p.tensors++
	info := tensorInfo{external: map[string]string{}}
	r := reader{b: raw}
	var haveType bool
	dimsSeen := 0
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return info, err
		}
		switch num {
		case 1: // dims
			if wire == 0 {
				if _, err := r.varint(); err != nil {
					return info, err
				}
				dimsSeen++
			} else if wire == 2 {
				b, err := r.bytes()
				if err != nil {
					return info, err
				}
				rr := reader{b: b}
				for !rr.done() {
					if _, err := rr.varint(); err != nil {
						return info, err
					}
					dimsSeen++
				}
			} else {
				return info, ErrInvalidGraph
			}
			if dimsSeen > MaxRank {
				return info, ErrUnsupportedTensor
			}
		case 2: // data_type
			if err := expectWire(0, wire); err != nil {
				return info, err
			}
			v, err := r.varint()
			if err != nil {
				return info, err
			}
			if _, ok := dtypeByName[v]; !ok {
				return info, ErrUnsupportedTensor
			}
			haveType = true
		case 3: // segment
			return info, ErrUnsupportedTensor
		case 4: // float_data
			n, err := packedOrFixedBytes(&r, wire, 4)
			if err != nil {
				return info, err
			}
			info.addEmbedded(n)
		case 5, 7, 11: // int32/int64/uint64_data
			if wire == 0 {
				if _, err := r.varint(); err != nil {
					return info, err
				}
				info.hasEmbedded = true
				info.embedded++
			} else if wire == 2 {
				b, err := r.bytes()
				if err != nil {
					return info, err
				}
				rr := reader{b: b}
				for !rr.done() {
					if _, err := rr.varint(); err != nil {
						return info, err
					}
				}
				info.addEmbedded(uint64(len(b)))
			} else {
				return info, ErrInvalidGraph
			}
		case 6: // string_data
			if err := expectWire(2, wire); err != nil {
				return info, err
			}
			b, err := r.bytes()
			if err != nil {
				return info, err
			}
			info.addEmbedded(uint64(len(b)))
		case 8: // name
			if err := expectWire(2, wire); err != nil {
				return info, err
			}
			if _, err := r.bytes(); err != nil {
				return info, err
			}
		case 9: // raw_data
			if err := expectWire(2, wire); err != nil {
				return info, err
			}
			b, err := r.bytes()
			if err != nil {
				return info, err
			}
			info.addEmbedded(uint64(len(b)))
		case 10: // double_data
			n, err := packedOrFixedBytes(&r, wire, 8)
			if err != nil {
				return info, err
			}
			info.addEmbedded(n)
		case 12: // doc_string
			if err := expectWire(2, wire); err != nil {
				return info, err
			}
			if _, err := r.bytes(); err != nil {
				return info, err
			}
		case 13: // external_data
			if err := expectWire(2, wire); err != nil {
				return info, err
			}
			b, err := r.bytes()
			if err != nil {
				return info, err
			}
			key, val, err := parseStringStringEntryKV(b)
			if err != nil {
				return info, err
			}
			if _, dup := info.external[key]; dup {
				return info, ErrInvalidGraph
			}
			info.external[key] = val
		case 14: // data_location
			if err := expectWire(0, wire); err != nil || info.hasLocation {
				return info, ErrInvalidGraph
			}
			v, err := r.varint()
			if err != nil || v > 1 {
				return info, ErrInvalidGraph
			}
			info.dataLocation, info.hasLocation = v, true
		case 16: // metadata_props
			if err := expectWire(2, wire); err != nil {
				return info, err
			}
			b, err := r.bytes()
			if err != nil || parseStringStringEntry(b) != nil {
				return info, ErrInvalidGraph
			}
		default:
			return info, ErrInvalidGraph
		}
	}
	_ = haveType
	if info.dataLocation == 1 {
		if info.hasEmbedded || len(info.external) == 0 {
			return info, ErrExternalWeight
		}
		loc, ok := info.external["location"]
		if !ok || !weightRE.MatchString(loc) || strings.Contains(loc, "..") {
			return info, ErrExternalWeight
		}
		for key, val := range info.external {
			switch key {
			case "location":
			case "offset", "length":
				if !digitRE.MatchString(val) {
					return info, ErrExternalWeight
				}
			case "checksum":
				if !checksumRE.MatchString(val) {
					return info, ErrExternalWeight
				}
			default:
				return info, ErrExternalWeight
			}
		}
		if !p.allowedWeights[loc] {
			return info, ErrExternalWeight
		}
		p.weightRefs[loc] = true
	} else {
		if len(info.external) != 0 {
			return info, ErrExternalWeight
		}
		if info.embedded > MaxEmbeddedTensorBytes || p.embeddedTotal+info.embedded > MaxEmbeddedGraphBytes {
			return info, ErrEmbeddedWeights
		}
		p.embeddedTotal += info.embedded
	}
	return info, nil
}

func (t *tensorInfo) addEmbedded(n uint64) {
	t.hasEmbedded = true
	if n > ^uint64(0)-t.embedded {
		t.embedded = ^uint64(0)
		return
	}
	t.embedded += n
}

func packedOrFixedBytes(r *reader, wire, size int) (uint64, error) {
	if wire == 2 {
		b, err := r.bytes()
		if err != nil {
			return 0, err
		}
		if len(b)%size != 0 {
			return 0, ErrInvalidGraph
		}
		return uint64(len(b)), nil
	}
	if wire == 5 && size == 4 {
		if _, err := r.fixed(4); err != nil {
			return 0, err
		}
		return 4, nil
	}
	if wire == 1 && size == 8 {
		if _, err := r.fixed(8); err != nil {
			return 0, err
		}
		return 8, nil
	}
	return 0, ErrInvalidGraph
}

func parseStringStringEntryKV(raw []byte) (string, string, error) {
	r := reader{b: raw}
	var key, val string
	var haveKey, haveVal bool
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return "", "", err
		}
		if num != 1 && num != 2 {
			return "", "", ErrInvalidGraph
		}
		if err := expectWire(2, wire); err != nil {
			return "", "", err
		}
		b, err := r.bytes()
		if err != nil || len(b) > MaxExternalDataValueLen {
			return "", "", ErrInvalidGraph
		}
		s, err := parseSafeString(b, MaxExternalDataValueLen)
		if err != nil {
			return "", "", err
		}
		if num == 1 {
			if haveKey {
				return "", "", ErrInvalidGraph
			}
			key, haveKey = s, true
		} else {
			if haveVal {
				return "", "", ErrInvalidGraph
			}
			val, haveVal = s, true
		}
	}
	if !haveKey || !haveVal {
		return "", "", ErrInvalidGraph
	}
	return key, val, nil
}

func parseValueInfo(raw []byte) (TensorType, error) {
	r := reader{b: raw}
	var name string
	var haveName, haveType bool
	var tt TensorType
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return tt, err
		}
		switch num {
		case 1: // name
			if err := expectWire(2, wire); err != nil || haveName {
				return tt, ErrInvalidGraph
			}
			b, err := r.bytes()
			if err != nil || len(b) == 0 || len(b) > MaxNodeNameBytes {
				return tt, ErrInvalidGraph
			}
			name, err = parseSafeString(b, MaxNodeNameBytes)
			if err != nil {
				return tt, err
			}
			haveName = true
		case 2: // type
			if err := expectWire(2, wire); err != nil || haveType {
				return tt, ErrInvalidGraph
			}
			b, err := r.bytes()
			if err != nil {
				return tt, err
			}
			dtype, shape, err := parseTypeProto(b)
			if err != nil {
				return tt, err
			}
			tt.DType, tt.Shape = dtype, shape
			haveType = true
		case 3: // doc_string
			if err := expectWire(2, wire); err != nil {
				return tt, err
			}
			if _, err := r.bytes(); err != nil {
				return tt, err
			}
		case 4: // metadata_props
			if err := expectWire(2, wire); err != nil {
				return tt, err
			}
			b, err := r.bytes()
			if err != nil || parseStringStringEntry(b) != nil {
				return tt, ErrInvalidGraph
			}
		default:
			return tt, ErrInvalidGraph
		}
	}
	if !haveName || !haveType || name == "" {
		return tt, ErrInvalidGraph
	}
	tt.Name = name
	if tt.DType == "" || len(tt.Shape) == 0 || len(tt.Shape) > MaxRank {
		return tt, ErrUnsupportedTensor
	}
	return tt, nil
}

func parseTypeProto(raw []byte) (string, []Dim, error) {
	r := reader{b: raw}
	var dtype string
	var shape []Dim
	haveTensor := false
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return "", nil, err
		}
		if num != 1 {
			return "", nil, ErrUnsupportedTensor
		}
		if err := expectWire(2, wire); err != nil || haveTensor {
			return "", nil, ErrInvalidGraph
		}
		b, err := r.bytes()
		if err != nil {
			return "", nil, err
		}
		dtype, shape, err = parseTensorTypeProto(b)
		if err != nil {
			return "", nil, err
		}
		haveTensor = true
	}
	if !haveTensor {
		return "", nil, ErrInvalidGraph
	}
	return dtype, shape, nil
}

func parseTensorTypeProto(raw []byte) (string, []Dim, error) {
	r := reader{b: raw}
	var dtype string
	var shape []Dim
	haveElem, haveShape := false, false
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return "", nil, err
		}
		switch num {
		case 1: // elem_type
			if err := expectWire(0, wire); err != nil || haveElem {
				return "", nil, ErrInvalidGraph
			}
			v, err := r.varint()
			if err != nil {
				return "", nil, err
			}
			name, ok := dtypeByName[v]
			if !ok {
				return "", nil, ErrUnsupportedTensor
			}
			dtype, haveElem = name, true
		case 2: // shape
			if err := expectWire(2, wire); err != nil || haveShape {
				return "", nil, ErrInvalidGraph
			}
			b, err := r.bytes()
			if err != nil {
				return "", nil, err
			}
			shape, err = parseShapeProto(b)
			if err != nil {
				return "", nil, err
			}
			haveShape = true
		case 3: // denotation
			if err := expectWire(2, wire); err != nil {
				return "", nil, err
			}
			if _, err := r.bytes(); err != nil {
				return "", nil, err
			}
		default:
			return "", nil, ErrInvalidGraph
		}
	}
	if !haveElem || !haveShape || len(shape) == 0 || len(shape) > MaxRank {
		return "", nil, ErrUnsupportedTensor
	}
	return dtype, shape, nil
}

func parseShapeProto(raw []byte) ([]Dim, error) {
	r := reader{b: raw}
	var dims []Dim
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return nil, err
		}
		if num != 1 {
			return nil, ErrInvalidGraph
		}
		if err := expectWire(2, wire); err != nil {
			return nil, err
		}
		b, err := r.bytes()
		if err != nil {
			return nil, err
		}
		dim, err := parseDimension(b)
		if err != nil {
			return nil, err
		}
		dims = append(dims, dim)
		if len(dims) > MaxRank {
			return nil, ErrUnsupportedTensor
		}
	}
	return dims, nil
}

func parseDimension(raw []byte) (Dim, error) {
	r := reader{b: raw}
	var dim Dim
	haveValue := false
	for !r.done() {
		num, wire, err := r.field()
		if err != nil {
			return dim, err
		}
		switch num {
		case 1: // dim_value
			if err := expectWire(0, wire); err != nil || haveValue {
				return dim, ErrInvalidGraph
			}
			v, err := r.varint()
			if err != nil || v == 0 || v > (1<<31) {
				return dim, ErrUnsupportedTensor
			}
			dim.Fixed = v
			haveValue = true
		case 2: // dim_param
			if err := expectWire(2, wire); err != nil || haveValue || dim.Dynamic {
				return dim, ErrInvalidGraph
			}
			b, err := r.bytes()
			if err != nil || len(b) == 0 || len(b) > MaxDimParamBytes {
				return dim, ErrInvalidGraph
			}
			param, err := parseSafeString(b, MaxDimParamBytes)
			if err != nil {
				return dim, err
			}
			dim.Dynamic = true
			dim.Param = param
			haveValue = true
		default:
			return dim, ErrInvalidGraph
		}
	}
	if !haveValue {
		dim.Dynamic = true
	}
	return dim, nil
}

// SyntheticAddModel builds a minimal valid ONNX model y = x + zeros with the
// given numeric dtype. It is used by tests and fixture generators.
func SyntheticAddModel(inputName, outputName, dtype string, shape []int64) ([]byte, error) {
	elemType := uint64(0)
	for k, v := range dtypeByName {
		if v == dtype {
			elemType = k
			break
		}
	}
	if elemType == 0 || len(shape) == 0 || len(shape) > MaxRank || !opNameRE.MatchString(inputName) || !opNameRE.MatchString(outputName) {
		return nil, ErrUnsupportedTensor
	}
	elemSize := uint64(4)
	switch dtype {
	case "u8", "i8":
		elemSize = 1
	case "f16", "bf16", "u16", "i16":
		elemSize = 2
	case "i64", "u64":
		elemSize = 8
	case "f32", "i32", "u32":
		elemSize = 4
	}
	// A scalar/one-element zero initializer of the same dtype.
	zero := make([]byte, elemSize)
	// ValueInfo type.
	typeProto := msgFieldBytes(1, concat(
		varintField(1, elemType),
		msgFieldBytes(2, shapeProto(shape)),
	))
	valueInfo := func(name string) []byte {
		return concat(msgFieldBytes(1, []byte(name)), msgFieldBytes(2, typeProto))
	}
	initializer := concat(
		msgFieldBytes(1, varint(1)),
		varintField(2, elemType),
		msgFieldBytes(8, []byte("zero")),
		msgFieldBytes(9, zero),
	)
	node := concat(
		msgFieldBytes(1, []byte(inputName)),
		msgFieldBytes(1, []byte("zero")),
		msgFieldBytes(2, []byte(outputName)),
		msgFieldBytes(4, []byte("Add")),
	)
	graph := concat(
		msgFieldBytes(1, node),
		msgFieldBytes(2, []byte("stage")),
		msgFieldBytes(5, initializer),
		msgFieldBytes(11, valueInfo(inputName)),
		msgFieldBytes(12, valueInfo(outputName)),
	)
	opset := varintField(2, 13)
	model := concat(
		varintField(1, 7),
		msgFieldBytes(7, graph),
		msgFieldBytes(8, opset),
	)
	return model, nil
}

func varint(v uint64) []byte {
	var b [10]byte
	n := binary.PutUvarint(b[:], v)
	return b[:n]
}

func varintField(num int, v uint64) []byte {
	out := append(varint(uint64(num<<3)), varint(v)...)
	return out
}

func msgFieldBytes(num int, b []byte) []byte {
	out := append(varint(uint64(num<<3|2)), varint(uint64(len(b)))...)
	return append(out, b...)
}

func concat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func shapeProto(shape []int64) []byte {
	var out []byte
	for _, d := range shape {
		dim := varintField(1, uint64(d))
		out = append(out, msgFieldBytes(1, dim)...)
	}
	return out
}

// SyntheticTensorDesc describes a test tensor for SyntheticAddGraphModel.
type SyntheticTensorDesc struct {
	Name  string
	DType string
	Shape []int64
}

// SyntheticAddNode is one Add node in a synthetic test graph.
type SyntheticAddNode struct {
	Inputs  []string
	Outputs []string
}

// SyntheticInit declares one zero-filled initializer in a synthetic test graph.
type SyntheticInit struct {
	Name  string
	DType string
	Shape []int64
}

func syntheticElemSize(dtype string) (uint64, bool) {
	for k, v := range dtypeByName {
		if v == dtype {
			var size uint64 = 4
			switch k {
			case 1, 6, 12:
				size = 4
			case 2, 3:
				size = 1
			case 4, 5, 10, 16:
				size = 2
			case 7, 13:
				size = 8
			default:
				return 0, false
			}
			return size, true
		}
	}
	return 0, false
}

func syntheticElemType(dtype string) (uint64, bool) {
	for k, v := range dtypeByName {
		if v == dtype {
			return k, true
		}
	}
	return 0, false
}

func syntheticValueInfo(t SyntheticTensorDesc) ([]byte, error) {
	elem, ok := syntheticElemType(t.DType)
	if !ok || len(t.Shape) == 0 || !opNameRE.MatchString(t.Name) {
		return nil, ErrUnsupportedTensor
	}
	typeProto := msgFieldBytes(1, concat(varintField(1, elem), msgFieldBytes(2, shapeProto(t.Shape))))
	return concat(msgFieldBytes(1, []byte(t.Name)), msgFieldBytes(2, typeProto)), nil
}

// SyntheticAddGraphModel builds a minimal valid ONNX test graph containing
// only Add nodes, fixed-shape numeric tensor inputs/outputs and zero-filled
// embedded initializers. It is used by multi-tensor runtime tests.
func SyntheticAddGraphModel(inputs []SyntheticTensorDesc, outputs []SyntheticTensorDesc,
	nodes []SyntheticAddNode, inits []SyntheticInit) ([]byte, error) {
	if len(inputs) == 0 || len(outputs) == 0 || len(nodes) == 0 {
		return nil, ErrInvalidGraph
	}
	var graphParts [][]byte
	for _, n := range nodes {
		if len(n.Inputs) == 0 || len(n.Outputs) == 0 {
			return nil, ErrInvalidGraph
		}
		var node []byte
		for _, in := range n.Inputs {
			if !opNameRE.MatchString(in) {
				return nil, ErrInvalidGraph
			}
			node = append(node, msgFieldBytes(1, []byte(in))...)
		}
		for _, out := range n.Outputs {
			if !opNameRE.MatchString(out) {
				return nil, ErrInvalidGraph
			}
			node = append(node, msgFieldBytes(2, []byte(out))...)
		}
		node = append(node, msgFieldBytes(4, []byte("Add"))...)
		graphParts = append(graphParts, msgFieldBytes(1, node))
	}
	graphParts = append(graphParts, msgFieldBytes(2, []byte("stage")))
	for _, init := range inits {
		elem, ok := syntheticElemType(init.DType)
		if !ok || !opNameRE.MatchString(init.Name) || len(init.Shape) == 0 {
			return nil, ErrUnsupportedTensor
		}
		esize, _ := syntheticElemSize(init.DType)
		var elems uint64 = 1
		for _, d := range init.Shape {
			if d <= 0 {
				return nil, ErrUnsupportedTensor
			}
			elems *= uint64(d)
		}
		var dims []byte
		for _, d := range init.Shape {
			dims = append(dims, varintField(1, uint64(d))...)
		}
		raw := make([]byte, elems*esize)
		tensor := concat(dims, varintField(2, elem), msgFieldBytes(8, []byte(init.Name)), msgFieldBytes(9, raw))
		graphParts = append(graphParts, msgFieldBytes(5, tensor))
	}
	for _, in := range inputs {
		vi, err := syntheticValueInfo(in)
		if err != nil {
			return nil, err
		}
		graphParts = append(graphParts, msgFieldBytes(11, vi))
	}
	for _, out := range outputs {
		vi, err := syntheticValueInfo(out)
		if err != nil {
			return nil, err
		}
		graphParts = append(graphParts, msgFieldBytes(12, vi))
	}
	graph := concat(graphParts...)
	opset := varintField(2, 13)
	return concat(varintField(1, 7), msgFieldBytes(7, graph), msgFieldBytes(8, opset)), nil
}

// SyntheticOp is one node in a generalized synthetic test graph. Op is a
// standard ai.onnx operator name limited to Add, MatMul, Transpose, Softmax
// and Mul. Transpose takes Perm; Softmax takes Axis (default -1/last).
type SyntheticOp struct {
	Op      string
	Inputs  []string
	Outputs []string
	Perm    []int64 // Transpose
	Axis    int64   // Softmax
}

// AttributeProto field numbers: name=1, doc_string=3, type=4, f=5, i=6,
// s=7, t=8, floats=10, ints=11. Type enum: INT=2, INTS=7.
// onnx.proto3 AttributeProto field numbers: name=1, f=2, i=3, s=4, t=5,
// g=6, floats=7, ints=8, strings=9, tensors=10, graphs=11, doc_string=13,
// type=20. AttributeType: INT=2, INTS=7.
func attrInts(name string, vals []int64) []byte {
	var inner []byte
	for _, v := range vals {
		inner = append(inner, varintField(8, uint64(v))...)
	}
	return msgFieldBytes(5, concat(
		msgFieldBytes(1, []byte(name)),
		varintField(20, 7), // type = INTS
		inner,
	))
}

func attrInt(name string, v int64) []byte {
	return msgFieldBytes(5, concat(
		msgFieldBytes(1, []byte(name)),
		varintField(20, 2), // type = INT
		varintField(3, uint64(v)),
	))
}

// SyntheticWeight is one initializer. Data is little-endian raw tensor bytes
// of the dtype; nil means all-zero (same length as the shape requires).
type SyntheticWeight struct {
	Name  string
	DType string
	Shape []int64
	Data  []byte
}

// SyntheticGraphModel builds a valid ONNX test graph with Add/MatMul/
// Transpose/Softmax/Mul nodes, fixed-shape numeric inputs/outputs and
// embedded initializers. Used for transformer-block composition and
// hidden/KV equivalence tests.
func SyntheticGraphModel(inputs, outputs []SyntheticTensorDesc, nodes []SyntheticOp, inits []SyntheticWeight) ([]byte, error) {
	if len(inputs) == 0 || len(outputs) == 0 || len(nodes) == 0 {
		return nil, ErrInvalidGraph
	}
	var graphParts [][]byte
	for _, n := range nodes {
		if len(n.Inputs) == 0 || len(n.Outputs) == 0 {
			return nil, ErrInvalidGraph
		}
		switch n.Op {
		case "Add", "MatMul", "Transpose", "Softmax", "Mul":
		default:
			return nil, ErrDisallowedOp
		}
		var node []byte
		for _, in := range n.Inputs {
			if !opNameRE.MatchString(in) {
				return nil, ErrInvalidGraph
			}
			node = append(node, msgFieldBytes(1, []byte(in))...)
		}
		for _, out := range n.Outputs {
			if !opNameRE.MatchString(out) {
				return nil, ErrInvalidGraph
			}
			node = append(node, msgFieldBytes(2, []byte(out))...)
		}
		node = append(node, msgFieldBytes(4, []byte(n.Op))...)
		switch n.Op {
		case "Transpose":
			if len(n.Perm) == 0 {
				return nil, ErrInvalidGraph
			}
			node = append(node, attrInts("perm", n.Perm)...)
		case "Softmax":
			// axis is optional (opset 13 default is -1 / last axis).
			if n.Axis != 0 {
				node = append(node, attrInt("axis", n.Axis)...)
			}
		}
		graphParts = append(graphParts, msgFieldBytes(1, node))
	}
	graphParts = append(graphParts, msgFieldBytes(2, []byte("stage")))
	for _, init := range inits {
		elem, ok := syntheticElemType(init.DType)
		if !ok || !opNameRE.MatchString(init.Name) || len(init.Shape) == 0 {
			return nil, ErrUnsupportedTensor
		}
		esize, _ := syntheticElemSize(init.DType)
		var elems uint64 = 1
		for _, d := range init.Shape {
			if d <= 0 {
				return nil, ErrUnsupportedTensor
			}
			elems *= uint64(d)
		}
		want := int(elems * esize)
		raw := init.Data
		if raw == nil {
			raw = make([]byte, want)
		}
		if len(raw) != want {
			return nil, ErrUnsupportedTensor
		}
		var dims []byte
		for _, d := range init.Shape {
			dims = append(dims, varintField(1, uint64(d))...)
		}
		tensor := concat(dims, varintField(2, elem), msgFieldBytes(8, []byte(init.Name)), msgFieldBytes(9, raw))
		graphParts = append(graphParts, msgFieldBytes(5, tensor))
	}
	for _, in := range inputs {
		vi, err := syntheticValueInfo(in)
		if err != nil {
			return nil, err
		}
		graphParts = append(graphParts, msgFieldBytes(11, vi))
	}
	for _, out := range outputs {
		vi, err := syntheticValueInfo(out)
		if err != nil {
			return nil, err
		}
		graphParts = append(graphParts, msgFieldBytes(12, vi))
	}
	graph := concat(graphParts...)
	opset := varintField(2, 13)
	return concat(varintField(1, 7), msgFieldBytes(7, graph), msgFieldBytes(8, opset)), nil
}

// F32LE encodes float32 values little-endian for SyntheticWeight.Data.
func F32LE(vals ...float32) []byte {
	out := make([]byte, 4*len(vals))
	for i, v := range vals {
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(v))
	}
	return out
}
