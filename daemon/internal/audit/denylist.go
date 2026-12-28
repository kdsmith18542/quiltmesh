// Package audit implements Phase 3 spot-check assignment and signed denylist
// primitives from 09 §5.5 / 08 §5-6: deterministic CBOR signed denylist
// records verified against trusted auditor keys, a bounded 0600 local denylist
// store, lease-revocation hooks, spot-check sampling (2% of steps, 100% of a
// new donor's first 20 leases) and hidden-state cosine comparison.
package audit

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

const (
	RecordVersion         = 0
	DenylistPayloadDomain = "quiltmesh/denylist/v0\x00"
	MaxSignedRecordBytes  = 4 << 10
	MaxDenylistRecords    = 2048
	MaxDenylistFileBytes  = 8 << 20
	MaxRecordClockSkew    = 5 * time.Minute
	storeVersion          = 1
)

const (
	ReasonCanaryDisclosure = "canary_disclosure"
	ReasonGarbageOutput    = "garbage_output"
	ReasonWrongModel       = "wrong_model"
	ReasonLeaseViolation   = "lease_violation"
)

var validReasons = map[string]bool{
	ReasonCanaryDisclosure: true, ReasonGarbageOutput: true,
	ReasonWrongModel: true, ReasonLeaseViolation: true,
}

var (
	leaseRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
	hashRE  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

var (
	ErrInvalidRecord = errors.New("audit: invalid denylist record")
	ErrInvalidSig    = errors.New("audit: invalid denylist signature")
	ErrUntrusted     = errors.New("audit: untrusted auditor")
	ErrDuplicate     = errors.New("audit: duplicate denylist record")
	ErrFull          = errors.New("audit: denylist store full")
	ErrFutureRecord  = errors.New("audit: denylist record timestamp in the future")
	ErrInvalidStore  = errors.New("audit: invalid denylist store")
	ErrSampling      = errors.New("audit: invalid sampling request")
	ErrComparison    = errors.New("audit: invalid comparison input")
)

// DenyRecord is the signed deterministic-CBOR denylist payload. Fields are
// fixed metadata only; no prompt/answer/evidence content is accepted.
type DenyRecord struct {
	V            int    `json:"v"`
	Donor        string `json:"donor"`
	Lease        string `json:"lease"`
	Reason       string `json:"reason"`
	EvidenceHash string `json:"evidence_hash"`
	TimeMs       int64  `json:"time_ms"`
}

// Validate checks field formats and fixed reason codes without echoing values.
func (r DenyRecord) Validate() error {
	if r.V != RecordVersion {
		return ErrInvalidRecord
	}
	if _, err := identity.ParseNodeID(r.Donor); err != nil {
		return ErrInvalidRecord
	}
	if !leaseRE.MatchString(r.Lease) || !validReasons[r.Reason] || !hashRE.MatchString(r.EvidenceHash) || r.TimeMs <= 0 {
		return ErrInvalidRecord
	}
	return nil
}

func (r DenyRecord) unsignedMap() (map[string]any, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return map[string]any{
		"v": uint64(r.V), "donor": r.Donor, "lease": r.Lease, "reason": r.Reason,
		"evidence_hash": r.EvidenceHash, "time": r.TimeMs,
	}, nil
}

// UnsignedCBOR returns the canonical deterministic payload bytes.
func (r DenyRecord) UnsignedCBOR() ([]byte, error) {
	m, err := r.unsignedMap()
	if err != nil {
		return nil, err
	}
	return cbor.Encode(m)
}

// SignDenyRecord signs a record with an auditor Ed25519 key and returns the
// canonical CBOR signed envelope.
func SignDenyRecord(r DenyRecord, auditorPriv ed25519.PrivateKey) ([]byte, error) {
	if len(auditorPriv) != ed25519.PrivateKeySize {
		return nil, ErrInvalidRecord
	}
	unsigned, err := r.unsignedMap()
	if err != nil {
		return nil, err
	}
	canonical, err := cbor.Encode(unsigned)
	if err != nil {
		return nil, ErrInvalidRecord
	}
	msg := append([]byte(DenylistPayloadDomain), canonical...)
	sig := ed25519.Sign(auditorPriv, msg)
	raw, err := cbor.Encode(map[string]any{"record": unsigned, "sig": sig})
	if err != nil || len(raw) > MaxSignedRecordBytes {
		return nil, ErrInvalidRecord
	}
	return raw, nil
}

func parseRecordMap(raw []byte) (DenyRecord, error) {
	m, err := cbor.DecodeMap(raw)
	if err != nil {
		return DenyRecord{}, ErrInvalidRecord
	}
	allowed := map[string]bool{"v": true, "donor": true, "lease": true, "reason": true, "evidence_hash": true, "time": true}
	if len(m) != len(allowed) {
		return DenyRecord{}, ErrInvalidRecord
	}
	for k := range m {
		if !allowed[k] {
			return DenyRecord{}, ErrInvalidRecord
		}
	}
	v, okV := m["v"].(uint64)
	donor, okD := m["donor"].(string)
	lease, okL := m["lease"].(string)
	reason, okR := m["reason"].(string)
	hash, okH := m["evidence_hash"].(string)
	var timeMs int64
	switch t := m["time"].(type) {
	case uint64:
		if t > uint64(^uint64(0)>>1) {
			return DenyRecord{}, ErrInvalidRecord
		}
		timeMs = int64(t)
	case int64:
		timeMs = t
	default:
		timeMs = -1
	}
	if !okV || !okD || !okL || !okR || !okH {
		return DenyRecord{}, ErrInvalidRecord
	}
	rec := DenyRecord{V: int(v), Donor: donor, Lease: lease, Reason: reason, EvidenceHash: hash, TimeMs: timeMs}
	if err := rec.Validate(); err != nil {
		return DenyRecord{}, err
	}
	return rec, nil
}

// DecodeVerifiedRecord strict-decodes a signed denylist record and verifies
// its signature against a trusted auditor node ID. It returns the matched
// auditor id. Unknown fields, duplicate/non-canonical CBOR, bad signatures and
// untrusted auditors fail closed.
func DecodeVerifiedRecord(raw []byte, trustedAuditors []string) (DenyRecord, string, error) {
	if len(raw) == 0 || len(raw) > MaxSignedRecordBytes || len(trustedAuditors) == 0 {
		return DenyRecord{}, "", ErrInvalidRecord
	}
	top, err := cbor.DecodeMap(raw)
	if err != nil || len(top) != 2 {
		return DenyRecord{}, "", ErrInvalidRecord
	}
	recMap, ok1 := top["record"].(map[string]any)
	sig, ok2 := top["sig"].([]byte)
	if !ok1 || !ok2 || len(sig) != ed25519.SignatureSize || len(top) != 2 {
		return DenyRecord{}, "", ErrInvalidRecord
	}
	if _, ok := top["record"]; !ok {
		return DenyRecord{}, "", ErrInvalidRecord
	}
	recCanonical, err := cbor.Encode(recMap)
	if err != nil {
		return DenyRecord{}, "", ErrInvalidRecord
	}
	rec, err := parseRecordMap(recCanonical)
	if err != nil {
		return DenyRecord{}, "", err
	}
	msg := append([]byte(DenylistPayloadDomain), recCanonical...)
	seen := map[string]bool{}
	for _, id := range trustedAuditors {
		if seen[id] {
			return DenyRecord{}, "", ErrInvalidRecord
		}
		seen[id] = true
		pub, err := identity.ParseNodeID(id)
		if err != nil {
			return DenyRecord{}, "", ErrInvalidRecord
		}
		if ed25519.Verify(ed25519.PublicKey(pub), msg, sig) {
			return rec, id, nil
		}
	}
	return DenyRecord{}, "", ErrInvalidSig
}

// Entry is one verified denylist record with its auditor id.
type Entry struct {
	Record  DenyRecord `json:"record"`
	Auditor string     `json:"auditor"`
}

type storedRecord struct {
	Entry
	raw []byte
}

type denyFile struct {
	Version int      `json:"version"`
	Records []string `json:"records"` // base64 canonical signed CBOR
}

type DenyStoreConfig struct {
	Path            string
	TrustedAuditors []string
	Now             func() time.Time
	OnRevoke        func(lease string)
}

// DenyStore is a bounded local denylist verified against pinned auditor keys.
type DenyStore struct {
	mu           sync.Mutex
	path         string
	trusted      []string
	now          func() time.Time
	onRevoke     func(string)
	records      []storedRecord
	revokedLease map[string]bool
	deniedDonor  map[string]bool
}

// OpenDenyStore loads or creates a strict private denylist file. The file and
// directory must be private (0600/0700); malformed/insecure files fail closed.
func OpenDenyStore(cfg DenyStoreConfig) (*DenyStore, error) {
	if cfg.Path == "" || len(cfg.TrustedAuditors) == 0 {
		return nil, ErrInvalidStore
	}
	seen := map[string]bool{}
	for _, id := range cfg.TrustedAuditors {
		if seen[id] {
			return nil, ErrInvalidStore
		}
		if _, err := identity.ParseNodeID(id); err != nil {
			return nil, ErrInvalidStore
		}
		seen[id] = true
	}
	dir := filepath.Dir(cfg.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if dir != "." && dir != string(filepath.Separator) {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, ErrInvalidStore
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	s := &DenyStore{
		path: cfg.Path, trusted: append([]string(nil), cfg.TrustedAuditors...), now: now,
		onRevoke: cfg.OnRevoke, revokedLease: map[string]bool{}, deniedDonor: map[string]bool{},
	}
	info, err := os.Lstat(cfg.Path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !securefile.Private(cfg.Path, info) || info.Size() > MaxDenylistFileBytes {
		return nil, ErrInvalidStore
	}
	raw, err := os.ReadFile(cfg.Path)
	if err != nil {
		return nil, err
	}
	var f denyFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, ErrInvalidStore
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidStore
	}
	if f.Version != storeVersion || len(f.Records) > MaxDenylistRecords {
		return nil, ErrInvalidStore
	}
	for _, enc := range f.Records {
		signed, err := base64.StdEncoding.DecodeString(enc)
		if err != nil || len(signed) > MaxSignedRecordBytes {
			return nil, ErrInvalidStore
		}
		rec, auditor, err := DecodeVerifiedRecord(signed, s.trusted)
		if err != nil {
			return nil, ErrInvalidStore
		}
		s.records = append(s.records, storedRecord{Entry: Entry{Record: rec, Auditor: auditor}, raw: signed})
		s.revokedLease[rec.Lease] = true
		s.deniedDonor[rec.Donor] = true
	}
	return s, nil
}

func (s *DenyStore) saveLocked() error {
	enc := make([]string, len(s.records))
	for i, r := range s.records {
		enc[i] = base64.StdEncoding.EncodeToString(r.raw)
	}
	raw, err := json.MarshalIndent(denyFile{Version: storeVersion, Records: enc}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(raw) > MaxDenylistFileBytes {
		return ErrFull
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := securefile.Restrict(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return securefile.Restrict(s.path)
}

// Add verifies and persists one signed denylist record. A future timestamp or
// untrusted/invalid signature fails closed; on success OnRevoke is called with
// the revoked lease id.
func (s *DenyStore) Add(raw []byte) (Entry, error) {
	rec, auditor, err := DecodeVerifiedRecord(raw, s.trusted)
	if err != nil {
		return Entry{}, err
	}
	now := s.now().UTC()
	if time.UnixMilli(rec.TimeMs).After(now.Add(MaxRecordClockSkew)) {
		return Entry{}, ErrFutureRecord
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.records {
		if existing.Record == rec && existing.Auditor == auditor {
			return Entry{}, ErrDuplicate
		}
	}
	if len(s.records) >= MaxDenylistRecords {
		return Entry{}, ErrFull
	}
	s.records = append(s.records, storedRecord{Entry: Entry{Record: rec, Auditor: auditor}, raw: append([]byte(nil), raw...)})
	if err := s.saveLocked(); err != nil {
		s.records = s.records[:len(s.records)-1]
		return Entry{}, err
	}
	s.revokedLease[rec.Lease] = true
	s.deniedDonor[rec.Donor] = true
	if s.onRevoke != nil {
		s.onRevoke(rec.Lease)
	}
	return Entry{Record: rec, Auditor: auditor}, nil
}

// IsDenied reports whether a donor node id has any verified denylist record.
func (s *DenyStore) IsDenied(donorID string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deniedDonor[donorID]
}

// RevokedLease reports whether a lease was voided by a denylist record.
func (s *DenyStore) RevokedLease(lease string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revokedLease[lease]
}

// Entries returns a copy of verified entries sorted by lease/auditor.
func (s *DenyStore) Entries() []Entry {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, len(s.records))
	for i, r := range s.records {
		out[i] = r.Entry
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Record.Lease != out[j].Record.Lease {
			return out[i].Record.Lease < out[j].Record.Lease
		}
		return out[i].Auditor < out[j].Auditor
	})
	return out
}

// CompressSteps merges sorted sampled step indices into inclusive ranges
// [From,To) for compact metadata-only audit requests.
func CompressSteps(steps []uint64) []Range {
	if len(steps) == 0 {
		return nil
	}
	sorted := append([]uint64(nil), steps...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	out := []Range{{From: sorted[0], To: sorted[0] + 1}}
	for _, st := range sorted[1:] {
		last := &out[len(out)-1]
		if st == last.To {
			last.To = st + 1
		} else if st > last.To {
			out = append(out, Range{From: st, To: st + 1})
		}
	}
	return out
}

// Range is a half-open step range [From, To).
type Range struct {
	From uint64 `json:"from"`
	To   uint64 `json:"to"`
}

// CosineSimilarity computes cosine similarity for fp16 hidden-state vectors
// and applies the starting spot-check threshold (>=0.999). Inputs must be
// non-empty, equal-length, finite and bounded.
func CosineSimilarity(got, want []float32) (float64, bool, error) {
	if len(got) == 0 || len(got) != len(want) || len(got) > 1<<20 {
		return 0, false, ErrComparison
	}
	var dot, ng, nw float64
	for i := range got {
		g, w := float64(got[i]), float64(want[i])
		if math.IsNaN(g) || math.IsInf(g, 0) || math.IsNaN(w) || math.IsInf(w, 0) {
			return 0, false, ErrComparison
		}
		dot += g * w
		ng += g * g
		nw += w * w
	}
	if ng == 0 || nw == 0 {
		return 0, false, ErrComparison
	}
	cos := dot / (math.Sqrt(ng) * math.Sqrt(nw))
	return cos, cos >= SpotCheckCosineMin, nil
}
