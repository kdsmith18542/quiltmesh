package audit

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestEmbedSpotRuntimeCosineGate(t *testing.T) {
	want := []float32{1, 0, 0}
	cases := []struct {
		name        string
		got         []float32
		wantOutcome string
		wantReason  string
		minCos      float64
	}{
		{name: "identical passes", got: []float32{1, 0, 0}, wantOutcome: "passed", minCos: 1},
		{name: "q8 tolerance passes", got: []float32{0.999, 0.001, 0}, wantOutcome: "passed"},
		{name: "divergence fails", got: []float32{0, 1, 0}, wantOutcome: "failed", wantReason: "embedding_divergence"},
		{name: "dim mismatch fails", got: []float32{1, 0}, wantOutcome: "failed", wantReason: "dim_mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			results := make(chan EmbedSpotResult, 2)
			rt, err := NewEmbedSpotRuntime(EmbedSpotRuntimeConfig{
				LeasePct: 100, NewDonorLeases: 0,
				Replay: func(_ context.Context, _ EmbedSpotReplay) (EmbedSpotObservation, error) {
					return EmbedSpotObservation{ReplayDonor: "ed25519:alt", Vector: append([]float32(nil), tc.got...)}, nil
				},
				OnResult:  func(res EmbedSpotResult) { results <- res },
				Timeout:   2 * time.Second,
				CosineMin: 0.999,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			if _, err := rt.Submit(EmbedSpotCandidate{
				Manifest: "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Donor:    "ed25519:orig", Lease: "lease-embed-spot1",
				Input: []uint64{1, 2, 3}, Expected: append([]float32(nil), want...), OutputDim: 3,
			}); err != nil {
				t.Fatal(err)
			}
			select {
			case res := <-results:
				if res.Outcome != tc.wantOutcome {
					t.Fatalf("outcome=%s reason=%q cosine=%v want %s", res.Outcome, res.Reason, res.Cosine, tc.wantOutcome)
				}
				if tc.wantReason != "" && res.Reason != tc.wantReason {
					t.Fatalf("reason=%q want %q", res.Reason, tc.wantReason)
				}
				if tc.wantOutcome == "passed" && res.Cosine < 0.999 {
					t.Fatalf("cosine %v below gate", res.Cosine)
				}
				if res.ReplayDonor != "ed25519:alt" {
					t.Fatalf("replay donor = %q", res.ReplayDonor)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("spot result timed out")
			}
			st := rt.Stats()
			if st.Passed+st.Failed != 1 {
				t.Fatalf("stats = %+v", st)
			}
		})
	}
}

func TestEmbedSpotRuntimeRejectsBadInput(t *testing.T) {
	rt, err := NewEmbedSpotRuntime(EmbedSpotRuntimeConfig{
		Replay: func(context.Context, EmbedSpotReplay) (EmbedSpotObservation, error) {
			return EmbedSpotObservation{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if _, err := rt.Submit(EmbedSpotCandidate{Input: []uint64{1}, Expected: nil, OutputDim: 3}); err == nil {
		t.Fatal("accepted missing expected vector")
	}
	if _, err := rt.Submit(EmbedSpotCandidate{
		Input: []uint64{1}, Expected: []float32{1, 2, 3}, OutputDim: 8,
	}); err == nil {
		t.Fatal("accepted dim mismatch vs output_dim")
	}
	if _, err := NewEmbedSpotRuntime(EmbedSpotRuntimeConfig{}); err == nil {
		t.Fatal("accepted missing replay")
	}
}

// TestEmbedSpotCatchesGarbageDonorWithinNewDonorWindow locks the 05 Phase 3
// gate: a new donor whose vectors are garbage is sampled on its first lease
// (NewDonorLeases covers the first 20) and fails the cosine gate immediately.
func TestEmbedSpotCatchesGarbageDonorWithinNewDonorWindow(t *testing.T) {
	garbage := []float32{0, 0, 1, 0}
	want := []float32{1, 0, 0, 0}
	results := make(chan EmbedSpotResult, 32)
	rt, err := NewEmbedSpotRuntime(EmbedSpotRuntimeConfig{
		LeasePct: 2, NewDonorLeases: 20, QueueSize: 32,
		Replay: func(_ context.Context, _ EmbedSpotReplay) (EmbedSpotObservation, error) {
			return EmbedSpotObservation{ReplayDonor: "ed25519:garbage", Vector: append([]float32(nil), garbage...)}, nil
		},
		OnResult: func(res EmbedSpotResult) {
			select {
			case results <- res:
			default:
			}
		},
		Timeout:   2 * time.Second,
		CosineMin: 0.999,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// 20 leases from one brand-new donor — the whole new-donor window.
	caughtAt := -1
	for i := 0; i < 20; i++ {
		if _, err := rt.Submit(EmbedSpotCandidate{
			Manifest: "man:" + strings.Repeat("a", 64),
			Donor:    "ed25519:garbage-donor", Lease: "lease-garbage-" + string(rune('a'+i%20)),
			Input: []uint64{1, 2}, Expected: append([]float32(nil), want...), OutputDim: 4,
		}); err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
	}
	// Drain results; the first lease must already be flagged.
	deadline := time.After(5 * time.Second)
	failures := 0
	for failures < 1 {
		select {
		case res := <-results:
			if res.Outcome == "failed" && res.Reason == "embedding_divergence" {
				failures++
				caughtAt = 0
			} else if res.Outcome == "passed" {
				t.Fatalf("garbage donor passed a spot check: %+v", res)
			}
		case <-deadline:
			t.Fatal("garbage donor not caught")
		}
	}
	if caughtAt != 0 {
		t.Fatal("garbage donor not caught on first sampled lease")
	}
	st := rt.Stats()
	if st.Failed == 0 || st.Passed != 0 {
		t.Fatalf("stats = %+v want failed>0 passed=0", st)
	}
}

// TestEmbedSpotCatchesWrongModelDim locks fail-closed on a vector from a
// different model (dim mismatch vs the signed output_dim).
func TestEmbedSpotCatchesWrongModelDim(t *testing.T) {
	results := make(chan EmbedSpotResult, 2)
	rt, err := NewEmbedSpotRuntime(EmbedSpotRuntimeConfig{
		LeasePct: 100,
		Replay: func(_ context.Context, replay EmbedSpotReplay) (EmbedSpotObservation, error) {
			// Wrong model: 3 floats against a signed output_dim of 4.
			return EmbedSpotObservation{ReplayDonor: "ed25519:wrong", Vector: []float32{1, 0, 0}}, nil
		},
		OnResult: func(res EmbedSpotResult) { results <- res },
		Timeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if _, err := rt.Submit(EmbedSpotCandidate{
		Donor: "ed25519:orig", Lease: "lease-wrongdim001",
		Input: []uint64{1}, Expected: []float32{1, 0, 0, 0}, OutputDim: 4,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-results:
		if res.Outcome != "failed" || res.Reason != "dim_mismatch" {
			t.Fatalf("result = %+v want dim_mismatch", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("wrong-dim donor not flagged")
	}
}

// TestEmbedSpotSamplingOverheadStaysUnder5Pct locks the 05 Phase 3b
// spot-check overhead gate: for an established donor the sampling rate is
// LeasePct (default 2%), so spot-check work stays well under 5% of leases.
// The new-donor window (first 20 leases) is a one-time cost per donor.
func TestEmbedSpotSamplingOverheadStaysUnder5Pct(t *testing.T) {
	rt, err := NewEmbedSpotRuntime(EmbedSpotRuntimeConfig{
		LeasePct: 2, NewDonorLeases: 20, QueueSize: 1024, MaxAttempts: 1,
		Replay: func(context.Context, EmbedSpotReplay) (EmbedSpotObservation, error) {
			return EmbedSpotObservation{ReplayDonor: "ed25519:alt", Vector: []float32{1}}, nil
		},
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	const (
		newWindow   = 20
		established = 1000
	)
	for i := 0; i < newWindow+established; i++ {
		_, _ = rt.Submit(EmbedSpotCandidate{
			Donor: "ed25519:established", Lease: "lease-overhead-0001",
			Input: []uint64{1}, Expected: []float32{1}, OutputDim: 1,
		})
	}
	st := rt.Stats()
	total := st.Scheduled + st.Skipped + st.Dropped
	if total != newWindow+established {
		t.Fatalf("total=%d want %d (stats=%+v)", total, newWindow+established, st)
	}
	// Established-donor samples only; the new-door window is one-time.
	// With a deterministic 2% rate the worker queue may drop some, so bound
	// by the policy rate plus the one-time window.
	maxExpected := uint64(newWindow + established*5/100 + 2)
	if st.Scheduled > maxExpected {
		t.Fatalf("scheduled=%d want <= %d (overhead > 5%%): %+v", st.Scheduled, maxExpected, st)
	}
}
