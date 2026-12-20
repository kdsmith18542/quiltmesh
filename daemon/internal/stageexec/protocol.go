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
// DataBytes raw little-endian tensor bytes.
type HelperRequest struct {
	Schema             int        `json:"schema"`
	GraphPath          string     `json:"graph_path"`
	Input              TensorDesc `json:"input"`
	OutputName         string     `json:"output_name"`
	AllowedOps         []string   `json:"allowed_ops"`
	AllowedWeightFiles []string   `json:"allowed_weight_files,omitempty"`
	DataBytes          uint64     `json:"data_bytes"`
	MaxOutputBytes     uint64     `json:"max_output_bytes"`
}

// HelperResponse is the JSON header returned by qm-stage-exec. When OK is true
// it is followed by exactly DataBytes raw little-endian output tensor bytes.
type HelperResponse struct {
	Schema    int         `json:"schema"`
	OK        bool        `json:"ok"`
	ErrorCode string      `json:"error_code,omitempty"`
	Output    *TensorDesc `json:"output,omitempty"`
	DataBytes uint64      `json:"data_bytes,omitempty"`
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
		req.OutputName == "" || len(req.OutputName) > 128 ||
		len(req.AllowedOps) == 0 || len(req.AllowedOps) > helperMaxOps ||
		len(req.AllowedWeightFiles) > helperMaxWeights || req.MaxOutputBytes == 0 {
		return ErrProtocol
	}
	if err := validateTensorDesc(req.Input); err != nil {
		return err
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
