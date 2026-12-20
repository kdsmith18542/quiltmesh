package audit

import (
	"crypto/rand"
	"encoding/binary"
	"math/big"
	"sort"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

const (
	DefaultStepPct         = 2
	DefaultNewDonorLeases  = 20
	DefaultMaxSampledSteps = 64
	MaxAuditSteps          = uint64(1) << 40
	SpotCheckCosineMin     = 0.999
)

// SpotPolicy configures spot-check sampling (09 §5.5 starting values).
type SpotPolicy struct {
	StepPct         int
	NewDonorLeases  uint64
	MaxSampledSteps int
}

func DefaultSpotPolicy() SpotPolicy {
	return SpotPolicy{StepPct: DefaultStepPct, NewDonorLeases: DefaultNewDonorLeases, MaxSampledSteps: DefaultMaxSampledSteps}
}

// SpotAssignment is the metadata-only audit assignment returned by Assign.
type SpotAssignment struct {
	Donor      string
	Lease      string
	Steps      uint64
	NewDonor   bool
	FullLease  bool
	Sampled    []uint64
	StepRanges []Range
}

type SpotConfig struct {
	Policy SpotPolicy
	// StepsFn returns a uniform value in [0,n); nil uses crypto/rand.
	StepsFn func(n uint64) (uint64, error)
}

type SpotScheduler struct {
	policy SpotPolicy
	steps  func(uint64) (uint64, error)
}

func defaultStepInt(n uint64) (uint64, error) {
	if n == 0 || n > uint64(^uint64(0)>>1) {
		return 0, ErrSampling
	}
	v, err := rand.Int(rand.Reader, new(big.Int).SetUint64(n))
	if err != nil {
		return 0, err
	}
	return v.Uint64(), nil
}

// NewSpotScheduler validates policy and returns a scheduler.
func NewSpotScheduler(cfg SpotConfig) (*SpotScheduler, error) {
	p := cfg.Policy
	if p.StepPct == 0 {
		p.StepPct = DefaultStepPct
	}
	if p.NewDonorLeases == 0 {
		p.NewDonorLeases = DefaultNewDonorLeases
	}
	if p.MaxSampledSteps == 0 {
		p.MaxSampledSteps = DefaultMaxSampledSteps
	}
	if p.StepPct < 1 || p.StepPct > 100 || p.NewDonorLeases > 1<<20 ||
		p.MaxSampledSteps < 1 || p.MaxSampledSteps > 1024 {
		return nil, ErrSampling
	}
	steps := cfg.StepsFn
	if steps == nil {
		steps = defaultStepInt
	}
	return &SpotScheduler{policy: p, steps: steps}, nil
}

// Assign computes a deterministic-shape spot-check assignment for a lease.
// leaseNumber is 1-based for this donor; leases <= NewDonorLeases are audited
// in full. Other leases sample ceil(StepPct%) unique steps (at least one,
// bounded by MaxSampledSteps) and compress them into ranges.
func (s *SpotScheduler) Assign(donorID, leaseID string, steps uint64, leaseNumber uint64) (SpotAssignment, error) {
	if s == nil {
		return SpotAssignment{}, ErrSampling
	}
	if _, err := identity.ParseNodeID(donorID); err != nil || !leaseRE.MatchString(leaseID) || leaseNumber == 0 ||
		steps == 0 || steps > MaxAuditSteps {
		return SpotAssignment{}, ErrSampling
	}
	if leaseNumber <= s.policy.NewDonorLeases {
		return SpotAssignment{
			Donor: donorID, Lease: leaseID, Steps: steps, NewDonor: true, FullLease: true,
			StepRanges: []Range{{From: 0, To: steps}},
		}, nil
	}
	count := uint64(s.policy.StepPct) * steps / 100
	if uint64(s.policy.StepPct)*steps%100 != 0 {
		count++
	}
	if count == 0 {
		count = 1
	}
	if count > uint64(s.policy.MaxSampledSteps) {
		count = uint64(s.policy.MaxSampledSteps)
	}
	if count > steps {
		count = steps
	}
	selected := make(map[uint64]bool, count)
	out := make([]uint64, 0, count)
	attempts := 0
	maxAttempts := int(count)*32 + 256
	for uint64(len(out)) < count {
		attempts++
		if attempts > maxAttempts {
			// Deterministic fallback keeps assignments bounded and valid even
			// if a test sampler is degenerate.
			for i := uint64(0); i < steps && uint64(len(out)) < count; i++ {
				if !selected[i] {
					selected[i] = true
					out = append(out, i)
				}
			}
			break
		}
		v, err := s.steps(steps)
		if err != nil || v >= steps {
			return SpotAssignment{}, ErrSampling
		}
		if selected[v] {
			continue
		}
		selected[v] = true
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return SpotAssignment{
		Donor: donorID, Lease: leaseID, Steps: steps,
		Sampled: out, StepRanges: CompressSteps(out),
	}, nil
}

// AuditRequest is the metadata-only deterministic CBOR audit assignment sent
// to an auditor: lease/donor/steps/ranges plus an optional input digest; no
// prompt/answer/tensor content is accepted.
type AuditRequest struct {
	V           int
	Lease       string
	Donor       string
	Manifest    string
	Stage       string
	StepRanges  []Range
	InputDigest string
}

func (r AuditRequest) Validate() error {
	if r.V != RecordVersion || !leaseRE.MatchString(r.Lease) || len(r.StepRanges) == 0 || len(r.StepRanges) > 256 {
		return ErrInvalidRecord
	}
	if _, err := identity.ParseNodeID(r.Donor); err != nil {
		return ErrInvalidRecord
	}
	if r.Manifest != "" && !manRE.MatchString(r.Manifest) {
		return ErrInvalidRecord
	}
	if r.Stage != "" && !stageRE.MatchString(r.Stage) {
		return ErrInvalidRecord
	}
	var prev uint64
	for i, rg := range r.StepRanges {
		if rg.To <= rg.From || rg.To > MaxAuditSteps || (i > 0 && rg.From < prev) {
			return ErrInvalidRecord
		}
		prev = rg.To
	}
	if r.InputDigest != "" && !hashRE.MatchString(r.InputDigest) {
		return ErrInvalidRecord
	}
	return nil
}

func (r AuditRequest) toMap() (map[string]any, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	ranges := make([]any, len(r.StepRanges))
	for i, rg := range r.StepRanges {
		ranges[i] = []any{rg.From, rg.To}
	}
	m := map[string]any{
		"v": uint64(r.V), "lease": r.Lease, "donor": r.Donor, "steps": ranges,
	}
	if r.Manifest != "" {
		m["man"] = r.Manifest
	}
	if r.Stage != "" {
		m["stage"] = r.Stage
	}
	if r.InputDigest != "" {
		m["input_digest"] = r.InputDigest
	}
	return m, nil
}

// EncodeAuditRequest encodes a request as canonical deterministic CBOR.
func EncodeAuditRequest(r AuditRequest) ([]byte, error) {
	m, err := r.toMap()
	if err != nil {
		return nil, err
	}
	raw, err := cbor.Encode(m)
	if err != nil {
		return nil, ErrInvalidRecord
	}
	return raw, nil
}

// DecodeAuditRequest strict-decodes a canonical audit request.
func DecodeAuditRequest(raw []byte) (AuditRequest, error) {
	m, err := cbor.DecodeMap(raw)
	if err != nil {
		return AuditRequest{}, ErrInvalidRecord
	}
	for k := range m {
		switch k {
		case "v", "lease", "donor", "man", "stage", "steps", "input_digest":
		default:
			return AuditRequest{}, ErrInvalidRecord
		}
	}
	v, ok := m["v"].(uint64)
	lease, ok1 := m["lease"].(string)
	donor, ok2 := m["donor"].(string)
	stepsRaw, ok3 := m["steps"].([]any)
	man, okMan := m["man"].(string)
	stage, okStage := m["stage"].(string)
	digest, _ := m["input_digest"].(string)
	if m["man"] != nil && !okMan || m["stage"] != nil && !okStage {
		return AuditRequest{}, ErrInvalidRecord
	}
	if !ok || !ok1 || !ok2 || !ok3 || v != RecordVersion || len(stepsRaw) > 256 {
		return AuditRequest{}, ErrInvalidRecord
	}
	ranges := make([]Range, 0, len(stepsRaw))
	for _, item := range stepsRaw {
		pair, ok := item.([]any)
		if !ok || len(pair) != 2 {
			return AuditRequest{}, ErrInvalidRecord
		}
		from, ok1 := pair[0].(uint64)
		to, ok2 := pair[1].(uint64)
		if !ok1 || !ok2 {
			return AuditRequest{}, ErrInvalidRecord
		}
		ranges = append(ranges, Range{From: from, To: to})
	}
	r := AuditRequest{V: RecordVersion, Lease: lease, Donor: donor, Manifest: man, Stage: stage, StepRanges: ranges, InputDigest: digest}
	if err := r.Validate(); err != nil {
		return AuditRequest{}, err
	}
	return r, nil
}

// Uint64BE is a small helper for deterministic framing tests/tools.
func Uint64BE(v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return b
}
