package audit

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func f32Tensor(name string, values ...float32) sharedproto.StageTensor {
	data := make([]byte, len(values)*4)
	for i, v := range values {
		binary.LittleEndian.PutUint32(data[i*4:], math.Float32bits(v))
	}
	return sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: name, DType: "f32", Shape: []uint64{uint64(len(values))}},
		Data:   data,
	}
}

func f16Tensor(name string, bits ...uint16) sharedproto.StageTensor {
	data := make([]byte, len(bits)*2)
	for i, v := range bits {
		binary.LittleEndian.PutUint16(data[i*2:], v)
	}
	return sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: name, DType: "f16", Shape: []uint64{uint64(len(bits))}},
		Data:   data,
	}
}

func TestStageSpotOutputComparisonHiddenAndExact(t *testing.T) {
	expHidden := f32Tensor("hidden", 1, 0, 0, 1)
	same := f32Tensor("hidden", 1, 0, 0, 1)
	closeV := f32Tensor("hidden", 1, 0, 0, 0.9995)
	diverged := f32Tensor("hidden", 1, 0, 0, 0.5)
	zero := f32Tensor("hidden", 0, 0, 0, 0)
	nan := f32Tensor("hidden", 1, 0, 0, 1)
	binary.LittleEndian.PutUint32(nan.Data[4:], math.Float32bits(float32(math.NaN())))

	cmp, err := CompareStageOutputs([]sharedproto.StageTensor{expHidden}, []sharedproto.StageTensor{same}, SpotCheckCosineMin)
	if err != nil || !cmp.Passed || cmp.CheckedTensors != 1 || math.Abs(cmp.MinCosine-1) > 1e-6 {
		t.Fatalf("identical hidden compare = %+v err=%v", cmp, err)
	}
	cmp, err = CompareStageOutputs([]sharedproto.StageTensor{expHidden}, []sharedproto.StageTensor{closeV}, SpotCheckCosineMin)
	if err != nil || !cmp.Passed || cmp.MinCosine < SpotCheckCosineMin || cmp.MinCosine >= 1 {
		t.Fatalf("near hidden compare = %+v err=%v", cmp, err)
	}
	cmp, err = CompareStageOutputs([]sharedproto.StageTensor{expHidden}, []sharedproto.StageTensor{diverged}, SpotCheckCosineMin)
	if err != nil || cmp.Passed || cmp.Reason != "hidden_state_divergence" || cmp.MinCosine <= 0 || cmp.MinCosine >= SpotCheckCosineMin {
		t.Fatalf("diverged hidden compare = %+v err=%v", cmp, err)
	}
	for name, got := range map[string]sharedproto.StageTensor{
		"zero": zero, "nan": nan,
	} {
		cmp, err = CompareStageOutputs([]sharedproto.StageTensor{expHidden}, []sharedproto.StageTensor{got}, SpotCheckCosineMin)
		if err != nil || cmp.Passed || (name == "zero" && cmp.Reason != "zero_hidden_state") ||
			(name == "nan" && cmp.Reason != "nonfinite_hidden_state") {
			t.Fatalf("%s hidden compare = %+v err=%v", name, cmp, err)
		}
	}
	// f16/bf16 hidden tensors use the same streaming cosine path.
	expF16 := f16Tensor("hidden16", 0x3c00, 0x4000, 0x0000, 0x3c00) // 1,2,0,1
	gotF16 := f16Tensor("hidden16", 0x3c00, 0x4000, 0x0000, 0x3c00)
	cmp, err = CompareStageOutputs([]sharedproto.StageTensor{expF16}, []sharedproto.StageTensor{gotF16}, SpotCheckCosineMin)
	if err != nil || !cmp.Passed || cmp.CheckedTensors != 1 {
		t.Fatalf("f16 compare = %+v err=%v", cmp, err)
	}
	// Integer outputs must match exactly; metadata/data mismatches fail closed.
	tok := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{2}},
		Data:   []byte{1, 0, 0, 0, 2, 0, 0, 0},
	}
	tokGot := tok
	tokGot.Data = append([]byte(nil), tok.Data...)
	cmp, err = CompareStageOutputs([]sharedproto.StageTensor{tok}, []sharedproto.StageTensor{tokGot}, SpotCheckCosineMin)
	if err != nil || !cmp.Passed {
		t.Fatalf("integer exact compare = %+v err=%v", cmp, err)
	}
	tokGot.Data[0] = 9
	cmp, err = CompareStageOutputs([]sharedproto.StageTensor{tok}, []sharedproto.StageTensor{tokGot}, SpotCheckCosineMin)
	if err != nil || cmp.Passed || cmp.Reason != "output_mismatch" {
		t.Fatalf("integer mismatch compare = %+v err=%v", cmp, err)
	}
	badSpec := tok
	badSpec.Data = tok.Data[:4]
	cmp, err = CompareStageOutputs([]sharedproto.StageTensor{tok}, []sharedproto.StageTensor{badSpec}, SpotCheckCosineMin)
	if err != nil || cmp.Passed || cmp.Reason != "invalid_output_tensor" {
		t.Fatalf("invalid got tensor compare = %+v err=%v", cmp, err)
	}
	specMismatch := tok
	specMismatch.Tensor.Shape = []uint64{1}
	specMismatch.Data = tok.Data[:4]
	cmp, err = CompareStageOutputs([]sharedproto.StageTensor{tok}, []sharedproto.StageTensor{specMismatch}, SpotCheckCosineMin)
	if err != nil || cmp.Passed || cmp.Reason != "output_spec_mismatch" {
		t.Fatalf("spec mismatch compare = %+v err=%v", cmp, err)
	}
	cmp, err = CompareStageOutputs([]sharedproto.StageTensor{tok}, nil, SpotCheckCosineMin)
	if err != nil || cmp.Passed || cmp.Reason != "output_set_mismatch" {
		t.Fatalf("missing output compare = %+v err=%v", cmp, err)
	}
	if _, err := CompareStageOutputs(nil, []sharedproto.StageTensor{tok}, SpotCheckCosineMin); !errors.Is(err, ErrComparison) {
		t.Fatalf("empty expected error = %v", err)
	}
	if _, err := CompareStageOutputs([]sharedproto.StageTensor{tok}, []sharedproto.StageTensor{tok}, 1.5); !errors.Is(err, ErrComparison) {
		t.Fatalf("bad threshold error = %v", err)
	}
}

func TestStageSpotRuntimeSamplingReplayRetryWipeAndBounds(t *testing.T) {
	_, _, donorID := testKey(t)
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	input := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: "x", DType: "u8", Shape: []uint64{2}},
		Data:   []byte{7, 9},
	}
	expected := f32Tensor("hidden", 1, 0, 0, 1)
	diverged := f32Tensor("hidden", 1, 0, 0, 0)

	var retained []byte
	var replayCalls int
	retryFailedOnce := false
	results := make(chan StageSpotResult, 8)
	sampleVals := []uint64{50, 1, 0}
	sampleCalls := 0
	rt, err := NewStageSpotRuntime(StageSpotRuntimeConfig{
		LeasePct: 2, NewDonorLeases: 2,
		SampleFn: func(n uint64) (uint64, error) {
			if n != 100 {
				t.Fatalf("unexpected sample bound %d", n)
			}
			v := sampleVals[sampleCalls%len(sampleVals)]
			sampleCalls++
			return v, nil
		},
		Replay: func(_ context.Context, view StageSpotReplay) (StageSpotObservation, error) {
			replayCalls++
			if view.Lease == "lease-retry-0001" && !retryFailedOnce {
				retryFailedOnce = true
				return StageSpotObservation{}, ErrStageSpotReplayUnavail
			}
			if replayCalls == 1 {
				retained = view.Inputs[0].Data
			}
			out := cloneStageSpotTensors([]sharedproto.StageTensor{expected})
			if view.Lease == "lease-fail-0001" {
				out = cloneStageSpotTensors([]sharedproto.StageTensor{diverged})
			}
			return StageSpotObservation{ReplayDonor: donorID, Outputs: out}, nil
		},
		OnResult:    func(res StageSpotResult) { results <- res },
		Now:         func() time.Time { return now },
		RetryDelay:  time.Millisecond,
		MaxAttempts: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	submit := func(lease string) StageSpotAssignment {
		t.Helper()
		as, err := rt.Submit(StageSpotCandidate{
			Manifest: "man:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Stage:    "layer-0", Donor: donorID, Lease: lease,
			ContextLen: 1024, DeadlineMs: 5000,
			Inputs: []sharedproto.StageTensor{input}, Expected: []sharedproto.StageTensor{expected},
		})
		if err != nil {
			t.Fatalf("submit %s: %v", lease, err)
		}
		return as
	}
	waitResult := func() StageSpotResult {
		t.Helper()
		select {
		case res := <-results:
			return res
		case <-time.After(5 * time.Second):
			t.Fatal("stage spot result timeout")
			return StageSpotResult{}
		}
	}
	// Lease 1: new donor, sampled and passes; replay input copy is wiped.
	if as := submit("lease-pass-0001"); !as.Sampled || !as.NewDonor {
		t.Fatalf("lease 1 assignment = %+v", as)
	}
	res := waitResult()
	if res.Outcome != "passed" || res.ReplayDonor != donorID || res.CheckedTensors != 1 ||
		res.MinCosine < SpotCheckCosineMin || res.Attempts != 1 || res.Donor != donorID {
		t.Fatalf("lease 1 result = %+v", res)
	}
	if len(retained) != 2 || retained[0] != 0 || retained[1] != 0 {
		t.Fatalf("replay input copy was not wiped: %v", retained)
	}
	if !bytesEqual(input.Data, []byte{7, 9}) {
		t.Fatalf("caller input mutated: %v", input.Data)
	}
	// Lease 2: new donor, divergent hidden state fails comparison (no retry).
	if as := submit("lease-fail-0001"); !as.Sampled || !as.NewDonor {
		t.Fatalf("lease 2 assignment = %+v", as)
	}
	res = waitResult()
	if res.Outcome != "failed" || res.Reason != "hidden_state_divergence" || res.Attempts != 1 ||
		res.MinCosine >= SpotCheckCosineMin {
		t.Fatalf("lease 2 result = %+v", res)
	}
	// Lease 3: sample percent 2 with deterministic sample 50 is skipped.
	if as := submit("lease-skip-0001"); as.Sampled || as.NewDonor {
		t.Fatalf("lease 3 assignment = %+v", as)
	}
	// Lease 4: sample 1 (<2%) is sampled; transient replay error retries once.
	if as := submit("lease-retry-0001"); !as.Sampled || as.NewDonor {
		t.Fatalf("lease 4 assignment = %+v", as)
	}
	res = waitResult()
	if res.Outcome != "passed" || res.Attempts != 2 {
		t.Fatalf("lease 4 result = %+v", res)
	}
	// OnResult runs before the worker decrements Active; wait briefly for the
	// job to finish before asserting the idle runtime stats snapshot.
	deadline := time.Now().Add(time.Second)
	stats := rt.Stats()
	for stats.Queued != 0 || stats.Active != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("stage spot worker did not become idle: %+v", stats)
		}
		time.Sleep(time.Millisecond)
		stats = rt.Stats()
	}
	if stats.Scheduled != 3 || stats.Passed != 2 || stats.Failed != 1 || stats.Skipped != 1 ||
		stats.Errors != 0 || stats.Dropped != 0 || stats.Queued != 0 || stats.Active != 0 {
		t.Fatalf("stage spot stats = %+v", stats)
	}
	if history := rt.Results(10); len(history) != 3 || history[0].Lease != "lease-retry-0001" ||
		history[2].Lease != "lease-pass-0001" {
		t.Fatalf("stage spot history = %+v", history)
	}
	rt.Close()
	rt.Close() // idempotent
	closedCand := StageSpotCandidate{
		Manifest: "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Stage:    "layer-0", Donor: donorID, Lease: "lease-closed-0001",
		ContextLen: 1024, DeadlineMs: 5000,
		Inputs: []sharedproto.StageTensor{input}, Expected: []sharedproto.StageTensor{expected},
	}
	if _, err := rt.Submit(closedCand); !errors.Is(err, ErrStageSpotClosed) {
		t.Fatalf("closed submit error = %v", err)
	}
}

// TestStageSpotCatchesGarbageDonorWithinNewDonorWindow locks the 05 Phase 3b
// gate for the stage path: every lease from a new donor is sampled through
// the first 20 leases, so a garbage hidden-state donor fails immediately.
func TestStageSpotCatchesGarbageDonorWithinNewDonorWindow(t *testing.T) {
	_, _, donorID := testKey(t)
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	input := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: "x", DType: "u8", Shape: []uint64{1}},
		Data:   []byte{1},
	}
	expected := f32Tensor("hidden", 1, 0, 0, 0)
	garbage := f32Tensor("hidden", 0, 0, 1, 0)
	results := make(chan StageSpotResult, 32)
	rt, err := NewStageSpotRuntime(StageSpotRuntimeConfig{
		LeasePct: 2, NewDonorLeases: 20, QueueSize: 32, MaxAttempts: 1,
		Replay: func(_ context.Context, _ StageSpotReplay) (StageSpotObservation, error) {
			return StageSpotObservation{ReplayDonor: donorID, Outputs: cloneStageSpotTensors([]sharedproto.StageTensor{garbage})}, nil
		},
		OnResult: func(res StageSpotResult) {
			select {
			case results <- res:
			default:
			}
		},
		Now:     func() time.Time { return now },
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	caughtFirst := false
	for i := 0; i < 20; i++ {
		as, err := rt.Submit(StageSpotCandidate{
			Manifest: "man:" + strings.Repeat("a", 64),
			Stage:    "layers-00-03", Donor: donorID,
			Lease:      "lease-stage-garbage-" + string(rune('a'+i%26)),
			ContextLen: 1024, DeadlineMs: 5000,
			Inputs: []sharedproto.StageTensor{input}, Expected: []sharedproto.StageTensor{expected},
		})
		if err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
		if i == 0 {
			if !as.Sampled || !as.NewDonor {
				t.Fatalf("first lease assignment = %+v, want sampled new donor", as)
			}
			select {
			case res := <-results:
				if res.Outcome != "failed" || res.Reason != "hidden_state_divergence" ||
					res.Donor != donorID || res.Lease != as.Lease || !res.NewDonor ||
					res.CheckedTensors != 1 || res.MinCosine >= SpotCheckCosineMin {
					t.Fatalf("first lease garbage result = %+v", res)
				}
				caughtFirst = true
			case <-time.After(5 * time.Second):
				t.Fatal("garbage stage donor not caught on first lease")
			}
		}
	}
	if !caughtFirst {
		t.Fatal("garbage stage donor not caught within new-donor window")
	}
	// Drain the remaining sampled results and confirm none passed.
	deadline := time.After(5 * time.Second)
	for i := 1; i < 20; i++ {
		select {
		case res := <-results:
			if res.Outcome != "failed" || res.Reason != "hidden_state_divergence" {
				t.Fatalf("garbage stage donor result %d = %+v, want failed", i, res)
			}
		case <-deadline:
			t.Fatalf("garbage stage results timed out after %d", i)
		}
	}
	st := rt.Stats()
	if st.Scheduled != 20 || st.Failed != 20 || st.Passed != 0 {
		t.Fatalf("stage spot stats = %+v, want 20 failed", st)
	}
}

// TestStageSpotSamplingOverheadStaysUnder5Pct locks the 05 Phase 3b
// spot-check overhead gate for the stage path: established donors are sampled
// at LeasePct (default 2%), well under 5%; the first 20 leases are a one-time
// new-donor window.
func TestStageSpotSamplingOverheadStaysUnder5Pct(t *testing.T) {
	_, _, donorID := testKey(t)
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	input := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: "x", DType: "u8", Shape: []uint64{1}},
		Data:   []byte{1},
	}
	expected := f32Tensor("hidden", 1, 0, 0, 0)
	rt, err := NewStageSpotRuntime(StageSpotRuntimeConfig{
		LeasePct: 2, NewDonorLeases: 20, QueueSize: MaxStageSpotQueueSize, MaxAttempts: 1,
		Replay: func(context.Context, StageSpotReplay) (StageSpotObservation, error) {
			return StageSpotObservation{ReplayDonor: donorID, Outputs: cloneStageSpotTensors([]sharedproto.StageTensor{expected})}, nil
		},
		Now:     func() time.Time { return now },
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
		_, _ = rt.Submit(StageSpotCandidate{
			Manifest: "man:" + strings.Repeat("a", 64),
			Stage:    "layers-00-03", Donor: donorID,
			Lease:      "lease-stage-overhead-0001",
			ContextLen: 1024, DeadlineMs: 5000,
			Inputs: []sharedproto.StageTensor{input}, Expected: []sharedproto.StageTensor{expected},
		})
	}
	// Let the worker drain queued samples before counting; queued/scheduled
	// policy decisions are already fixed by Submit.
	st := rt.Stats()
	total := st.Scheduled + st.Skipped + st.Dropped
	if total != newWindow+established {
		t.Fatalf("total=%d want %d (stats=%+v)", total, newWindow+established, st)
	}
	maxExpected := uint64(newWindow + established*5/100 + 2)
	if st.Scheduled > maxExpected {
		t.Fatalf("scheduled=%d want <= %d (overhead > 5%%): %+v", st.Scheduled, maxExpected, st)
	}
}

func TestStageSpotRuntimeQueueBoundsErrorsAndValidation(t *testing.T) {
	_, _, donorID := testKey(t)
	input := sharedproto.StageTensor{
		Tensor: sharedproto.TensorSpec{Name: "x", DType: "u8", Shape: []uint64{1}},
		Data:   []byte{1},
	}
	expected := f32Tensor("hidden", 1)
	cand := func(lease string) StageSpotCandidate {
		return StageSpotCandidate{
			Manifest: "man:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Stage:    "layer-0", Donor: donorID, Lease: lease,
			ContextLen: 1024, DeadlineMs: 5000,
			Inputs: []sharedproto.StageTensor{input}, Expected: []sharedproto.StageTensor{expected},
		}
	}
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	results := make(chan StageSpotResult, 4)
	rt, err := NewStageSpotRuntime(StageSpotRuntimeConfig{
		NewDonorLeases: 10, QueueSize: 1, MaxAttempts: 1,
		SampleFn: func(uint64) (uint64, error) { return 0, nil },
		Replay: func(ctx context.Context, view StageSpotReplay) (StageSpotObservation, error) {
			started <- struct{}{}
			select {
			case <-release:
				return StageSpotObservation{ReplayDonor: donorID, Outputs: cloneStageSpotTensors([]sharedproto.StageTensor{expected})}, nil
			case <-ctx.Done():
				return StageSpotObservation{}, ctx.Err()
			}
		},
		OnResult: func(res StageSpotResult) { results <- res },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if _, err := rt.Submit(cand("lease-queue-0001")); err != nil {
		t.Fatal(err)
	}
	<-started // worker active on job 1
	if _, err := rt.Submit(cand("lease-queue-0002")); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Submit(cand("lease-queue-0003")); !errors.Is(err, ErrStageSpotQueueFull) {
		t.Fatalf("queue full error = %v", err)
	}
	if st := rt.Stats(); st.Queued != 1 || st.Active != 1 || st.Dropped != 1 {
		t.Fatalf("queue stats = %+v", st)
	}
	close(release)
	for i := 0; i < 2; i++ {
		select {
		case res := <-results:
			if res.Outcome != "passed" {
				t.Fatalf("queued result = %+v", res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("queued stage spot timeout")
		}
	}

	// Invalid configs.
	for name, cfg := range map[string]StageSpotRuntimeConfig{
		"no replay": {},
		"bad pct": {Replay: func(context.Context, StageSpotReplay) (StageSpotObservation, error) {
			return StageSpotObservation{}, nil
		}, LeasePct: 101},
		"bad new leases": {Replay: func(context.Context, StageSpotReplay) (StageSpotObservation, error) {
			return StageSpotObservation{}, nil
		}, NewDonorLeases: 1 << 21},
		"bad queue": {Replay: func(context.Context, StageSpotReplay) (StageSpotObservation, error) {
			return StageSpotObservation{}, nil
		}, QueueSize: MaxStageSpotQueueSize + 1},
		"bad attempts": {Replay: func(context.Context, StageSpotReplay) (StageSpotObservation, error) {
			return StageSpotObservation{}, nil
		}, MaxAttempts: MaxStageSpotAttempts + 1},
		"bad timeout": {Replay: func(context.Context, StageSpotReplay) (StageSpotObservation, error) {
			return StageSpotObservation{}, nil
		}, Timeout: MaxStageSpotJobTimeout + time.Second},
		"bad retry delay": {Replay: func(context.Context, StageSpotReplay) (StageSpotObservation, error) {
			return StageSpotObservation{}, nil
		}, RetryDelay: -time.Second},
		"bad cosine": {Replay: func(context.Context, StageSpotReplay) (StageSpotObservation, error) {
			return StageSpotObservation{}, nil
		}, CosineMin: 1.1},
	} {
		if _, err := NewStageSpotRuntime(cfg); !errors.Is(err, ErrStageSpotConfig) {
			t.Fatalf("%s config error = %v", name, err)
		}
	}
	for name, mutate := range map[string]func(*StageSpotCandidate){
		"bad manifest":  func(c *StageSpotCandidate) { c.Manifest = "bad" },
		"bad stage":     func(c *StageSpotCandidate) { c.Stage = "" },
		"bad donor":     func(c *StageSpotCandidate) { c.Donor = "bad" },
		"bad lease":     func(c *StageSpotCandidate) { c.Lease = "short" },
		"bad context":   func(c *StageSpotCandidate) { c.ContextLen = 0 },
		"bad deadline":  func(c *StageSpotCandidate) { c.DeadlineMs = 0 },
		"bad digest":    func(c *StageSpotCandidate) { c.InputSpecDigest = "md5:bad" },
		"empty inputs":  func(c *StageSpotCandidate) { c.Inputs = nil },
		"bad input len": func(c *StageSpotCandidate) { c.Inputs[0].Data = nil },
		"bad expected":  func(c *StageSpotCandidate) { c.Expected[0].Data = []byte{1} },
	} {
		c := cand("lease-valid-0001")
		mutate(&c)
		if _, err := rt.Submit(c); !errors.Is(err, ErrStageSpotInvalidInput) {
			t.Fatalf("%s candidate error = %v", name, err)
		}
	}
	var nilRuntime *StageSpotRuntime
	if nilRuntime.Stats() != (StageSpotStats{}) || len(nilRuntime.Results(5)) != 0 {
		t.Fatal("nil runtime metadata not empty")
	}
	if _, err := nilRuntime.Submit(cand("lease-nil-00001")); !errors.Is(err, ErrStageSpotClosed) {
		t.Fatalf("nil runtime submit error = %v", err)
	}
	nilRuntime.Close()
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
