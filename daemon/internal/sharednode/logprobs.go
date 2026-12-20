package sharednode

import (
	"context"
	"math"
	"sort"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	maxFrameTopKEntries = 64
	minLogprob          = -1_000_000
	maxLogprob          = 1_000_000
)

// TokenLogprobOutput is the optional metadata-rich output of a whole-model
// executor: generated token IDs plus optional per-step top-k logprobs for
// spot-check replay comparisons.
type TokenLogprobOutput struct {
	Tokens []uint64
	TopK   []sharedproto.TopKEntry
}

// TokenLogprobExecutor is implemented by executors that can supply top-k
// logprobs for generated tokens. It is optional; donors fall back to
// TokenExecutor when only that interface is implemented.
type TokenLogprobExecutor interface {
	ExecuteSharedTokensLogprobs(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64) (TokenLogprobOutput, error)
}

// TokenLogprobExecutorFunc adapts a function to TokenLogprobExecutor.
type TokenLogprobExecutorFunc func(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64) (TokenLogprobOutput, error)

func (f TokenLogprobExecutorFunc) ExecuteSharedTokensLogprobs(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64) (TokenLogprobOutput, error) {
	return f(ctx, leaseID, inputTokens, maxTokens)
}

func (f TokenLogprobExecutorFunc) ExecuteSharedTokens(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64) ([]uint64, error) {
	out, err := f(ctx, leaseID, inputTokens, maxTokens)
	return out.Tokens, err
}

func validateTopKEntry(entry sharedproto.TopKEntry) error {
	if len(entry.Tokens) == 0 || len(entry.Tokens) > maxFrameTopKEntries ||
		len(entry.Tokens) != len(entry.Logprobs) {
		return ErrInvalidConfig
	}
	seen := make(map[uint64]bool, len(entry.Tokens))
	for i, tok := range entry.Tokens {
		if tok > math.MaxUint32 || seen[tok] {
			return ErrInvalidConfig
		}
		seen[tok] = true
		if entry.Logprobs[i] < minLogprob || entry.Logprobs[i] > maxLogprob {
			return ErrInvalidConfig
		}
	}
	return nil
}

func cloneTopKEntry(entry sharedproto.TopKEntry) sharedproto.TopKEntry {
	return sharedproto.TopKEntry{
		Step: entry.Step, Tokens: append([]uint64(nil), entry.Tokens...),
		Logprobs: append([]int64(nil), entry.Logprobs...),
	}
}

func normalizeExecutorTopK(entries []sharedproto.TopKEntry, steps uint64) ([]sharedproto.TopKEntry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	if steps == 0 || len(entries) > int(steps) || len(entries) > sharedproto.MaxTokensPerFrame {
		return nil, ErrInvalidConfig
	}
	seen := make(map[uint64]bool, len(entries))
	out := make([]sharedproto.TopKEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Step >= steps || seen[entry.Step] {
			return nil, ErrInvalidConfig
		}
		if err := validateTopKEntry(entry); err != nil {
			return nil, err
		}
		seen[entry.Step] = true
		out = append(out, cloneTopKEntry(entry))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Step < out[j].Step })
	return out, nil
}

func validateFrameTopK(entries []sharedproto.TopKEntry, from, to, lastStep uint64, haveLast bool) error {
	if len(entries) > maxFrameTopKEntries {
		return ErrProtocol
	}
	var prev uint64
	hasPrev := false
	for _, entry := range entries {
		if entry.Step < from || entry.Step >= to {
			return ErrProtocol
		}
		if err := validateTopKEntry(entry); err != nil {
			return ErrProtocol
		}
		if hasPrev && entry.Step <= prev {
			return ErrProtocol
		}
		if haveLast && entry.Step <= lastStep {
			return ErrProtocol
		}
		prev = entry.Step
		hasPrev = true
	}
	return nil
}

// StreamedToken is one generated token handed to the donor as soon as the
// executor has it. TopK, when set, holds its top-k alternatives; its Step is
// set by the donor.
type StreamedToken struct {
	ID   uint64
	TopK *sharedproto.TopKEntry
}

// TokenStreamExecutor is implemented by executors that hand over each token
// as it is generated, so the donor can stream output on its fixed beat.
type TokenStreamExecutor interface {
	StreamSharedTokens(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64, emit func(StreamedToken) error) error
}

// TokenStreamExecutorFunc adapts a function to TokenStreamExecutor. It also
// implements TokenExecutor and TokenLogprobExecutor by collecting the stream.
type TokenStreamExecutorFunc func(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64, emit func(StreamedToken) error) error

func (f TokenStreamExecutorFunc) StreamSharedTokens(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64, emit func(StreamedToken) error) error {
	return f(ctx, leaseID, inputTokens, maxTokens, emit)
}

func (f TokenStreamExecutorFunc) ExecuteSharedTokensLogprobs(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64) (TokenLogprobOutput, error) {
	var out TokenLogprobOutput
	err := f(ctx, leaseID, inputTokens, maxTokens, func(tok StreamedToken) error {
		if tok.TopK != nil {
			entry := cloneTopKEntry(*tok.TopK)
			entry.Step = uint64(len(out.Tokens))
			out.TopK = append(out.TopK, entry)
		}
		out.Tokens = append(out.Tokens, tok.ID)
		return nil
	})
	return out, err
}

func (f TokenStreamExecutorFunc) ExecuteSharedTokens(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64) ([]uint64, error) {
	out, err := f.ExecuteSharedTokensLogprobs(ctx, leaseID, inputTokens, maxTokens)
	return out.Tokens, err
}
