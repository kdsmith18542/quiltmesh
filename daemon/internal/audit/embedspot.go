// Embedding spot check (09 §5.3.1, SPEC §10.4): alternate-donor re-embed,
// cosine >= 0.999 (Q8_0 tolerance from S9). Replay vectors stay in memory and
// results are metadata-only — never the input text or the vectors.
package audit

import (
	"context"
	"crypto/rand"
	"errors"
	"math"
	"math/big"
	"sync"
	"time"
)

const (
	DefaultEmbedSpotLeasePct  = 2
	maxEmbedSpotLeaseCounters = 1 << 16
	maxEmbedSpotResults       = 128
)

var (
	ErrEmbedSpotClosed    = errors.New("audit: embed spot runtime closed")
	ErrEmbedSpotQueueFull = errors.New("audit: embed spot queue full")
	ErrEmbedSpotConfig    = errors.New("audit: invalid embed spot config")
	ErrEmbedSpotInput     = errors.New("audit: invalid embed spot input")
)

// EmbedSpotCandidate is one completed embed lease to re-check.
type EmbedSpotCandidate struct {
	Manifest     string
	TemplateHash string
	Donor        string
	Lease        string
	Input        []uint64
	// Expected is the donor's pooled vector (copied into the queue, wiped
	// after the check).
	Expected   []float32
	MaxContext uint64
	DeadlineMs uint64
	OutputDim  int
}

// EmbedSpotReplay is the in-memory view handed to the re-embed callback.
type EmbedSpotReplay struct {
	Manifest     string
	TemplateHash string
	Donor        string
	Input        []uint64
	Expected     []float32
	MaxContext   uint64
	DeadlineMs   uint64
	OutputDim    int
}

// EmbedSpotObservation is the alternate-donor vector (wiped after compare).
type EmbedSpotObservation struct {
	ReplayDonor string
	Vector      []float32
}

// EmbedSpotResult is the metadata-only outcome of one embed spot check.
type EmbedSpotResult struct {
	Manifest    string  `json:"manifest,omitempty"`
	Donor       string  `json:"donor"`
	Lease       string  `json:"lease"`
	ReplayDonor string  `json:"replayDonor,omitempty"`
	NewDonor    bool    `json:"newDonor"`
	Outcome     string  `json:"outcome"` // passed | failed | error
	Reason      string  `json:"reason,omitempty"`
	Dim         int     `json:"dim"`
	Cosine      float64 `json:"cosine,omitempty"`
	Attempts    int     `json:"attempts"`
	DurationMs  int64   `json:"durationMs"`
	TimeMs      int64   `json:"timeMs"`
}

// EmbedSpotStats is the metadata-only runtime count summary.
type EmbedSpotStats struct {
	Scheduled uint64 `json:"scheduled"`
	Passed    uint64 `json:"passed"`
	Failed    uint64 `json:"failed"`
	Errors    uint64 `json:"errors"`
	Dropped   uint64 `json:"dropped"`
	Skipped   uint64 `json:"skipped"`
	Queued    uint64 `json:"queued"`
	Active    uint64 `json:"active"`
}

// EmbedSpotRuntimeConfig configures the bounded embed spot-check scheduler.
type EmbedSpotRuntimeConfig struct {
	LeasePct       int
	NewDonorLeases uint64
	SampleFn       func(n uint64) (uint64, error)
	// Replay re-embeds the same input on an alternate donor.
	Replay      func(context.Context, EmbedSpotReplay) (EmbedSpotObservation, error)
	OnResult    func(EmbedSpotResult)
	QueueSize   int
	MaxAttempts int
	Timeout     time.Duration
	RetryDelay  time.Duration
	Now         func() time.Time
	CosineMin   float64
}

type embedSpotJob struct {
	candidate EmbedSpotCandidate
	expected  []float32
	newDonor  bool
}

// EmbedSpotRuntime is a bounded in-memory embed spot-check scheduler and
// single-worker replay/compare loop.
type EmbedSpotRuntime struct {
	mu        sync.Mutex
	replay    func(context.Context, EmbedSpotReplay) (EmbedSpotObservation, error)
	onResult  func(EmbedSpotResult)
	sample    func(uint64) (uint64, error)
	now       func() time.Time
	jobs      chan *embedSpotJob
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
	results     []EmbedSpotResult
	stats       EmbedSpotStats
	active      uint64
}

func defaultEmbedSample(n uint64) (uint64, error) {
	if n == 0 || n > uint64(^uint64(0)>>1) {
		return 0, ErrEmbedSpotConfig
	}
	v, err := rand.Int(rand.Reader, new(big.Int).SetUint64(n))
	if err != nil {
		return 0, err
	}
	return v.Uint64(), nil
}

// NewEmbedSpotRuntime validates config and starts the replay worker.
func NewEmbedSpotRuntime(cfg EmbedSpotRuntimeConfig) (*EmbedSpotRuntime, error) {
	if cfg.Replay == nil {
		return nil, ErrEmbedSpotConfig
	}
	leasePct := cfg.LeasePct
	if leasePct == 0 {
		leasePct = DefaultEmbedSpotLeasePct
	}
	newDonorLeases := cfg.NewDonorLeases
	if newDonorLeases == 0 {
		newDonorLeases = DefaultNewDonorLeases
	}
	queueSize := cfg.QueueSize
	if queueSize == 0 {
		queueSize = 8
	}
	maxAttempts := cfg.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = 2
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	retryDelay := cfg.RetryDelay
	if retryDelay == 0 {
		retryDelay = time.Second
	}
	cosineMin := cfg.CosineMin
	if cosineMin == 0 {
		cosineMin = SpotCheckCosineMin
	}
	sample := cfg.SampleFn
	if sample == nil {
		sample = defaultEmbedSample
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if leasePct < 1 || leasePct > 100 || newDonorLeases > 1<<20 ||
		queueSize < 1 || queueSize > 1024 || maxAttempts < 1 || maxAttempts > 16 ||
		timeout <= 0 || retryDelay < 0 || math.IsNaN(cosineMin) || cosineMin <= 0 || cosineMin > 1 {
		return nil, ErrEmbedSpotConfig
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &EmbedSpotRuntime{
		replay: cfg.Replay, onResult: cfg.OnResult, sample: sample, now: nowFn,
		jobs: make(chan *embedSpotJob, queueSize), ctx: ctx, cancel: cancel,
		leasePct: leasePct, newDonorLeases: newDonorLeases,
		maxAttempts: maxAttempts, timeout: timeout, retryDelay: retryDelay,
		cosineMin: cosineMin, leaseCounts: make(map[string]uint64),
	}
	r.wg.Add(1)
	go r.loop()
	return r, nil
}

func zeroEmbedVector(v []float32) {
	for i := range v {
		v[i] = 0
	}
}

func cloneEmbedVector(v []float32) []float32 {
	if v == nil {
		return nil
	}
	out := make([]float32, len(v))
	copy(out, v)
	return out
}

func zeroEmbedSpotJob(job *embedSpotJob) {
	if job == nil {
		return
	}
	zeroEmbedVector(job.expected)
	zeroEmbedVector(job.candidate.Expected)
	job.expected = nil
	job.candidate.Expected = nil
	job.candidate.Input = nil
}

// Submit samples one completed embed lease and enqueues a bounded re-embed.
// The expected vector is copied into the in-memory queue only.
func (r *EmbedSpotRuntime) Submit(c EmbedSpotCandidate) (EmbedSpotResult, error) {
	res := EmbedSpotResult{Donor: c.Donor, Lease: c.Lease}
	if r == nil {
		return res, ErrEmbedSpotClosed
	}
	if len(c.Input) == 0 || len(c.Expected) == 0 || c.OutputDim < 0 ||
		(c.OutputDim > 0 && len(c.Expected) != c.OutputDim) {
		return res, ErrEmbedSpotInput
	}
	for _, x := range c.Expected {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return res, ErrEmbedSpotInput
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return res, ErrEmbedSpotClosed
	}
	leaseNo := r.leaseCounts[c.Donor] + 1
	if _, ok := r.leaseCounts[c.Donor]; !ok && len(r.leaseCounts) >= maxEmbedSpotLeaseCounters {
		for k := range r.leaseCounts {
			delete(r.leaseCounts, k)
			break
		}
	}
	r.leaseCounts[c.Donor] = leaseNo
	newDonor := leaseNo <= r.newDonorLeases
	sampled := newDonor
	if !sampled {
		v, err := r.sample(100)
		if err != nil || v >= 100 {
			r.stats.Skipped++
			return res, nil
		}
		if int(v) < r.leasePct {
			sampled = true
		}
	}
	if !sampled {
		r.stats.Skipped++
		return res, nil
	}
	job := &embedSpotJob{
		candidate: EmbedSpotCandidate{
			Manifest: c.Manifest, TemplateHash: c.TemplateHash,
			Donor: c.Donor, Lease: c.Lease,
			Input:      append([]uint64(nil), c.Input...),
			MaxContext: c.MaxContext, DeadlineMs: c.DeadlineMs, OutputDim: c.OutputDim,
		},
		expected: cloneEmbedVector(c.Expected),
		newDonor: newDonor,
	}
	select {
	case r.jobs <- job:
		r.stats.Scheduled++
		return res, nil
	default:
		r.stats.Dropped++
		zeroEmbedSpotJob(job)
		return res, ErrEmbedSpotQueueFull
	}
}

func embedCosine(a, b []float32) (float64, string) {
	if len(a) == 0 || len(a) != len(b) {
		return 0, "dim_mismatch"
	}
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) {
			return 0, "nonfinite_vector"
		}
		dot += x * y
		na += x * x
		nb += y * y
	}
	if na == 0 || nb == 0 {
		return 0, "zero_vector"
	}
	cos := dot / (math.Sqrt(na) * math.Sqrt(nb))
	return cos, ""
}

func (r *EmbedSpotRuntime) loop() {
	defer r.wg.Done()
	for {
		select {
		case <-r.ctx.Done():
			return
		case job := <-r.jobs:
			r.runJob(job)
		}
	}
}

func (r *EmbedSpotRuntime) runJob(job *embedSpotJob) {
	if job == nil {
		return
	}
	start := r.now()
	r.mu.Lock()
	r.active++
	r.mu.Unlock()
	defer zeroEmbedSpotJob(job)

	replay := EmbedSpotReplay{
		Manifest: job.candidate.Manifest, TemplateHash: job.candidate.TemplateHash,
		Donor: job.candidate.Donor,
		Input: append([]uint64(nil), job.candidate.Input...),
		// Expected is not handed to the replay callback: the comparison is
		// ours alone.
		MaxContext: job.candidate.MaxContext, DeadlineMs: job.candidate.DeadlineMs,
		OutputDim: job.candidate.OutputDim,
	}
	var obs EmbedSpotObservation
	var err error
	attempts := 0
	for attempt := 0; attempt < r.maxAttempts; attempt++ {
		attempts++
		ctx, cancel := context.WithTimeout(r.ctx, r.timeout)
		obs, err = r.replay(ctx, replay)
		cancel()
		if err == nil {
			break
		}
		if r.ctx.Err() != nil {
			break
		}
		select {
		case <-r.ctx.Done():
		case <-time.After(r.retryDelay):
		}
	}
	defer zeroEmbedVector(obs.Vector)
	replay.Input = nil

	res := EmbedSpotResult{
		Manifest: job.candidate.Manifest, Donor: job.candidate.Donor,
		Lease: job.candidate.Lease, NewDonor: job.newDonor,
		Dim: len(job.expected), Attempts: attempts,
		DurationMs: r.now().Sub(start).Milliseconds(),
		TimeMs:     r.now().UnixMilli(),
	}
	switch {
	case err != nil:
		res.Outcome = "error"
		res.Reason = "replay_failed"
	case len(obs.Vector) == 0:
		res.Outcome = "error"
		res.Reason = "empty_vector"
	default:
		cos, reason := embedCosine(job.expected, obs.Vector)
		res.Cosine = cos
		res.ReplayDonor = obs.ReplayDonor
		if reason != "" {
			res.Outcome = "failed"
			res.Reason = reason
		} else if cos < r.cosineMin {
			res.Outcome = "failed"
			res.Reason = "embedding_divergence"
		} else {
			res.Outcome = "passed"
		}
	}
	r.mu.Lock()
	switch res.Outcome {
	case "passed":
		r.stats.Passed++
	case "failed":
		r.stats.Failed++
	default:
		r.stats.Errors++
	}
	if len(r.results) >= maxEmbedSpotResults {
		r.results = r.results[1:]
	}
	r.results = append(r.results, res)
	r.active-- // before reporting, so that Stats no longer counts the job
	r.mu.Unlock()
	if r.onResult != nil {
		r.onResult(res)
	}
}

// Stats returns a metadata-only snapshot.
func (r *EmbedSpotRuntime) Stats() EmbedSpotStats {
	if r == nil {
		return EmbedSpotStats{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.stats
	out.Queued = uint64(len(r.jobs))
	out.Active = r.active
	return out
}

// Results returns up to limit recent embed spot results newest first.
func (r *EmbedSpotRuntime) Results(limit int) []EmbedSpotResult {
	if r == nil {
		return []EmbedSpotResult{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit <= 0 || limit > len(r.results) {
		limit = len(r.results)
	}
	out := make([]EmbedSpotResult, 0, limit)
	for i := len(r.results) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, r.results[i])
	}
	return out
}

// Close cancels queued/in-flight work and waits for the worker to exit.
func (r *EmbedSpotRuntime) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		r.cancel()
		for {
			select {
			case job := <-r.jobs:
				zeroEmbedSpotJob(job)
			default:
				r.wg.Wait()
				return
			}
		}
	})
}
