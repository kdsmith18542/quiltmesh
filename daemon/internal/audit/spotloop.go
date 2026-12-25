package audit

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/privacy"
)

const (
	DefaultSpotQueueSize      = 32
	DefaultSpotMaxAttempts    = 2
	DefaultSpotJobTimeout     = 30 * time.Second
	DefaultSpotRetryDelay     = 50 * time.Millisecond
	DefaultSpotResultHistory  = 256
	DefaultSpotLogprobDelta   = int64(50_000) // 0.05 in fixed-point 1e6 logprob units
	MaxSpotPromptTokens       = 8192
	MaxSpotSteps              = 8192
	MaxSpotExpectedEntries    = MaxSpotSteps
	MaxSpotCompareSteps       = 1 << 20
	MaxSpotQueueSize          = 1024
	MaxSpotAttempts           = 8
	MaxSpotJobTimeout         = 10 * time.Minute
	maxSpotDonorLeaseCounters = 4096
	maxSpotTokensPerEntry     = 64
	minSpotLogprob            = -1_000_000
	maxSpotLogprob            = 1_000_000
)

var (
	manRE   = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	stageRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

var (
	ErrSpotRuntimeConfig     = errors.New("audit: invalid spot-check runtime config")
	ErrSpotInvalidInput      = errors.New("audit: invalid spot-check input")
	ErrSpotNoReplayData      = errors.New("audit: spot-check replay data unavailable")
	ErrSpotQueueFull         = errors.New("audit: spot-check queue full")
	ErrSpotClosed            = errors.New("audit: spot-check runtime closed")
	ErrSpotReplayUnavailable = errors.New("audit: spot-check replay unavailable")
)

// TopKStep is one step's ranked top-k tokens with fixed-point logprobs. It is
// sensitive output metadata while a spot check is pending: it is held only in
// memory and wiped when the replay completes.
type TopKStep struct {
	Step     uint64
	Tokens   []uint64
	Logprobs []int64
}

// SpotSampling carries the fixed sampling parameters needed to replay one
// whole-model request.
type SpotSampling struct {
	TemperatureMilli uint64
	TopPMilli        uint64
	TopK             uint64
	Seed             uint64
}

// SpotCandidate is the runtime input for one completed lease's spot-check
// assignment. PromptTokens and Expected are withheld requester data and are
// copied only into the in-memory auditor queue, never persisted or logged.
type SpotCandidate struct {
	Manifest     string
	TemplateHash string
	Stage        string
	Donor        string
	Lease        string
	Steps        uint64
	PromptTokens []uint64
	MaxTokens    uint64
	MaxContext   uint64
	DeadlineMs   uint64
	Sampling     SpotSampling
	Expected     []TopKStep
}

// SpotReplay is the in-memory replay view handed to the configured replay
// callback. PromptTokens and Expected are wiped immediately after the callback
// returns; callbacks must not retain or persist them.
type SpotReplay struct {
	Assignment   SpotAssignment
	Request      AuditRequest
	Manifest     string
	TemplateHash string
	Stage        string
	MaxTokens    uint64
	MaxContext   uint64
	DeadlineMs   uint64
	Sampling     SpotSampling
	PromptTokens []uint64
	Expected     []TopKStep
}

// SpotObservation is the metadata-only replay result returned by the replay
// callback (top-k logprobs are compared in memory and not persisted).
type SpotObservation struct {
	ReplayDonor string
	TopK        []TopKStep
}

// SpotComparison is the bounded divergence comparison result.
type SpotComparison struct {
	Passed       bool
	CheckedSteps uint64
	MaxDelta     int64
	Reason       string
}

// SpotResult is the metadata-only outcome of one spot-check replay attempt.
type SpotResult struct {
	Manifest        string `json:"manifest,omitempty"`
	Stage           string `json:"stage,omitempty"`
	Donor           string `json:"donor"`
	Lease           string `json:"lease"`
	Steps           uint64 `json:"steps"`
	CheckedSteps    uint64 `json:"checkedSteps"`
	ReplayDonor     string `json:"replayDonor,omitempty"`
	NewDonor        bool   `json:"newDonor"`
	FullLease       bool   `json:"fullLease"`
	Outcome         string `json:"outcome"` // passed | failed | error
	Reason          string `json:"reason,omitempty"`
	MaxLogprobDelta int64  `json:"maxLogprobDelta,omitempty"`
	Attempts        int    `json:"attempts"`
	DurationMs      int64  `json:"durationMs"`
	TimeMs          int64  `json:"timeMs"`
}

// SpotStats is the metadata-only runtime count summary.
type SpotStats struct {
	Scheduled uint64 `json:"scheduled"`
	Passed    uint64 `json:"passed"`
	Failed    uint64 `json:"failed"`
	Errors    uint64 `json:"errors"`
	Dropped   uint64 `json:"dropped"`
	NoData    uint64 `json:"noData"`
	Queued    uint64 `json:"queued"`
	Active    uint64 `json:"active"`
}

// SpotRuntimeConfig configures the bounded spot-check scheduler/auditor loop.
type SpotRuntimeConfig struct {
	Policy      SpotPolicy
	StepsFn     func(n uint64) (uint64, error)
	Replay      func(context.Context, SpotReplay) (SpotObservation, error)
	OnResult    func(SpotResult)
	QueueSize   int
	MaxAttempts int
	Timeout     time.Duration
	RetryDelay  time.Duration
	Tolerance   int64
	Now         func() time.Time
}

type spotJob struct {
	candidate  SpotCandidate
	assignment SpotAssignment
	request    AuditRequest
	expected   []TopKStep
}

// SpotRuntime is a bounded in-memory spot-check scheduler and single-worker
// replay/auditor loop. Queue entries carry metadata plus withheld replay data
// only in memory; results and stats never contain prompts, token values or
// logprobs.
type SpotRuntime struct {
	mu        sync.Mutex
	sched     *SpotScheduler
	replay    func(context.Context, SpotReplay) (SpotObservation, error)
	onResult  func(SpotResult)
	now       func() time.Time
	jobs      chan *spotJob
	ctx       context.Context
	cancel    context.CancelFunc
	closed    bool
	wg        sync.WaitGroup
	closeOnce sync.Once

	maxAttempts int
	timeout     time.Duration
	retryDelay  time.Duration
	tolerance   int64

	leaseCounts map[string]uint64
	results     []SpotResult
	stats       SpotStats
	active      uint64
}

// NewSpotRuntime validates config, starts one auditor worker and returns the
// runtime. Close must be called to cancel in-flight replays and wipe queued
// withheld data.
func NewSpotRuntime(cfg SpotRuntimeConfig) (*SpotRuntime, error) {
	if cfg.Replay == nil {
		return nil, fmt.Errorf("%w: replay callback required", ErrSpotRuntimeConfig)
	}
	sched, err := NewSpotScheduler(SpotConfig{Policy: cfg.Policy, StepsFn: cfg.StepsFn})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSpotRuntimeConfig, err)
	}
	queueSize := cfg.QueueSize
	if queueSize == 0 {
		queueSize = DefaultSpotQueueSize
	}
	if queueSize < 1 || queueSize > MaxSpotQueueSize {
		return nil, fmt.Errorf("%w: invalid queue size", ErrSpotRuntimeConfig)
	}
	attempts := cfg.MaxAttempts
	if attempts == 0 {
		attempts = DefaultSpotMaxAttempts
	}
	if attempts < 1 || attempts > MaxSpotAttempts {
		return nil, fmt.Errorf("%w: invalid max attempts", ErrSpotRuntimeConfig)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultSpotJobTimeout
	}
	if timeout < time.Millisecond || timeout > MaxSpotJobTimeout {
		return nil, fmt.Errorf("%w: invalid job timeout", ErrSpotRuntimeConfig)
	}
	retryDelay := cfg.RetryDelay
	if retryDelay == 0 {
		retryDelay = DefaultSpotRetryDelay
	}
	if retryDelay < 0 || retryDelay > time.Minute {
		return nil, fmt.Errorf("%w: invalid retry delay", ErrSpotRuntimeConfig)
	}
	tolerance := cfg.Tolerance
	if tolerance == 0 {
		tolerance = DefaultSpotLogprobDelta
	}
	if tolerance < 0 || tolerance > 2*maxSpotLogprob {
		return nil, fmt.Errorf("%w: invalid tolerance", ErrSpotRuntimeConfig)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &SpotRuntime{
		sched: sched, replay: cfg.Replay, onResult: cfg.OnResult, now: now,
		jobs: make(chan *spotJob, queueSize), ctx: ctx, cancel: cancel,
		maxAttempts: attempts, timeout: timeout, retryDelay: retryDelay, tolerance: tolerance,
		leaseCounts: map[string]uint64{},
	}
	r.wg.Add(1)
	go r.worker()
	return r, nil
}

// Submit validates a candidate, assigns spot-check steps using the policy and
// per-donor lease counter, and enqueues a bounded replay job. Missing top-k
// logprobs for assigned steps returns ErrSpotNoReplayData without enqueueing.
func (r *SpotRuntime) Submit(c SpotCandidate) (SpotAssignment, error) {
	if r == nil {
		return SpotAssignment{}, ErrSpotClosed
	}
	if err := validateSpotCandidate(&c); err != nil {
		return SpotAssignment{}, err
	}
	expected, err := indexTopKSteps(c.Expected, c.Steps, MaxSpotExpectedEntries)
	if err != nil {
		return SpotAssignment{}, ErrSpotInvalidInput
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return SpotAssignment{}, ErrSpotClosed
	}
	leaseNo := r.leaseCounts[c.Donor] + 1
	if _, ok := r.leaseCounts[c.Donor]; !ok && len(r.leaseCounts) >= maxSpotDonorLeaseCounters {
		// Bound donor metadata: dropping an old counter safely resets that
		// donor's first-20 audit window conservatively.
		for k := range r.leaseCounts {
			delete(r.leaseCounts, k)
			break
		}
	}
	r.leaseCounts[c.Donor] = leaseNo
	assignment, err := r.sched.Assign(c.Donor, c.Lease, c.Steps, leaseNo)
	if err != nil {
		return SpotAssignment{}, err
	}
	filtered, err := selectExpectedForAssignment(assignment, expected)
	if err != nil {
		r.stats.NoData++
		return assignment, err
	}
	job := &spotJob{
		candidate: SpotCandidate{
			Manifest: c.Manifest, TemplateHash: c.TemplateHash, Stage: c.Stage,
			Donor: c.Donor, Lease: c.Lease, Steps: c.Steps,
			PromptTokens: append([]uint64(nil), c.PromptTokens...),
			MaxTokens:    c.MaxTokens, MaxContext: c.MaxContext, DeadlineMs: c.DeadlineMs,
			Sampling: c.Sampling,
		},
		assignment: cloneSpotAssignment(assignment),
		request: AuditRequest{
			V: RecordVersion, Lease: c.Lease, Donor: c.Donor,
			Manifest: c.Manifest, Stage: c.Stage,
			StepRanges:  append([]Range(nil), assignment.StepRanges...),
			InputDigest: TokenDigest(c.PromptTokens),
		},
		expected: filtered,
	}
	select {
	case r.jobs <- job:
		r.stats.Scheduled++
		return assignment, nil
	default:
		r.stats.Dropped++
		zeroSpotJob(job)
		return assignment, ErrSpotQueueFull
	}
}

// Stats returns a snapshot of metadata-only counts.
func (r *SpotRuntime) Stats() SpotStats {
	if r == nil {
		return SpotStats{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.stats
	out.Queued = uint64(len(r.jobs))
	out.Active = r.active
	return out
}

// Results returns up to limit recent metadata-only results newest first.
func (r *SpotRuntime) Results(limit int) []SpotResult {
	if r == nil {
		return []SpotResult{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit <= 0 || limit > len(r.results) {
		limit = len(r.results)
	}
	out := make([]SpotResult, 0, limit)
	for i := len(r.results) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, r.results[i])
	}
	return out
}

// Close cancels queued/in-flight work, wipes withheld in-memory replay data
// and waits for the worker to exit. It is idempotent.
func (r *SpotRuntime) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.cancel()
		r.mu.Unlock()
		for {
			select {
			case job := <-r.jobs:
				zeroSpotJob(job)
			default:
				r.wg.Wait()
				return
			}
		}
	})
}

func (r *SpotRuntime) worker() {
	defer r.wg.Done()
	for {
		if r.ctx.Err() != nil {
			return
		}
		select {
		case <-r.ctx.Done():
			return
		case job := <-r.jobs:
			if job == nil {
				continue
			}
			if r.ctx.Err() != nil {
				zeroSpotJob(job)
				return
			}
			r.mu.Lock()
			r.active++
			r.mu.Unlock()
			result := r.execute(job)
			zeroSpotJob(job)
			r.mu.Lock()
			if r.active > 0 {
				r.active--
			}
			r.mu.Unlock()
			// Reported last, so that Stats no longer counts the job as active.
			if result != nil && r.onResult != nil {
				r.onResult(*result)
			}
		}
	}
}

func (r *SpotRuntime) execute(job *spotJob) *SpotResult {
	started := r.now().UTC()
	var outcome, reason string
	var observation SpotObservation
	var comparison SpotComparison
	attempts := 0
	for attempts < r.maxAttempts {
		if r.ctx.Err() != nil {
			return nil
		}
		attempts++
		view := SpotReplay{
			Assignment: cloneSpotAssignment(job.assignment),
			Request:    job.request,
			Manifest:   job.candidate.Manifest, TemplateHash: job.candidate.TemplateHash, Stage: job.candidate.Stage,
			MaxTokens: job.candidate.MaxTokens, MaxContext: job.candidate.MaxContext, DeadlineMs: job.candidate.DeadlineMs,
			Sampling:     job.candidate.Sampling,
			PromptTokens: append([]uint64(nil), job.candidate.PromptTokens...),
			Expected:     cloneTopKSteps(job.expected),
		}
		ctx, cancel := context.WithTimeout(r.ctx, r.timeout)
		obs, err := r.replay(ctx, view)
		cancel()
		zeroSpotReplay(&view)
		if err == nil {
			observation = obs
			cmp, cmpErr := CompareTopKWithTolerance(job.expected, obs.TopK, job.assignment.StepRanges, r.tolerance)
			if cmpErr != nil {
				outcome, reason = "error", "invalid_replay_logprobs"
			} else if cmp.Passed {
				outcome, reason = "passed", ""
			} else if cmp.Reason == "missing_replay_logprobs" {
				// The replay donor could not supply top-k for a sampled
				// step (a streamed step without top-k, or its stream ended
				// earlier): no evidence against the original donor.
				outcome, reason = "error", cmp.Reason
			} else {
				outcome, reason = "failed", cmp.Reason
			}
			comparison = cmp
			break
		}
		if r.ctx.Err() != nil {
			return nil
		}
		reason = classifyReplayError(err)
		if attempts < r.maxAttempts && r.retryDelay > 0 {
			select {
			case <-r.ctx.Done():
				return nil
			case <-time.After(r.retryDelay):
			}
		}
	}
	if outcome == "" {
		outcome = "error"
		if reason == "" {
			reason = "replay_error"
		}
	}
	finished := r.now().UTC()
	duration := finished.Sub(started).Milliseconds()
	if duration < 0 {
		duration = 0
	}
	result := SpotResult{
		Manifest: job.candidate.Manifest, Stage: job.candidate.Stage,
		Donor: job.candidate.Donor, Lease: job.candidate.Lease,
		Steps: job.candidate.Steps, CheckedSteps: comparison.CheckedSteps,
		ReplayDonor: observation.ReplayDonor, NewDonor: job.assignment.NewDonor,
		FullLease: job.assignment.FullLease, Outcome: outcome, Reason: reason,
		MaxLogprobDelta: comparison.MaxDelta, Attempts: attempts,
		DurationMs: duration, TimeMs: finished.UnixMilli(),
	}
	r.mu.Lock()
	switch outcome {
	case "passed":
		r.stats.Passed++
	case "failed":
		r.stats.Failed++
	default:
		r.stats.Errors++
	}
	r.results = append(r.results, result)
	if len(r.results) > DefaultSpotResultHistory {
		r.results = append([]SpotResult(nil), r.results[len(r.results)-DefaultSpotResultHistory:]...)
	}
	r.mu.Unlock()
	return &result
}

func classifyReplayError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, ErrSpotReplayUnavailable), errors.Is(err, ErrStageSpotReplayUnavail):
		return "replay_unavailable"
	default:
		return "replay_error"
	}
}

func validateSpotCandidate(c *SpotCandidate) error {
	if c == nil {
		return ErrSpotInvalidInput
	}
	if !manRE.MatchString(c.Manifest) || !hashRE.MatchString(c.TemplateHash) ||
		(c.Stage != "" && !stageRE.MatchString(c.Stage)) ||
		!leaseRE.MatchString(c.Lease) || c.Steps == 0 || c.Steps > MaxSpotSteps {
		return ErrSpotInvalidInput
	}
	if _, err := identity.ParseNodeID(c.Donor); err != nil {
		return ErrSpotInvalidInput
	}
	if len(c.PromptTokens) == 0 || len(c.PromptTokens) > MaxSpotPromptTokens {
		return ErrSpotInvalidInput
	}
	for _, tok := range c.PromptTokens {
		if tok > math.MaxUint32 {
			return ErrSpotInvalidInput
		}
	}
	if c.MaxTokens == 0 || c.MaxTokens > MaxSpotPromptTokens ||
		c.MaxContext == 0 || c.MaxContext > (1<<24) ||
		c.DeadlineMs == 0 || c.DeadlineMs > 10*60*1000 {
		return ErrSpotInvalidInput
	}
	if c.Sampling.TemperatureMilli > 10000 || c.Sampling.TopPMilli > 1000 || c.Sampling.TopK > 10000 {
		return ErrSpotInvalidInput
	}
	return nil
}

func validateTopKStep(entry TopKStep) error {
	if len(entry.Tokens) == 0 || len(entry.Tokens) > maxSpotTokensPerEntry || len(entry.Tokens) != len(entry.Logprobs) {
		return ErrComparison
	}
	seen := make(map[uint64]bool, len(entry.Tokens))
	for i, tok := range entry.Tokens {
		if tok > math.MaxUint32 {
			return ErrComparison
		}
		if seen[tok] {
			return ErrComparison
		}
		seen[tok] = true
		if entry.Logprobs[i] < minSpotLogprob || entry.Logprobs[i] > maxSpotLogprob {
			return ErrComparison
		}
	}
	return nil
}

func indexTopKSteps(entries []TopKStep, steps uint64, maxEntries int) (map[uint64]TopKStep, error) {
	if len(entries) > maxEntries {
		return nil, ErrComparison
	}
	out := make(map[uint64]TopKStep, len(entries))
	for _, e := range entries {
		if e.Step >= steps {
			return nil, ErrComparison
		}
		if err := validateTopKStep(e); err != nil {
			return nil, err
		}
		if _, dup := out[e.Step]; dup {
			return nil, ErrComparison
		}
		out[e.Step] = e
	}
	return out, nil
}

func selectExpectedForAssignment(assignment SpotAssignment, expected map[uint64]TopKStep) ([]TopKStep, error) {
	out := make([]TopKStep, 0)
	if assignment.FullLease {
		if assignment.Steps > MaxSpotExpectedEntries {
			return nil, ErrSpotNoReplayData
		}
		for step := uint64(0); step < assignment.Steps; step++ {
			e, ok := expected[step]
			if !ok {
				return nil, ErrSpotNoReplayData
			}
			out = append(out, cloneTopKStep(e))
		}
		return out, nil
	}
	steps := append([]uint64(nil), assignment.Sampled...)
	sort.Slice(steps, func(i, j int) bool { return steps[i] < steps[j] })
	for _, step := range steps {
		e, ok := expected[step]
		if !ok {
			return nil, ErrSpotNoReplayData
		}
		out = append(out, cloneTopKStep(e))
	}
	return out, nil
}

func cloneTopKStep(e TopKStep) TopKStep {
	return TopKStep{
		Step:     e.Step,
		Tokens:   append([]uint64(nil), e.Tokens...),
		Logprobs: append([]int64(nil), e.Logprobs...),
	}
}

func cloneTopKSteps(entries []TopKStep) []TopKStep {
	out := make([]TopKStep, len(entries))
	for i := range entries {
		out[i] = cloneTopKStep(entries[i])
	}
	return out
}

func cloneSpotAssignment(a SpotAssignment) SpotAssignment {
	out := a
	out.Sampled = append([]uint64(nil), a.Sampled...)
	out.StepRanges = append([]Range(nil), a.StepRanges...)
	return out
}

func zeroTopKStep(e *TopKStep) {
	privacy.ZeroUint64(e.Tokens)
	for i := range e.Logprobs {
		e.Logprobs[i] = 0
	}
	e.Tokens = nil
	e.Logprobs = nil
}

func zeroTopKSteps(entries []TopKStep) {
	for i := range entries {
		zeroTopKStep(&entries[i])
	}
}

func zeroSpotReplay(replay *SpotReplay) {
	if replay == nil {
		return
	}
	privacy.ZeroUint64(replay.PromptTokens)
	replay.PromptTokens = nil
	zeroTopKSteps(replay.Expected)
	replay.Expected = nil
}

func zeroSpotJob(job *spotJob) {
	if job == nil {
		return
	}
	privacy.ZeroUint64(job.candidate.PromptTokens)
	job.candidate.PromptTokens = nil
	zeroTopKSteps(job.expected)
	job.expected = nil
}

// TokenDigest hashes token IDs in big-endian order for metadata-only audit
// requests and receipts.
func TokenDigest(tokens []uint64) string {
	h := sha256.New()
	var buf [8]byte
	for _, tok := range tokens {
		binary.BigEndian.PutUint64(buf[:], tok)
		_, _ = h.Write(buf[:])
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}

// CompareTopK compares expected and replay top-k logprobs on the assigned
// step ranges with the default bounded logprob divergence tolerance.
func CompareTopK(expected, replay []TopKStep, stepRanges []Range) (SpotComparison, error) {
	return CompareTopKWithTolerance(expected, replay, stepRanges, DefaultSpotLogprobDelta)
}

// CompareTopKWithTolerance applies the spot-check rule: every assigned step
// must have top-k entries on both sides, the highest-logprob token must match,
// every expected top-k token must remain present on replay, and each shared
// token's fixed-point logprob may differ by at most tolerance.
func CompareTopKWithTolerance(expected, replay []TopKStep, stepRanges []Range, tolerance int64) (SpotComparison, error) {
	if len(stepRanges) == 0 || len(stepRanges) > 256 || tolerance < 0 || tolerance > 2*maxSpotLogprob {
		return SpotComparison{}, ErrComparison
	}
	var previous uint64
	var total uint64
	for i, r := range stepRanges {
		if r.To <= r.From || r.To > MaxAuditSteps || (i > 0 && r.From < previous) {
			return SpotComparison{}, ErrComparison
		}
		if r.To-r.From > MaxSpotCompareSteps-total {
			return SpotComparison{}, ErrComparison
		}
		total += r.To - r.From
		previous = r.To
	}
	expectedMap, err := indexTopKSteps(expected, MaxAuditSteps, MaxSpotCompareSteps)
	if err != nil {
		return SpotComparison{}, err
	}
	replayMap, err := indexTopKSteps(replay, MaxAuditSteps, MaxSpotCompareSteps)
	if err != nil {
		return SpotComparison{}, err
	}
	var checked uint64
	var maxDelta int64
	for _, rg := range stepRanges {
		for step := rg.From; step < rg.To; step++ {
			exp, ok := expectedMap[step]
			if !ok {
				return SpotComparison{Passed: false, CheckedSteps: checked, MaxDelta: maxDelta, Reason: "missing_expected_logprobs"}, nil
			}
			got, ok := replayMap[step]
			if !ok {
				return SpotComparison{Passed: false, CheckedSteps: checked, MaxDelta: maxDelta, Reason: "missing_replay_logprobs"}, nil
			}
			expMap := tokenLogprobMap(exp)
			gotMap := tokenLogprobMap(got)
			expTop := topToken(exp)
			gotTop := topToken(got)
			if expTop != gotTop {
				return SpotComparison{Passed: false, CheckedSteps: checked, MaxDelta: maxDelta, Reason: "top_token_mismatch"}, nil
			}
			for _, tok := range exp.Tokens {
				gotLP, ok := gotMap[tok]
				if !ok {
					return SpotComparison{Passed: false, CheckedSteps: checked, MaxDelta: maxDelta, Reason: "replay_topk_mismatch"}, nil
				}
				delta := expMap[tok] - gotLP
				if delta < 0 {
					delta = -delta
				}
				if delta > maxDelta {
					maxDelta = delta
				}
				if delta > tolerance {
					return SpotComparison{Passed: false, CheckedSteps: checked, MaxDelta: maxDelta, Reason: "logprob_divergence"}, nil
				}
			}
			checked++
		}
	}
	return SpotComparison{Passed: true, CheckedSteps: checked, MaxDelta: maxDelta}, nil
}

func tokenLogprobMap(entry TopKStep) map[uint64]int64 {
	out := make(map[uint64]int64, len(entry.Tokens))
	for i, tok := range entry.Tokens {
		out[tok] = entry.Logprobs[i]
	}
	return out
}

func topToken(entry TopKStep) uint64 {
	bestIdx := 0
	for i := 1; i < len(entry.Tokens); i++ {
		if entry.Logprobs[i] > entry.Logprobs[bestIdx] ||
			(entry.Logprobs[i] == entry.Logprobs[bestIdx] && entry.Tokens[i] < entry.Tokens[bestIdx]) {
			bestIdx = i
		}
	}
	return entry.Tokens[bestIdx]
}
