package audit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/privacy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	DefaultStageSpotLeasePct   = 2
	DefaultStageSpotNewLeases  = 20
	DefaultStageSpotQueueSize  = 16
	MaxStageSpotQueueSize      = 512
	DefaultStageSpotJobTimeout = 30 * time.Second
	MaxStageSpotJobTimeout     = 10 * time.Minute
	DefaultStageSpotAttempts   = 2
	MaxStageSpotAttempts       = 8
	maxStageSpotLeaseCounters  = 4096
)

var (
	stageSpotStageRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	stageSpotHashRE  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

var (
	ErrStageSpotConfig        = errors.New("audit: invalid stage spot-check runtime config")
	ErrStageSpotInvalidInput  = errors.New("audit: invalid stage spot-check input")
	ErrStageSpotClosed        = errors.New("audit: stage spot-check runtime closed")
	ErrStageSpotQueueFull     = errors.New("audit: stage spot-check queue full")
	ErrStageSpotReplayUnavail = errors.New("audit: stage spot-check replay unavailable")
)

// StageSpotCandidate is one completed pipeline stage lease offered for
// hidden-state/logit spot checking. Inputs and Expected live only in memory
// until replay completes and are wiped afterwards.
type StageSpotCandidate struct {
	Manifest         string
	Stage            string
	Donor            string
	Lease            string
	ContextLen       uint64
	DeadlineMs       uint64
	InputSpecDigest  string
	OutputSpecDigest string
	Inputs           []sharedproto.StageTensor
	Expected         []sharedproto.StageTensor
}

// StageSpotReplay is the in-memory replay view handed to the replay callback.
type StageSpotReplay struct {
	Manifest         string
	Stage            string
	Donor            string
	Lease            string
	ContextLen       uint64
	DeadlineMs       uint64
	InputSpecDigest  string
	OutputSpecDigest string
	Inputs           []sharedproto.StageTensor
	Expected         []sharedproto.StageTensor
}

// StageSpotObservation is the replay donor's outputs; it is compared in memory
// and never persisted.
type StageSpotObservation struct {
	ReplayDonor string
	Outputs     []sharedproto.StageTensor
}

// StageSpotComparison is the metadata-only output comparison result.
type StageSpotComparison struct {
	Passed         bool
	CheckedTensors uint64
	MinCosine      float64
	Reason         string
}

// StageSpotAssignment reports whether a stage lease was sampled.
type StageSpotAssignment struct {
	Donor    string `json:"donor"`
	Lease    string `json:"lease"`
	Sampled  bool   `json:"sampled"`
	NewDonor bool   `json:"newDonor"`
}

// StageSpotResult is the metadata-only outcome of one stage spot check.
type StageSpotResult struct {
	Manifest       string  `json:"manifest,omitempty"`
	Stage          string  `json:"stage,omitempty"`
	Donor          string  `json:"donor"`
	Lease          string  `json:"lease"`
	ReplayDonor    string  `json:"replayDonor,omitempty"`
	NewDonor       bool    `json:"newDonor"`
	Outcome        string  `json:"outcome"` // passed | failed | error
	Reason         string  `json:"reason,omitempty"`
	CheckedTensors uint64  `json:"checkedTensors"`
	MinCosine      float64 `json:"minCosine,omitempty"`
	Attempts       int     `json:"attempts"`
	DurationMs     int64   `json:"durationMs"`
	TimeMs         int64   `json:"timeMs"`
}

// StageSpotStats is the metadata-only runtime count summary.
type StageSpotStats struct {
	Scheduled uint64 `json:"scheduled"`
	Passed    uint64 `json:"passed"`
	Failed    uint64 `json:"failed"`
	Errors    uint64 `json:"errors"`
	Dropped   uint64 `json:"dropped"`
	Skipped   uint64 `json:"skipped"`
	Queued    uint64 `json:"queued"`
	Active    uint64 `json:"active"`
}

// StageSpotRuntimeConfig configures the bounded stage hidden-state spot-check
// scheduler and single-worker replay/compare loop.
type StageSpotRuntimeConfig struct {
	LeasePct       int
	NewDonorLeases uint64
	// SampleFn optionally supplies a deterministic uniform value in [0,n);
	// nil uses crypto/rand.
	SampleFn    func(n uint64) (uint64, error)
	Replay      func(context.Context, StageSpotReplay) (StageSpotObservation, error)
	OnResult    func(StageSpotResult)
	QueueSize   int
	MaxAttempts int
	Timeout     time.Duration
	RetryDelay  time.Duration
	Now         func() time.Time
	CosineMin   float64
}

type stageSpotJob struct {
	candidate StageSpotCandidate
	expected  []sharedproto.StageTensor
	newDonor  bool
}

// StageSpotRuntime is a bounded in-memory stage spot-check scheduler and
// single-worker replay/compare loop.
type StageSpotRuntime struct {
	mu        sync.Mutex
	replay    func(context.Context, StageSpotReplay) (StageSpotObservation, error)
	onResult  func(StageSpotResult)
	sample    func(uint64) (uint64, error)
	now       func() time.Time
	jobs      chan *stageSpotJob
	ctx       context.Context
	cancel    context.CancelFunc
	closed    bool
	wg        sync.WaitGroup
	closeOnce sync.Once

	leasePct       int
	newDonorLeases uint64
	maxAttempts    int
	timeout        time.Duration
	retryDelay     time.Duration
	cosineMin      float64

	leaseCounts map[string]uint64
	results     []StageSpotResult
	stats       StageSpotStats
	active      uint64
}

func defaultStageSample(n uint64) (uint64, error) {
	if n == 0 || n > uint64(^uint64(0)>>1) {
		return 0, ErrSampling
	}
	v, err := rand.Int(rand.Reader, new(big.Int).SetUint64(n))
	if err != nil {
		return 0, err
	}
	return v.Uint64(), nil
}

// NewStageSpotRuntime validates config, starts one worker and returns the
// runtime. Close must be called to cancel/wipe queued data.
func NewStageSpotRuntime(cfg StageSpotRuntimeConfig) (*StageSpotRuntime, error) {
	if cfg.Replay == nil {
		return nil, fmt.Errorf("%w: replay callback required", ErrStageSpotConfig)
	}
	pct := cfg.LeasePct
	if pct == 0 {
		pct = DefaultStageSpotLeasePct
	}
	if pct < 1 || pct > 100 {
		return nil, fmt.Errorf("%w: invalid lease percentage", ErrStageSpotConfig)
	}
	newLeases := cfg.NewDonorLeases
	if newLeases == 0 {
		newLeases = DefaultStageSpotNewLeases
	}
	if newLeases > 1<<20 {
		return nil, fmt.Errorf("%w: invalid new donor leases", ErrStageSpotConfig)
	}
	queueSize := cfg.QueueSize
	if queueSize == 0 {
		queueSize = DefaultStageSpotQueueSize
	}
	if queueSize < 1 || queueSize > MaxStageSpotQueueSize {
		return nil, fmt.Errorf("%w: invalid queue size", ErrStageSpotConfig)
	}
	attempts := cfg.MaxAttempts
	if attempts == 0 {
		attempts = DefaultStageSpotAttempts
	}
	if attempts < 1 || attempts > MaxStageSpotAttempts {
		return nil, fmt.Errorf("%w: invalid max attempts", ErrStageSpotConfig)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultStageSpotJobTimeout
	}
	if timeout < time.Millisecond || timeout > MaxStageSpotJobTimeout {
		return nil, fmt.Errorf("%w: invalid job timeout", ErrStageSpotConfig)
	}
	retryDelay := cfg.RetryDelay
	if retryDelay == 0 {
		retryDelay = DefaultSpotRetryDelay
	}
	if retryDelay < 0 || retryDelay > time.Minute {
		return nil, fmt.Errorf("%w: invalid retry delay", ErrStageSpotConfig)
	}
	cosineMin := cfg.CosineMin
	if cosineMin == 0 {
		cosineMin = SpotCheckCosineMin
	}
	if math.IsNaN(cosineMin) || cosineMin <= 0 || cosineMin > 1 {
		return nil, fmt.Errorf("%w: invalid cosine threshold", ErrStageSpotConfig)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	sample := cfg.SampleFn
	if sample == nil {
		sample = defaultStageSample
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &StageSpotRuntime{
		replay: cfg.Replay, onResult: cfg.OnResult, sample: sample, now: now,
		jobs: make(chan *stageSpotJob, queueSize), ctx: ctx, cancel: cancel,
		leasePct: pct, newDonorLeases: newLeases, maxAttempts: attempts,
		timeout: timeout, retryDelay: retryDelay, cosineMin: cosineMin,
		leaseCounts: map[string]uint64{},
	}
	r.wg.Add(1)
	go r.worker()
	return r, nil
}

func validateStageSpotTensors(tensors []sharedproto.StageTensor) error {
	if len(tensors) == 0 || len(tensors) > sharedproto.MaxStageTensors {
		return ErrStageSpotInvalidInput
	}
	seen := map[string]bool{}
	total := 0
	for i := range tensors {
		t := tensors[i]
		if seen[t.Tensor.Name] {
			return ErrStageSpotInvalidInput
		}
		seen[t.Tensor.Name] = true
		if _, err := sharedproto.ValidateTensorSpec(t.Tensor); err != nil ||
			sharedproto.ValidateStageTensorData(t.Tensor, t.Data) != nil {
			return ErrStageSpotInvalidInput
		}
		total += len(t.Data)
		if total > sharedproto.MaxStageTensorBytes {
			return ErrStageSpotInvalidInput
		}
	}
	return nil
}

func validateStageSpotCandidate(c *StageSpotCandidate) error {
	if c == nil || !manRE.MatchString(c.Manifest) || !stageSpotStageRE.MatchString(c.Stage) ||
		!leaseRE.MatchString(c.Lease) || c.ContextLen == 0 || c.ContextLen > math.MaxUint32 ||
		c.DeadlineMs == 0 || c.DeadlineMs > 10*60*1000 {
		return ErrStageSpotInvalidInput
	}
	if _, err := identity.ParseNodeID(c.Donor); err != nil {
		return ErrStageSpotInvalidInput
	}
	if c.InputSpecDigest != "" && !stageSpotHashRE.MatchString(c.InputSpecDigest) {
		return ErrStageSpotInvalidInput
	}
	if c.OutputSpecDigest != "" && !stageSpotHashRE.MatchString(c.OutputSpecDigest) {
		return ErrStageSpotInvalidInput
	}
	if validateStageSpotTensors(c.Inputs) != nil || validateStageSpotTensors(c.Expected) != nil {
		return ErrStageSpotInvalidInput
	}
	return nil
}

func cloneStageSpotTensors(tensors []sharedproto.StageTensor) []sharedproto.StageTensor {
	out := make([]sharedproto.StageTensor, len(tensors))
	for i := range tensors {
		out[i] = sharedproto.StageTensor{
			Tensor: sharedproto.TensorSpec{
				Name: tensors[i].Tensor.Name, DType: tensors[i].Tensor.DType,
				Shape: append([]uint64(nil), tensors[i].Tensor.Shape...),
			},
			Data: append([]byte(nil), tensors[i].Data...),
		}
	}
	return out
}

func zeroStageSpotTensors(tensors []sharedproto.StageTensor) {
	for i := range tensors {
		privacy.Zero(tensors[i].Data)
		tensors[i].Data = nil
		tensors[i].Tensor.Shape = nil
	}
}

func zeroStageSpotJob(job *stageSpotJob) {
	if job == nil {
		return
	}
	zeroStageSpotTensors(job.candidate.Inputs)
	zeroStageSpotTensors(job.expected)
	job.candidate.Inputs = nil
	job.expected = nil
}

func zeroStageSpotReplay(view *StageSpotReplay) {
	if view == nil {
		return
	}
	zeroStageSpotTensors(view.Inputs)
	zeroStageSpotTensors(view.Expected)
	view.Inputs = nil
	view.Expected = nil
}

// Submit validates one completed stage lease, samples it by donor lease
// number/percentage and enqueues a bounded replay job. Inputs/Expected are
// copied into the in-memory queue only.
func (r *StageSpotRuntime) Submit(c StageSpotCandidate) (StageSpotAssignment, error) {
	assignment := StageSpotAssignment{Donor: c.Donor, Lease: c.Lease}
	if r == nil {
		return assignment, ErrStageSpotClosed
	}
	if err := validateStageSpotCandidate(&c); err != nil {
		return assignment, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return assignment, ErrStageSpotClosed
	}
	leaseNo := r.leaseCounts[c.Donor] + 1
	if _, ok := r.leaseCounts[c.Donor]; !ok && len(r.leaseCounts) >= maxStageSpotLeaseCounters {
		for k := range r.leaseCounts {
			delete(r.leaseCounts, k)
			break
		}
	}
	r.leaseCounts[c.Donor] = leaseNo
	assignment.NewDonor = leaseNo <= r.newDonorLeases
	assignment.Sampled = assignment.NewDonor
	if !assignment.Sampled {
		v, err := r.sample(100)
		if err != nil || v >= 100 {
			r.stats.Skipped++
			return assignment, nil
		}
		if int(v) < r.leasePct {
			assignment.Sampled = true
		}
	}
	if !assignment.Sampled {
		r.stats.Skipped++
		return assignment, nil
	}
	job := &stageSpotJob{
		candidate: StageSpotCandidate{
			Manifest: c.Manifest, Stage: c.Stage, Donor: c.Donor, Lease: c.Lease,
			ContextLen: c.ContextLen, DeadlineMs: c.DeadlineMs,
			InputSpecDigest: c.InputSpecDigest, OutputSpecDigest: c.OutputSpecDigest,
			Inputs: cloneStageSpotTensors(c.Inputs),
		},
		expected: cloneStageSpotTensors(c.Expected),
		newDonor: assignment.NewDonor,
	}
	select {
	case r.jobs <- job:
		r.stats.Scheduled++
		return assignment, nil
	default:
		r.stats.Dropped++
		zeroStageSpotJob(job)
		return assignment, ErrStageSpotQueueFull
	}
}

// Stats returns a metadata-only snapshot.
func (r *StageSpotRuntime) Stats() StageSpotStats {
	if r == nil {
		return StageSpotStats{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.stats
	out.Queued = uint64(len(r.jobs))
	out.Active = r.active
	return out
}

// Results returns up to limit recent stage spot results newest first.
func (r *StageSpotRuntime) Results(limit int) []StageSpotResult {
	if r == nil {
		return []StageSpotResult{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit <= 0 || limit > len(r.results) {
		limit = len(r.results)
	}
	out := make([]StageSpotResult, 0, limit)
	for i := len(r.results) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, r.results[i])
	}
	return out
}

// Close cancels queued/in-flight work, wipes in-memory replay data and waits
// for the worker to exit. It is idempotent.
func (r *StageSpotRuntime) Close() {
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
				zeroStageSpotJob(job)
			default:
				r.wg.Wait()
				return
			}
		}
	})
}

func (r *StageSpotRuntime) worker() {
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
				zeroStageSpotJob(job)
				return
			}
			r.mu.Lock()
			r.active++
			r.mu.Unlock()
			result := r.execute(job)
			zeroStageSpotJob(job)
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

func (r *StageSpotRuntime) execute(job *stageSpotJob) *StageSpotResult {
	started := r.now().UTC()
	var outcome, reason string
	var observation StageSpotObservation
	var comparison StageSpotComparison
	attempts := 0
	for attempts < r.maxAttempts {
		if r.ctx.Err() != nil {
			return nil
		}
		attempts++
		view := StageSpotReplay{
			Manifest: job.candidate.Manifest, Stage: job.candidate.Stage,
			Donor: job.candidate.Donor, Lease: job.candidate.Lease,
			ContextLen: job.candidate.ContextLen, DeadlineMs: job.candidate.DeadlineMs,
			InputSpecDigest: job.candidate.InputSpecDigest, OutputSpecDigest: job.candidate.OutputSpecDigest,
			Inputs:   cloneStageSpotTensors(job.candidate.Inputs),
			Expected: cloneStageSpotTensors(job.expected),
		}
		ctx, cancel := context.WithTimeout(r.ctx, r.timeout)
		obs, err := r.replay(ctx, view)
		cancel()
		zeroStageSpotReplay(&view)
		if err == nil {
			observation = obs
			cmp, cmpErr := CompareStageOutputs(job.expected, obs.Outputs, r.cosineMin)
			if cmpErr != nil {
				outcome, reason = "error", "invalid_stage_spot_output"
			} else if cmp.Passed {
				outcome, reason = "passed", ""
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
	result := StageSpotResult{
		Manifest: job.candidate.Manifest, Stage: job.candidate.Stage,
		Donor: job.candidate.Donor, Lease: job.candidate.Lease,
		ReplayDonor: observation.ReplayDonor, NewDonor: job.newDonor,
		Outcome: outcome, Reason: reason, CheckedTensors: comparison.CheckedTensors,
		MinCosine: comparison.MinCosine, Attempts: attempts, DurationMs: duration,
		TimeMs: finished.UnixMilli(),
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
		r.results = append([]StageSpotResult(nil), r.results[len(r.results)-DefaultSpotResultHistory:]...)
	}
	r.mu.Unlock()
	zeroStageSpotObservation(&observation)
	return &result
}

func stageTensorSpecEqual(a, b sharedproto.TensorSpec) bool {
	if a.Name != b.Name || a.DType != b.DType || len(a.Shape) != len(b.Shape) {
		return false
	}
	for i := range a.Shape {
		if a.Shape[i] != b.Shape[i] {
			return false
		}
	}
	return true
}

func stageFloat16(bits uint16) float64 {
	sign := uint32(bits>>15) << 31
	exp := int32((bits >> 10) & 0x1f)
	mant := uint32(bits) & 0x3ff
	var v float32
	switch exp {
	case 0:
		if mant == 0 {
			v = math.Float32frombits(sign)
		} else {
			for mant&0x400 == 0 {
				mant <<= 1
				exp--
			}
			exp++
			mant &= ^uint32(0x400)
			exp = exp + (127 - 15)
			v = math.Float32frombits(sign | uint32(exp)<<23 | mant<<13)
		}
	case 0x1f:
		v = math.Float32frombits(sign | 0x7f800000 | mant<<13)
	default:
		exp = exp + (127 - 15)
		v = math.Float32frombits(sign | uint32(exp)<<23 | mant<<13)
	}
	return float64(v)
}

func stageFloatAt(data []byte, off int, dtype string) (float64, bool) {
	switch dtype {
	case "f32":
		if off < 0 || off+4 > len(data) {
			return 0, false
		}
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(data[off:]))), true
	case "f16":
		if off < 0 || off+2 > len(data) {
			return 0, false
		}
		return stageFloat16(binary.LittleEndian.Uint16(data[off:])), true
	case "bf16":
		if off < 0 || off+2 > len(data) {
			return 0, false
		}
		return float64(math.Float32frombits(uint32(binary.LittleEndian.Uint16(data[off:])) << 16)), true
	default:
		return 0, false
	}
}

func stageFloatCosine(got, want []byte, dtype string, threshold float64) (float64, string) {
	esize := 2
	if dtype == "f32" {
		esize = 4
	}
	if len(got) == 0 || len(got) != len(want) || len(got)%esize != 0 {
		return 0, "output_spec_mismatch"
	}
	var dot, ng, nw float64
	for off := 0; off < len(got); off += esize {
		g, ok := stageFloatAt(got, off, dtype)
		if !ok {
			return 0, "invalid_output_tensor"
		}
		w, ok := stageFloatAt(want, off, dtype)
		if !ok {
			return 0, "invalid_output_tensor"
		}
		if math.IsNaN(g) || math.IsInf(g, 0) || math.IsNaN(w) || math.IsInf(w, 0) {
			return 0, "nonfinite_hidden_state"
		}
		dot += g * w
		ng += g * g
		nw += w * w
	}
	if ng == 0 || nw == 0 {
		return 0, "zero_hidden_state"
	}
	cos := dot / (math.Sqrt(ng) * math.Sqrt(nw))
	if cos < threshold {
		return cos, "hidden_state_divergence"
	}
	return cos, ""
}

// CompareStageOutputs compares expected and replay output tensors: float
// hidden-state/logit tensors must have cosine similarity >= cosineMin (finite,
// nonzero vectors), and all other tensors must match byte-for-byte.
func CompareStageOutputs(expected, got []sharedproto.StageTensor, cosineMin float64) (StageSpotComparison, error) {
	if math.IsNaN(cosineMin) || cosineMin <= 0 || cosineMin > 1 {
		return StageSpotComparison{}, ErrComparison
	}
	if len(expected) == 0 || len(expected) > sharedproto.MaxStageTensors {
		return StageSpotComparison{}, ErrComparison
	}
	for i := range expected {
		if _, err := sharedproto.ValidateTensorSpec(expected[i].Tensor); err != nil ||
			sharedproto.ValidateStageTensorData(expected[i].Tensor, expected[i].Data) != nil {
			return StageSpotComparison{}, ErrComparison
		}
	}
	gotByName := make(map[string]sharedproto.StageTensor, len(got))
	for i := range got {
		if _, err := sharedproto.ValidateTensorSpec(got[i].Tensor); err != nil ||
			sharedproto.ValidateStageTensorData(got[i].Tensor, got[i].Data) != nil {
			return StageSpotComparison{Passed: false, Reason: "invalid_output_tensor"}, nil
		}
		if _, dup := gotByName[got[i].Tensor.Name]; dup {
			return StageSpotComparison{Passed: false, Reason: "output_set_mismatch"}, nil
		}
		gotByName[got[i].Tensor.Name] = got[i]
	}
	if len(gotByName) != len(expected) {
		return StageSpotComparison{Passed: false, Reason: "output_set_mismatch"}, nil
	}
	cmp := StageSpotComparison{Passed: true}
	minCos := math.Inf(1)
	haveCosine := false
	for i := range expected {
		exp := expected[i]
		act, ok := gotByName[exp.Tensor.Name]
		if !ok {
			return StageSpotComparison{Passed: false, Reason: "output_set_mismatch"}, nil
		}
		if !stageTensorSpecEqual(exp.Tensor, act.Tensor) {
			return StageSpotComparison{Passed: false, CheckedTensors: cmp.CheckedTensors + 1, Reason: "output_spec_mismatch"}, nil
		}
		switch exp.Tensor.DType {
		case "f16", "bf16", "f32":
			cos, reason := stageFloatCosine(act.Data, exp.Data, exp.Tensor.DType, cosineMin)
			if reason != "" {
				// Do not expose min cosine for failed vectors except computed cosine.
				if reason == "hidden_state_divergence" {
					cmp.MinCosine = cos
				}
				cmp.Passed = false
				cmp.CheckedTensors++
				cmp.Reason = reason
				return cmp, nil
			}
			haveCosine = true
			if cos < minCos {
				minCos = cos
			}
		default:
			if !bytes.Equal(act.Data, exp.Data) {
				return StageSpotComparison{Passed: false, CheckedTensors: cmp.CheckedTensors + 1, Reason: "output_mismatch"}, nil
			}
		}
		cmp.CheckedTensors++
	}
	if haveCosine {
		cmp.MinCosine = minCos
	}
	return cmp, nil
}

func zeroStageSpotObservation(obs *StageSpotObservation) {
	if obs == nil {
		return
	}
	zeroStageSpotTensors(obs.Outputs)
	obs.Outputs = nil
}
