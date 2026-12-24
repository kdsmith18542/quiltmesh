// Package sharedflow implements Shared-mode protocol state machines and the
// metadata padding / fixed-cadence batching primitives from 09 §6 and
// 08 §5 (P5): prompt/output token counts and wire payload sizes are padded to
// fixed buckets, and tokens are emitted in small fixed-cadence batches.
// Residual timing/volume leakage remains (documented in 08 §5); this package
// does not claim to hide it.
package sharedflow

import (
	"errors"
	"time"
)

var (
	PromptTokenBuckets = []uint64{16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384, 32768, 65536, 131072}
	OutputTokenBuckets = []uint64{1, 4, 8, 16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384, 32768, 65536, 131072}
	WireBuckets        = []uint64{256, 1024, 4096, 16384, 32768, 65536, 262144, 1048576}
)

const (
	DefaultMaxBatchTokens = 16
	DefaultBatchCadence   = 50 * time.Millisecond
	DefaultMaxBatchBytes  = 64 << 10
	MaxBatchTokensLimit   = 256
	MaxCadence            = 10 * time.Second
)

var (
	ErrPadOverflow  = errors.New("sharedflow: size exceeds padding bucket maximum")
	ErrPadInvalid   = errors.New("sharedflow: invalid padding size")
	ErrBatchInvalid = errors.New("sharedflow: invalid batch policy or tokens")
	ErrCadence      = errors.New("sharedflow: invalid cadence or batch count")
)

func padTo(n uint64, buckets []uint64) (uint64, error) {
	if len(buckets) == 0 || n == 0 {
		return 0, ErrPadInvalid
	}
	for _, b := range buckets {
		if n <= b {
			return b, nil
		}
	}
	return 0, ErrPadOverflow
}

// PadPromptTokens returns the prompt token bucket ceiling for n (>0).
func PadPromptTokens(n uint64) (uint64, error) { return padTo(n, PromptTokenBuckets) }

// PadOutputTokens returns the output token bucket ceiling for n (>0).
func PadOutputTokens(n uint64) (uint64, error) { return padTo(n, OutputTokenBuckets) }

// PadWireBytes returns the encrypted-frame plaintext bucket ceiling for n (>0).
func PadWireBytes(n uint64) (uint64, error) { return padTo(n, WireBuckets) }

// SplitTokenBatches splits token IDs into contiguous small batches.
func SplitTokenBatches(tokens []uint64, maxTokens int) ([][]uint64, error) {
	if maxTokens <= 0 || maxTokens > MaxBatchTokensLimit || len(tokens) == 0 {
		return nil, ErrBatchInvalid
	}
	out := make([][]uint64, 0, (len(tokens)+maxTokens-1)/maxTokens)
	for len(tokens) > 0 {
		n := maxTokens
		if len(tokens) < n {
			n = len(tokens)
		}
		out = append(out, append([]uint64(nil), tokens[:n]...))
		tokens = tokens[n:]
	}
	return out, nil
}

// CadenceTimes returns n fixed-cadence emission times starting at start.
// Batches are sent on a fixed cadence rather than immediately per token.
func CadenceTimes(start time.Time, n int, cadence time.Duration) ([]time.Time, error) {
	if n <= 0 || cadence <= 0 || cadence > MaxCadence || start.IsZero() {
		return nil, ErrCadence
	}
	out := make([]time.Time, n)
	for i := 0; i < n; i++ {
		out[i] = start.Add(time.Duration(i) * cadence)
	}
	return out, nil
}

// PadTokenPayload returns tokens padded with zero placeholders to the output
// bucket ceiling. Zero is a valid reserved placeholder token ID; callers must
// keep the true count separately (inside the encrypted payload).
func PadTokenPayload(tokens []uint64) ([]uint64, error) {
	if len(tokens) == 0 {
		return nil, ErrPadInvalid
	}
	bucket, err := PadOutputTokens(uint64(len(tokens)))
	if err != nil {
		return nil, err
	}
	out := make([]uint64, bucket)
	copy(out, tokens)
	return out, nil
}
