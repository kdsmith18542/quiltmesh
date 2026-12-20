package audit

import (
	"context"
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
