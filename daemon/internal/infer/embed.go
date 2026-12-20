package infer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Pooling policies (manifest.Model.Pooling).
const (
	PoolingMean = "mean"
	PoolingCLS  = "cls"
	PoolingLast = "last"
	PoolingMax  = "max"
)

// EmbedRequest is one Local embeddings call (SPEC §10.4).
type EmbedRequest struct {
	ModelID   string
	ModelPath string
	Texts     []string
	Pooling   string
	MaxSeqLen uint32
	Truncate  bool
	// Normalize applies L2 normalization after pooling. It is only set when
	// the signed manifest sets normalize (06 #44).
	Normalize bool
}

// EmbedResult is one embedding batch. Vectors are never logged.
type EmbedResult struct {
	Dim     int
	Pooling string
	Vectors [][]float32
}

// PoolTokenHiddens pools a token-hidden sequence [nTokens][dim] into one
// vector. The pooling policy is signed on the manifest (06 #44).
func PoolTokenHiddens(pooling string, hiddens [][]float32) ([]float32, error) {
	if len(hiddens) == 0 {
		return nil, errors.New("embed: empty hidden sequence")
	}
	dim := len(hiddens[0])
	if dim == 0 {
		return nil, errors.New("embed: empty hidden dim")
	}
	for i, h := range hiddens {
		if len(h) != dim {
			return nil, fmt.Errorf("embed: hidden %d dim %d want %d", i, len(h), dim)
		}
	}
	switch strings.TrimSpace(pooling) {
	case PoolingCLS:
		out := make([]float32, dim)
		copy(out, hiddens[0])
		return out, nil
	case PoolingLast, "":
		out := make([]float32, dim)
		copy(out, hiddens[len(hiddens)-1])
		return out, nil
	case PoolingMean:
		out := make([]float32, dim)
		for _, h := range hiddens {
			for i := range h {
				out[i] += h[i]
			}
		}
		n := float32(len(hiddens))
		for i := range out {
			out[i] /= n
		}
		return out, nil
	case PoolingMax:
		out := make([]float32, dim)
		copy(out, hiddens[0])
		for _, h := range hiddens[1:] {
			for i := range h {
				if h[i] > out[i] {
					out[i] = h[i]
				}
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("embed: unsupported pooling %q", pooling)
	}
}

// L2Normalize is applied only when the signed manifest sets normalize.
func L2Normalize(v []float32) {
	var ss float64
	for _, x := range v {
		ss += float64(x) * float64(x)
	}
	if ss <= 0 {
		return
	}
	inv := float32(1 / math.Sqrt(ss))
	for i := range v {
		v[i] *= inv
	}
}

// TruncateHidden clips a sequence to maxSeqLen tokens. ok is false when the
// input was longer and truncate is false (caller returns 400).
func TruncateHidden(hiddens [][]float32, maxSeq uint32, truncate bool) ([][]float32, bool) {
	if maxSeq == 0 || uint32(len(hiddens)) <= maxSeq {
		return hiddens, true
	}
	if !truncate {
		return nil, false
	}
	return hiddens[:maxSeq], true
}

// EmbedLocal runs one embedding forward per text and pools. It reuses the
// local llama-server slot; llama.cpp serves /embeddings when the model is
// an encoder (or a generative model with embeddings enabled).
func (m *Manager) Embed(ctx context.Context, req EmbedRequest) (*EmbedResult, error) {
	if len(req.Texts) == 0 {
		return nil, errors.New("embed: no input texts")
	}
	pool := strings.TrimSpace(req.Pooling)
	if pool == "" {
		pool = PoolingLast
	}
	switch pool {
	case PoolingMean, PoolingCLS, PoolingLast, PoolingMax:
	default:
		return nil, fmt.Errorf("embed: unsupported pooling %q", req.Pooling)
	}
	proc, err := m.ensure(req.ModelID, req.ModelPath, true, true)
	if err != nil {
		return nil, err
	}
	vectors := make([][]float32, 0, len(req.Texts))
	for _, text := range req.Texts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		v, err := embedViaProc(ctx, m, proc, text, pool, req.MaxSeqLen, req.Truncate, req.Normalize)
		if err != nil {
			return nil, err
		}
		vectors = append(vectors, v)
	}
	return &EmbedResult{Dim: len(vectors[0]), Pooling: pool, Vectors: vectors}, nil
}

// EmbedSharedRequest is the Shared donor side of one embedding forward
// (SPEC §10.4). The input arrives as admitted token IDs; the forward runs
// under the same governor lease/admission path as chat Shared execution.
type EmbedSharedRequest struct {
	Spec      SharedSpec
	Input     []uint64
	Pooling   string
	MaxSeqLen uint32
	// Normalize mirrors the signed manifest normalize bit.
	Normalize bool
}

// EmbedSharedTokens detokenizes admitted input tokens and runs one governed
// embedding forward, returning the pooled vector. The vector is never logged
// or persisted; executor errors stay content-free metadata.
func (m *Manager) EmbedSharedTokens(ctx context.Context, modelID, modelPath string, req EmbedSharedRequest) ([]float32, error) {
	if len(req.Input) == 0 || len(req.Input) > 8192 {
		return nil, errors.New("shared embed: invalid input tokens")
	}
	// Shared fails closed on overlong input (no silent truncate).
	if req.MaxSeqLen > 0 && uint32(len(req.Input)) > req.MaxSeqLen {
		return nil, errors.New("shared embed: input exceeds max_seq_len")
	}
	pool := strings.TrimSpace(req.Pooling)
	if pool == "" {
		pool = PoolingLast
	}
	switch pool {
	case PoolingMean, PoolingCLS, PoolingLast, PoolingMax:
	default:
		return nil, fmt.Errorf("shared embed: unsupported pooling %q", req.Pooling)
	}
	var out []float32
	spec := req.Spec
	spec.Embedding = true
	err := m.runShared(ctx, modelID, modelPath, spec, func(proc *serverProc, beforeDelta func() error, maxTokens uint64) error {
		if err := beforeDelta(); err != nil {
			return err
		}
		var detok struct {
			Content string `json:"content"`
		}
		if err := m.llamaRPC(ctx, proc, "/detokenize", map[string]any{"tokens": req.Input}, &detok); err != nil {
			return err
		}
		// Shared fails closed on overlong input (no silent truncate).
		res, err := embedViaProc(ctx, m, proc, detok.Content, pool, req.MaxSeqLen, false, req.Normalize)
		if err != nil {
			return err
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("shared embed: empty vector")
	}
	return out, nil
}

// embedViaProc runs one llama-server embedding forward and pools the token
// hidden sequence. Shared and Local both funnel through here so pooling and
// normalize behave identically.
func embedViaProc(ctx context.Context, m *Manager, proc *serverProc, text, pool string, maxSeq uint32, truncate, normalize bool) ([]float32, error) {
	payload := map[string]any{
		"content": text,
		"input":   text,
	}
	seq, err := embedRPCSeq(ctx, m, proc, "/embeddings", payload)
	if err != nil {
		seq2, err2 := embedRPCSeq(ctx, m, proc, "/v1/embeddings", payload)
		if err2 != nil {
			return nil, fmt.Errorf("embed: %v", err)
		}
		seq = seq2
	}
	if len(seq) == 0 {
		return nil, errors.New("embed: empty embedding response")
	}
	seq, ok := TruncateHidden(seq, maxSeq, truncate)
	if !ok {
		return nil, errors.New("embed: input exceeds max_seq_len")
	}
	v, err := PoolTokenHiddens(pool, seq)
	if err != nil {
		return nil, err
	}
	if normalize {
		L2Normalize(v)
	}
	return v, nil
}

// embedRPCSeq calls one llama-server embeddings route and normalizes the
// response to a token-hidden sequence. llama.cpp has shipped several shapes:
// a top-level array of rows, an object with embedding/embeddings, and the
// OpenAI data[].embedding list. A single flat vector is one hidden state.
func embedRPCSeq(ctx context.Context, m *Manager, proc *serverProc, path string, payload any) ([][]float32, error) {
	var raw json.RawMessage
	if err := m.llamaRPC(ctx, proc, path, payload, &raw); err != nil {
		return nil, err
	}
	return parseEmbedResponse(raw)
}

type embedRow struct {
	Embedding  json.RawMessage `json:"embedding"`
	Embeddings json.RawMessage `json:"embeddings"`
}

func (r embedRow) seq() ([][]float32, bool) {
	for _, part := range []json.RawMessage{r.Embeddings, r.Embedding} {
		if len(part) == 0 {
			continue
		}
		var nested [][]float32
		if err := json.Unmarshal(part, &nested); err == nil && len(nested) > 0 {
			return nested, true
		}
		var flat []float32
		if err := json.Unmarshal(part, &flat); err == nil && len(flat) > 0 {
			return [][]float32{flat}, true
		}
	}
	return nil, false
}

func parseEmbedResponse(raw json.RawMessage) ([][]float32, error) {
	var arr []embedRow
	if err := json.Unmarshal(raw, &arr); err == nil {
		return rowsToSeq(arr)
	}
	var obj struct {
		Embedding  json.RawMessage `json:"embedding"`
		Embeddings json.RawMessage `json:"embeddings"`
		Data       []embedRow      `json:"data"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, errors.New("embed: unhandled embedding response")
	}
	if len(obj.Data) > 0 {
		return rowsToSeq(obj.Data)
	}
	for _, part := range []json.RawMessage{obj.Embedding, obj.Embeddings} {
		if len(part) == 0 {
			continue
		}
		var nested [][]float32
		if err := json.Unmarshal(part, &nested); err == nil {
			if len(nested) > 0 {
				return nested, nil
			}
			continue
		}
		var flat []float32
		if err := json.Unmarshal(part, &flat); err == nil && len(flat) > 0 {
			return [][]float32{flat}, nil
		}
	}
	return nil, errors.New("embed: empty embedding response")
}

func rowsToSeq(rows []embedRow) ([][]float32, error) {
	var seq [][]float32
	for _, r := range rows {
		if part, ok := r.seq(); ok {
			seq = append(seq, part...)
		}
	}
	if len(seq) == 0 {
		return nil, errors.New("embed: empty embedding response")
	}
	return seq, nil
}
