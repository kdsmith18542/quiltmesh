// Package stageexec implements the ONNX pipeline stage executor boundary. The
// daemon validates signed stage graph/weights against the manifest descriptor,
// then invokes a separate least-privilege qm-stage-exec helper process over a
// bounded stdin/stdout framing protocol. The helper is the only process that
// loads ONNX Runtime; tensor content is passed only through pipes and never
// logged or placed in argv/environment.
package stageexec

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
)

const (
	// ProtocolSchema is the helper stdio framing schema version.
	ProtocolSchema = 0
	// MaxHeaderBytes bounds one JSON header frame.
	MaxHeaderBytes = 64 << 10
)

// Fixed metadata-only helper error codes. No runtime error text is forwarded
// across the process boundary.
const (
	HelperErrInvalidRequest   = "invalid_request"
	HelperErrGraphRejected    = "graph_rejected"
	HelperErrRuntimeUnavail   = "runtime_unavailable"
	HelperErrSessionFailed    = "session_failed"
	HelperErrInputInvalid     = "input_invalid"
	HelperErrRunFailed        = "run_failed"
	HelperErrOutputInvalid    = "output_invalid"
	HelperErrOutputTooLarge   = "output_too_large"
	HelperErrInternal         = "internal_error"
	helperMaxOps              = 256
	helperMaxWeights          = 256
	helperMaxDim              = 1 << 31
	helperMaxHeaderStringSize = 4096
	// MaxStageTensors bounds named tensors in a multi-tensor helper request.
	MaxStageTensors = 64
)

var (
	ErrProtocol       = errors.New("stageexec: helper protocol failure")
	ErrHelperRejected = errors.New("stageexec: helper rejected request")
)

// TensorDesc is the wire tensor description shared with qm-stage-exec.
type TensorDesc struct {
	Name  string   `json:"name"`
	DType string   `json:"dtype"`
	Shape []uint64 `json:"shape"`
}

// HelperRequest is the JSON header sent to qm-stage-exec, followed by exactly
// DataBytes raw little-endian tensor bytes. Legacy single-tensor requests use
// Input/OutputName; multi-tensor requests set Inputs (descriptor order) and
// Outputs (output names in descriptor order) and concatenate input bytes in
// Inputs order.
type HelperRequest struct {
	Schema             int          `json:"schema"`
	GraphPath          string       `json:"graph_path"`
	Input              TensorDesc   `json:"input"`
	OutputName         string       `json:"output_name"`
	Inputs             []TensorDesc `json:"inputs,omitempty"`
	Outputs            []string     `json:"outputs,omitempty"`
	AllowedOps         []string     `json:"allowed_ops"`
	AllowedWeightFiles []string     `json:"allowed_weight_files,omitempty"`
	DataBytes          uint64       `json:"data_bytes"`
	MaxOutputBytes     uint64       `json:"max_output_bytes"`
	// ExecutionProvider is the explicit ONNX Runtime provider policy.
	// Empty means "cpu". GPU/accelerator providers must be on the
	// stageexec allowlist (provider.go); anything else is rejected
	// before loading/running a graph.
	ExecutionProvider string `json:"execution_provider,omitempty"`
}

// HelperResponse is the JSON header returned by qm-stage-exec. When OK is true
// it is followed by exactly DataBytes raw little-endian output tensor bytes.
// Multi-tensor responses carry Outputs in requested output-name order with the
// raw bytes concatenated in that order.
type HelperResponse struct {
	Schema    int          `json:"schema"`
	OK        bool         `json:"ok"`
	ErrorCode string       `json:"error_code,omitempty"`
	Output    *TensorDesc  `json:"output,omitempty"`
	Outputs   []TensorDesc `json:"outputs,omitempty"`
	DataBytes uint64       `json:"data_bytes,omitempty"`
}

// WriteHeader writes one 4-byte big-endian length-prefixed strict JSON header.
func WriteHeader(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil || len(raw) == 0 || len(raw) > MaxHeaderBytes {
		return ErrProtocol
	}
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(raw)))
	if _, err := w.Write(prefix[:]); err != nil {
		return ErrProtocol
	}
	if _, err := w.Write(raw); err != nil {
		return ErrProtocol
	}
	return nil
}

// ReadHeader reads one bounded length-prefixed strict JSON header into dst.
func ReadHeader(r io.Reader, dst any) error {
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return ErrProtocol
	}
	n := binary.BigEndian.Uint32(prefix[:])
	if n == 0 || n > MaxHeaderBytes {
		return ErrProtocol
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(r, raw); err != nil {
		return ErrProtocol
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return ErrProtocol
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ErrProtocol
	}
	return nil
}

// ValidateHelperRequest checks fixed request bounds before reading tensor data.
func ValidateHelperRequest(req *HelperRequest) error {
	if req == nil || req.Schema != ProtocolSchema || req.GraphPath == "" ||
		len(req.GraphPath) > helperMaxHeaderStringSize ||
		len(req.AllowedOps) == 0 || len(req.AllowedOps) > helperMaxOps ||
		len(req.AllowedWeightFiles) > helperMaxWeights || req.MaxOutputBytes == 0 ||
		req.MaxOutputBytes > MaxStageTensorBytes ||
		req.DataBytes == 0 || req.DataBytes > MaxStageTensorBytes {
		return ErrProtocol
	}
	if _, ok := NormalizeExecutionProvider(req.ExecutionProvider); !ok {
		return ErrProtocol
	}
	multi := len(req.Inputs) > 0 || len(req.Outputs) > 0
	if multi {
		if len(req.Input.Name) != 0 || req.OutputName != "" ||
			len(req.Inputs) == 0 || len(req.Inputs) > MaxStageTensors ||
			len(req.Outputs) == 0 || len(req.Outputs) > MaxStageTensors {
			return ErrProtocol
		}
		seen := map[string]bool{}
		var total uint64
		for i := range req.Inputs {
			if err := validateTensorDesc(req.Inputs[i]); err != nil || seen[req.Inputs[i].Name] {
				return ErrProtocol
			}
			seen[req.Inputs[i].Name] = true
			sz, ok := TensorDescBytes(req.Inputs[i])
			if !ok || sz > MaxStageTensorBytes-total {
				return ErrProtocol
			}
			total += sz
		}
		if total != req.DataBytes {
			return ErrProtocol
		}
		outSeen := map[string]bool{}
		for _, name := range req.Outputs {
			if name == "" || len(name) > 128 || outSeen[name] {
				return ErrProtocol
			}
			outSeen[name] = true
		}
	} else {
		if req.OutputName == "" || len(req.OutputName) > 128 {
			return ErrProtocol
		}
		if err := validateTensorDesc(req.Input); err != nil {
			return err
		}
		sz, ok := TensorDescBytes(req.Input)
		if !ok || sz != req.DataBytes || sz > MaxStageTensorBytes {
			return ErrProtocol
		}
	}
	for _, op := range req.AllowedOps {
		if op == "" || len(op) > 128 {
			return ErrProtocol
		}
	}
	for _, w := range req.AllowedWeightFiles {
		if w == "" || len(w) > 128 {
			return ErrProtocol
		}
	}
	return nil
}

var tensorDtypeSizes = map[string]uint64{
	"f32": 4, "f16": 2, "bf16": 2, "i8": 1, "u8": 1,
	"i16": 2, "u16": 2, "i32": 4, "u32": 4, "i64": 8, "u64": 8,
}

// TensorDescBytes returns the raw byte size of one tensor descriptor.
func TensorDescBytes(desc TensorDesc) (uint64, bool) {
	esize, ok := tensorDtypeSizes[desc.DType]
	if !ok {
		return 0, false
	}
	elems := uint64(1)
	for _, d := range desc.Shape {
		if d == 0 || d > helperMaxDim || elems > (uint64(1)<<40)/d {
			return 0, false
		}
		elems *= d
	}
	if elems > (uint64(1)<<40)/esize {
		return 0, false
	}
	return elems * esize, true
}

func validateTensorDesc(t TensorDesc) error {
	if t.Name == "" || len(t.Name) > 128 || t.DType == "" || len(t.Shape) == 0 || len(t.Shape) > 8 {
		return ErrProtocol
	}
	for _, d := range t.Shape {
		if d == 0 || d > helperMaxDim {
			return ErrProtocol
		}
	}
	return nil
}
