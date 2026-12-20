package infer

import (
	"context"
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
	proc, err := m.ensure(req.ModelID, req.ModelPath, true)
	if err != nil {
		return nil, err
	}
	vectors := make([][]float32, 0, len(req.Texts))
	for _, text := range req.Texts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var raw struct {
			Embedding  [][]float32 `json:"embedding"`
			Embeddings [][]float32 `json:"embeddings"`
		}
		payload := map[string]any{
			"content": text,
			"input":   text,
		}
		if err := m.llamaRPC(ctx, proc, "/embeddings", payload, &raw); err != nil {
			// Some llama-server builds only expose the OpenAI route.
			if err2 := m.llamaRPC(ctx, proc, "/v1/embeddings", payload, &raw); err2 != nil {
				return nil, fmt.Errorf("embed: %v", err)
			}
		}
		seq := raw.Embedding
		if len(seq) == 0 {
			seq = raw.Embeddings
		}
		if len(seq) == 0 {
			return nil, errors.New("embed: empty embedding response")
		}
		seq, ok := TruncateHidden(seq, req.MaxSeqLen, req.Truncate)
		if !ok {
			return nil, errors.New("embed: input exceeds max_seq_len")
		}
		v, err := PoolTokenHiddens(pool, seq)
		if err != nil {
			return nil, err
		}
		vectors = append(vectors, v)
	}
	return &EmbedResult{Dim: len(vectors[0]), Pooling: pool, Vectors: vectors}, nil
}
