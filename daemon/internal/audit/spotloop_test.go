package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

func TestAuditRequestManifestStageRoundTrip(t *testing.T) {
	_, _, donorID := testKey(t)
	manifest := "man:" + strings.Repeat("a", 64)
	req := AuditRequest{
		V: RecordVersion, Lease: "lease-0123456789", Donor: donorID,
		Manifest: manifest, Stage: "model", StepRanges: []Range{{From: 1, To: 3}},
		InputDigest: "sha256:" + strings.Repeat("c", 64),
	}
	raw, err := EncodeAuditRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeAuditRequest(raw)
	if err != nil || got.Manifest != manifest || got.Stage != "model" || got.Lease != req.Lease || len(got.StepRanges) != 1 {
		t.Fatalf("manifest/stage roundtrip = %+v err=%v", got, err)
	}
	bad := req
	bad.Manifest = "man:short"
	if err := bad.Validate(); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("bad manifest validation = %v", err)
	}
	bad = req
	bad.Stage = "bad stage!"
	if err := bad.Validate(); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("bad stage validation = %v", err)
	}
}

func TestCompareTopKLogprobsToleranceAndFailures(t *testing.T) {
	expected := []TopKStep{
		{Step: 0, Tokens: []uint64{10, 11}, Logprobs: []int64{-1000, -2000}},
		{Step: 1, Tokens: []uint64{20, 21}, Logprobs: []int64{-3000, -4000}},
	}
	replay := cloneTopKSteps(expected)
	cmp, err := CompareTopKWithTolerance(expected, replay, []Range{{From: 0, To: 2}}, 1000)
	if err != nil || !cmp.Passed || cmp.CheckedSteps != 2 || cmp.MaxDelta != 0 {
		t.Fatalf("identical compare = %+v err=%v", cmp, err)
	}
	// Within tolerance passes; beyond tolerance fails with fixed reason.
	closeReplay := cloneTopKSteps(expected)
	closeReplay[0].Logprobs[0] -= 900
	cmp, err = CompareTopKWithTolerance(expected, closeReplay, []Range{{From: 0, To: 1}}, 1000)
	if err != nil || !cmp.Passed || cmp.MaxDelta != 900 {
		t.Fatalf("within tolerance compare = %+v err=%v", cmp, err)
	}
	divergent := cloneTopKSteps(expected)
	divergent[0].Logprobs[0] -= 2000
	divergent[0].Logprobs[1] -= 2000
	cmp, err = CompareTopKWithTolerance(expected, divergent, []Range{{From: 0, To: 1}}, 1000)
	if err != nil || cmp.Passed || cmp.Reason != "logprob_divergence" || cmp.MaxDelta != 2000 {
		t.Fatalf("divergent compare = %+v err=%v", cmp, err)
	}
	// Top token disagreement fails even if some tokens remain.
	topChanged := cloneTopKSteps(expected)
	topChanged[0].Tokens = []uint64{12, 11}
	topChanged[0].Logprobs = []int64{-500, -2000}
	cmp, err = CompareTopKWithTolerance(expected, topChanged, []Range{{From: 0, To: 1}}, 1000)
	if err != nil || cmp.Passed || cmp.Reason != "top_token_mismatch" {
		t.Fatalf("top mismatch compare = %+v err=%v", cmp, err)
	}
	// Missing replay step and missing expected token fail closed.
	missingStep := replay[:1]
	cmp, err = CompareTopKWithTolerance(expected, missingStep, []Range{{From: 0, To: 2}}, 1000)
	if err != nil || cmp.Passed || cmp.Reason != "missing_replay_logprobs" {
		t.Fatalf("missing step compare = %+v err=%v", cmp, err)
	}
	missingToken := cloneTopKSteps(expected)
	missingToken[0].Tokens = []uint64{10, 99}
	missingToken[0].Logprobs = []int64{-1000, -2000}
	cmp, err = CompareTopKWithTolerance(expected, missingToken, []Range{{From: 0, To: 1}}, 1000)
	if err != nil || cmp.Passed || cmp.Reason != "replay_topk_mismatch" {
		t.Fatalf("missing token compare = %+v err=%v", cmp, err)
	}
	// Invalid ranges/entries/duplicate tokens return ErrComparison.
	invalidRanges := [][]Range{nil, {{From: 1, To: 1}}, {{From: 2, To: 1}}, {{From: 0, To: MaxAuditSteps + 1}}}
	for _, rg := range invalidRanges {
		if _, err := CompareTopKWithTolerance(expected, replay, rg, 1000); !errors.Is(err, ErrComparison) {
			t.Fatalf("ranges %v error = %v", rg, err)
		}
	}
	badEntry := []TopKStep{{Step: 0, Tokens: []uint64{1, 1}, Logprobs: []int64{-1, -2}}}
	if _, err := CompareTopKWithTolerance(badEntry, badEntry, []Range{{From: 0, To: 1}}, 1000); !errors.Is(err, ErrComparison) {
		t.Fatalf("duplicate token error = %v", err)
	}
	if _, err := CompareTopKWithTolerance(expected, replay, []Range{{From: 0, To: 1}}, -1); !errors.Is(err, ErrComparison) {
		t.Fatalf("negative tolerance error = %v", err)
	}
}

func testSpotCandidate(t *testing.T, donor, lease string, steps int) SpotCandidate {
	t.Helper()
	manifest := "man:" + strings.Repeat("d", 64)
	tmpl := "sha256:" + strings.Repeat("e", 64)
	expected := make([]TopKStep, steps)
	for i := 0; i < steps; i++ {
		expected[i] = TopKStep{
			Step: uint64(i), Tokens: []uint64{uint64(100 + i), uint64(200 + i)},
			Logprobs: []int64{-1000 - int64(i), -2000 - int64(i)},
		}
	}
	return SpotCandidate{
		Manifest: manifest, TemplateHash: tmpl, Stage: "model",
		Donor: donor, Lease: lease, Steps: uint64(steps),
		PromptTokens: []uint64{0xCAFEBABE, 0xFEEDFACE, 7},
		MaxTokens:    32, MaxContext: 1024, DeadlineMs: 5000,
		Sampling: SpotSampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7},
		Expected: expected,
	}
}

func TestSpotRuntimeScheduleReplayPassFailRetryAndPrivacy(t *testing.T) {
	_, _, donorID := testKey(t)
	lease1 := "lease-" + strings.Repeat("a", 32)
	lease2 := "lease-" + strings.Repeat("b", 32)
	counter := uint64(0)
	var mu sync.Mutex
	results := make(chan SpotResult, 8)
	replayCalls := 0
	replay := func(ctx context.Context, r SpotReplay) (SpotObservation, error) {
		mu.Lock()
		replayCalls++
		call := replayCalls
		mu.Unlock()
		if len(r.PromptTokens) != 3 || r.PromptTokens[0] != 0xCAFEBABE || r.Request.InputDigest != TokenDigest([]uint64{0xCAFEBABE, 0xFEEDFACE, 7}) {
			return SpotObservation{}, errors.New("replay input mismatch")
		}
		if call == 1 {
			// Retry once on a transient replay error.
			return SpotObservation{}, fmt.Errorf("%w: busy", ErrSpotReplayUnavailable)
		}
		if call >= 3 {
			// Deliver a mismatched top-k on the next lease.
			steps := cloneTopKSteps(r.Expected)
			for i := range steps {
				steps[i].Tokens[0] += 1000
			}
			return SpotObservation{ReplayDonor: "donor-replay", TopK: steps}, nil
		}
		return SpotObservation{ReplayDonor: "donor-replay", TopK: cloneTopKSteps(r.Expected)}, nil
	}
	var runtime *SpotRuntime
	runtime, err := NewSpotRuntime(SpotRuntimeConfig{
		Policy: SpotPolicy{StepPct: 50, NewDonorLeases: 1, MaxSampledSteps: 4},
		StepsFn: func(n uint64) (uint64, error) {
			counter++
			return (counter - 1) % n, nil
		},
		Replay: replay,
		OnResult: func(res SpotResult) {
			if n := runtime.Stats().Active; n != 0 {
				t.Errorf("%d jobs active when the result was reported", n)
			}
			results <- res
		},
		QueueSize: 8, MaxAttempts: 2, Timeout: 2 * time.Second, Tolerance: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()

	// Lease 1 is a new donor's full lease: all 4 steps checked.
	a1, err := runtime.Submit(testSpotCandidate(t, donorID, lease1, 4))
	if err != nil || !a1.FullLease || !a1.NewDonor {
		t.Fatalf("first assignment = %+v err=%v", a1, err)
	}
	res1 := <-results
	if res1.Outcome != "passed" || res1.Attempts != 2 || res1.CheckedSteps != 4 || !res1.FullLease ||
		res1.ReplayDonor != "donor-replay" || res1.Donor != donorID || res1.Lease != lease1 {
		t.Fatalf("first result = %+v", res1)
	}
	// Result metadata must not contain prompt token values or token/logprob lists.
	rawRes, _ := json.Marshal(res1)
	for _, needle := range []string{"3405691582", "4277009102", "cafebabe", "feedface", "1000,200"} {
		if strings.Contains(strings.ToLower(string(rawRes)), needle) {
			t.Fatalf("spot result leaked sensitive data %q: %s", needle, rawRes)
		}
	}
	// Lease 2 samples 50% (2 of 4 steps) and fails comparison without retry.
	// Reset call counter semantics: replayCalls currently 1 (retry was call 2? no,
	// first lease retried: call 1 error -> call 2 success, so next call is 3).
	a2, err := runtime.Submit(testSpotCandidate(t, donorID, lease2, 4))
	if err != nil || a2.FullLease || a2.NewDonor || len(a2.Sampled) != 2 {
		t.Fatalf("second assignment = %+v err=%v", a2, err)
	}
	res2 := <-results
	if res2.Outcome != "failed" || res2.Reason != "top_token_mismatch" || res2.CheckedSteps != 0 || res2.Attempts != 1 || res2.FullLease {
		t.Fatalf("second result = %+v", res2)
	}
	stats := runtime.Stats()
	if stats.Scheduled != 2 || stats.Passed != 1 || stats.Failed != 1 || stats.Errors != 0 || stats.Dropped != 0 || stats.Queued != 0 || stats.Active != 0 {
		t.Fatalf("runtime stats = %+v", stats)
	}
	resultsList := runtime.Results(10)
	if len(resultsList) != 2 || resultsList[0].Lease != lease2 || resultsList[1].Lease != lease1 {
		t.Fatalf("results list = %+v", resultsList)
	}

	// Missing assigned top-k data is rejected without enqueueing.
	missing := testSpotCandidate(t, donorID, "lease-"+strings.Repeat("c", 32), 4)
	missing.Expected = missing.Expected[:2]
	if _, err := runtime.Submit(missing); !errors.Is(err, ErrSpotNoReplayData) {
		t.Fatalf("missing topk error = %v", err)
	}
	if got := runtime.Stats().NoData; got != 1 {
		t.Fatalf("NoData = %d, want 1", got)
	}
}

func TestSpotRuntimeReplayErrorsFailClosedAndClassifyReasons(t *testing.T) {
	_, _, donorID := testKey(t)
	lease := "lease-" + strings.Repeat("a", 32)
	results := make(chan SpotResult, 2)
	runtime, err := NewSpotRuntime(SpotRuntimeConfig{
		Policy: SpotPolicy{NewDonorLeases: 1},
		Replay: func(ctx context.Context, r SpotReplay) (SpotObservation, error) {
			return SpotObservation{}, fmt.Errorf("%w: no alternate donor", ErrSpotReplayUnavailable)
		},
		OnResult:    func(res SpotResult) { results <- res },
		MaxAttempts: 1, Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	if _, err := runtime.Submit(testSpotCandidate(t, donorID, lease, 3)); err != nil {
		t.Fatal(err)
	}
	res := <-results
	if res.Outcome != "error" || res.Reason != "replay_unavailable" || res.ReplayDonor != "" || res.Attempts != 1 {
		t.Fatalf("replay error result = %+v", res)
	}
	if stats := runtime.Stats(); stats.Errors != 1 || stats.Failed != 0 || stats.Passed != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	// Replaying invalid top-k (duplicate token) fails closed as error, not pass.
	badRuntime, err := NewSpotRuntime(SpotRuntimeConfig{
		Policy: SpotPolicy{NewDonorLeases: 1},
		Replay: func(ctx context.Context, r SpotReplay) (SpotObservation, error) {
			return SpotObservation{TopK: []TopKStep{{Step: 0, Tokens: []uint64{1, 1}, Logprobs: []int64{-1, -2}}}}, nil
		},
		OnResult:    func(res SpotResult) { results <- res },
		MaxAttempts: 1, Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer badRuntime.Close()
	if _, err := badRuntime.Submit(testSpotCandidate(t, donorID, "lease-"+strings.Repeat("d", 32), 1)); err != nil {
		t.Fatal(err)
	}
	badRes := <-results
	if badRes.Outcome != "error" || badRes.Reason != "invalid_replay_logprobs" {
		t.Fatalf("invalid replay result = %+v", badRes)
	}
}

func TestSpotRuntimeQueueBoundsCloseAndWipe(t *testing.T) {
	_, _, donorID := testKey(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var seenPrompts [][]uint64
	var seenMu sync.Mutex
	runtime, err := NewSpotRuntime(SpotRuntimeConfig{
		Policy: SpotPolicy{NewDonorLeases: 10},
		Replay: func(ctx context.Context, r SpotReplay) (SpotObservation, error) {
			seenMu.Lock()
			seenPrompts = append(seenPrompts, append([]uint64(nil), r.PromptTokens...))
			seenMu.Unlock()
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
				return SpotObservation{TopK: cloneTopKSteps(r.Expected)}, nil
			case <-ctx.Done():
				return SpotObservation{}, ctx.Err()
			}
		},
		QueueSize: 1, MaxAttempts: 1, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Fill the active slot and the single queued slot, then verify rejection.
	if _, err := runtime.Submit(testSpotCandidate(t, donorID, "lease-"+strings.Repeat("1", 32), 2)); err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err := runtime.Submit(testSpotCandidate(t, donorID, "lease-"+strings.Repeat("2", 32), 2)); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Submit(testSpotCandidate(t, donorID, "lease-"+strings.Repeat("3", 32), 2)); !errors.Is(err, ErrSpotQueueFull) {
		t.Fatalf("queue full error = %v", err)
	}
	if stats := runtime.Stats(); stats.Dropped != 1 || stats.Queued != 1 || stats.Active != 1 {
		t.Fatalf("queue stats = %+v", stats)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if stats := runtime.Stats(); stats.Scheduled == 2 && stats.Passed == 2 && stats.Queued == 0 && stats.Active == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if stats := runtime.Stats(); stats.Passed != 2 {
		t.Fatalf("expected both queued replay jobs to finish, stats = %+v", stats)
	}
	runtime.Close()
	if _, err := runtime.Submit(testSpotCandidate(t, donorID, "lease-"+strings.Repeat("4", 32), 2)); !errors.Is(err, ErrSpotClosed) {
		t.Fatalf("closed submit error = %v", err)
	}
	// Closing a runtime with a queued job wipes its withheld replay data.
	block := make(chan struct{})
	slow, err := NewSpotRuntime(SpotRuntimeConfig{
		Policy: SpotPolicy{NewDonorLeases: 10},
		Replay: func(ctx context.Context, r SpotReplay) (SpotObservation, error) {
			<-block
			return SpotObservation{}, nil
		},
		QueueSize: 1, MaxAttempts: 1, Timeout: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slow.Submit(testSpotCandidate(t, donorID, "lease-"+strings.Repeat("5", 32), 2)); err != nil {
		t.Fatal(err)
	}
	// Give the worker a moment to take the first job, then queue a second.
	time.Sleep(20 * time.Millisecond)
	if _, err := slow.Submit(testSpotCandidate(t, donorID, "lease-"+strings.Repeat("6", 32), 2)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { slow.Close(); close(done) }()
	// Active replay is blocked ignoring ctx; release so Close can finish.
	close(block)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not finish")
	}
	if stats := slow.Stats(); stats.Queued != 0 || stats.Active != 0 {
		t.Fatalf("closed runtime stats = %+v", stats)
	}
	seenMu.Lock()
	defer seenMu.Unlock()
	for _, p := range seenPrompts {
		if len(p) != 3 || p[0] != 0xCAFEBABE {
			t.Fatalf("replay saw wrong prompt tokens: %v", p)
		}
	}
	// Directly verify zeroing helpers wipe withheld slices in place.
	job := &spotJob{
		candidate: SpotCandidate{PromptTokens: []uint64{0xCAFEBABE, 1}},
		expected:  []TopKStep{{Step: 0, Tokens: []uint64{11, 22}, Logprobs: []int64{-1, -2}}},
	}
	tokensRef := job.expected[0].Tokens
	logRef := job.expected[0].Logprobs
	zeroSpotJob(job)
	if job.candidate.PromptTokens != nil || job.expected != nil {
		t.Fatal("zeroSpotJob did not clear sensitive slices")
	}
	for _, v := range tokensRef {
		if v != 0 {
			t.Fatal("zeroSpotJob did not wipe token values in place")
		}
	}
	for _, v := range logRef {
		if v != 0 {
			t.Fatal("zeroSpotJob did not wipe logprob values in place")
		}
	}
	_ = identity.NodeID
}

func TestSpotRuntimeInvalidConfigAndInput(t *testing.T) {
	replay := func(context.Context, SpotReplay) (SpotObservation, error) { return SpotObservation{}, nil }
	for name, cfg := range map[string]SpotRuntimeConfig{
		"missing replay": {},
		"bad queue":      {Replay: replay, QueueSize: -1},
		"huge queue":     {Replay: replay, QueueSize: MaxSpotQueueSize + 1},
		"bad attempts":   {Replay: replay, MaxAttempts: -1},
		"bad timeout":    {Replay: replay, Timeout: time.Nanosecond},
		"huge timeout":   {Replay: replay, Timeout: MaxSpotJobTimeout + time.Second},
		"bad tolerance":  {Replay: replay, Tolerance: -1},
	} {
		if _, err := NewSpotRuntime(cfg); !errors.Is(err, ErrSpotRuntimeConfig) {
			t.Fatalf("%s error = %v", name, err)
		}
	}
	runtime, err := NewSpotRuntime(SpotRuntimeConfig{Replay: replay})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	_, _, donorID := testKey(t)
	base := testSpotCandidate(t, donorID, "lease-"+strings.Repeat("a", 32), 1)
	badCases := map[string]func(*SpotCandidate){
		"bad manifest":          func(c *SpotCandidate) { c.Manifest = "bad" },
		"bad template":          func(c *SpotCandidate) { c.TemplateHash = "bad" },
		"bad stage":             func(c *SpotCandidate) { c.Stage = "bad stage!" },
		"bad donor":             func(c *SpotCandidate) { c.Donor = "bad" },
		"bad lease":             func(c *SpotCandidate) { c.Lease = "short" },
		"zero steps":            func(c *SpotCandidate) { c.Steps = 0 },
		"huge steps":            func(c *SpotCandidate) { c.Steps = MaxSpotSteps + 1 },
		"empty prompt":          func(c *SpotCandidate) { c.PromptTokens = nil },
		"huge prompt token":     func(c *SpotCandidate) { c.PromptTokens = []uint64{1 << 33} },
		"zero max tokens":       func(c *SpotCandidate) { c.MaxTokens = 0 },
		"zero deadline":         func(c *SpotCandidate) { c.DeadlineMs = 0 },
		"bad sampling":          func(c *SpotCandidate) { c.Sampling.TemperatureMilli = 10001 },
		"expected out of range": func(c *SpotCandidate) { c.Expected[0].Step = 5 },
		"expected invalid":      func(c *SpotCandidate) { c.Expected[0].Logprobs = nil },
		"duplicate step": func(c *SpotCandidate) {
			c.Expected = append(c.Expected, c.Expected[0])
		},
	}
	for name, mutate := range badCases {
		c := base
		c.Expected = cloneTopKSteps(base.Expected)
		mutate(&c)
		if _, err := runtime.Submit(c); err == nil {
			t.Fatalf("accepted invalid candidate %s", name)
		}
	}
	if stats := runtime.Stats(); stats.Scheduled != 0 {
		t.Fatalf("invalid candidates scheduled: %+v", stats)
	}
	_ = identity.NodeID
}

// A replay donor that cannot supply top-k for a sampled step gives no
// evidence against the original donor: the check is an error, not a
// failure that voids the lease.
func TestSpotRuntimeMissingReplayLogprobsIsNotAFailure(t *testing.T) {
	_, _, donorID := testKey(t)
	results := make(chan SpotResult, 2)
	runtime, err := NewSpotRuntime(SpotRuntimeConfig{
		Policy: SpotPolicy{StepPct: 50, NewDonorLeases: 1, MaxSampledSteps: 4},
		Replay: func(ctx context.Context, r SpotReplay) (SpotObservation, error) {
			steps := cloneTopKSteps(r.Expected)
			return SpotObservation{ReplayDonor: "donor-replay", TopK: steps[:len(steps)-1]}, nil
		},
		OnResult:  func(res SpotResult) { results <- res },
		QueueSize: 2, MaxAttempts: 1, Timeout: 2 * time.Second, Tolerance: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	if _, err := runtime.Submit(testSpotCandidate(t, donorID, "lease-"+strings.Repeat("d", 32), 4)); err != nil {
		t.Fatal(err)
	}
	res := <-results
	if res.Outcome == "failed" || res.Outcome != "error" || res.Reason != "missing_replay_logprobs" {
		t.Fatalf("result = %+v, want an error outcome, not a failure", res)
	}
}
