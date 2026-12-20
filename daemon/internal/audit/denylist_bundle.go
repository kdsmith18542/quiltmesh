package audit

import (
	"bytes"
	"errors"
	"sort"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
)

const (
	DenyBundleVersion    = 0
	MaxDenyBundleBytes   = 8 << 20
	MaxDenyBundleRecords = MaxDenylistRecords
)

var ErrInvalidBundle = errors.New("audit: invalid denylist bundle")

// BuildDenyBundle canonicalizes and signs no new data: it verifies each
// individually auditor-signed record against trustedAuditors, de-duplicates
// and deterministically sorts them, returning a canonical CBOR publication
// bundle. No prompt/content fields exist in records or bundles.
func BuildDenyBundle(records [][]byte, trustedAuditors []string) ([]byte, error) {
	if len(records) == 0 || len(records) > MaxDenyBundleRecords || len(trustedAuditors) == 0 {
		return nil, ErrInvalidBundle
	}
	seen := map[string]bool{}
	unique := make([][]byte, 0, len(records))
	for _, raw := range records {
		if len(raw) == 0 || len(raw) > MaxSignedRecordBytes {
			return nil, ErrInvalidBundle
		}
		if _, _, err := DecodeVerifiedRecord(raw, trustedAuditors); err != nil {
			return nil, ErrInvalidBundle
		}
		key := string(raw)
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, append([]byte(nil), raw...))
	}
	sort.Slice(unique, func(i, j int) bool { return bytes.Compare(unique[i], unique[j]) < 0 })
	items := make([]any, 0, len(unique))
	for _, raw := range unique {
		items = append(items, raw)
	}
	out, err := cbor.Encode(map[string]any{
		"v": uint64(DenyBundleVersion), "records": items,
	})
	if err != nil || len(out) == 0 || len(out) > MaxDenyBundleBytes {
		return nil, ErrInvalidBundle
	}
	return out, nil
}

func decodeDenyBundleRecords(raw []byte, trustedAuditors []string) ([]Entry, [][]byte, error) {
	if len(raw) == 0 || len(raw) > MaxDenyBundleBytes || len(trustedAuditors) == 0 {
		return nil, nil, ErrInvalidBundle
	}
	top, err := cbor.DecodeMap(raw)
	if err != nil || len(top) != 2 {
		return nil, nil, ErrInvalidBundle
	}
	v, okV := top["v"].(uint64)
	rawRecords, okR := top["records"].([]any)
	if !okV || !okR || v != uint64(DenyBundleVersion) || len(rawRecords) == 0 || len(rawRecords) > MaxDenyBundleRecords {
		return nil, nil, ErrInvalidBundle
	}
	entries := make([]Entry, 0, len(rawRecords))
	raws := make([][]byte, 0, len(rawRecords))
	var prev []byte
	for _, item := range rawRecords {
		signed, ok := item.([]byte)
		if !ok || len(signed) == 0 || len(signed) > MaxSignedRecordBytes {
			return nil, nil, ErrInvalidBundle
		}
		if prev != nil && bytes.Compare(prev, signed) >= 0 {
			return nil, nil, ErrInvalidBundle
		}
		prev = signed
		rec, auditor, err := DecodeVerifiedRecord(signed, trustedAuditors)
		if err != nil {
			return nil, nil, ErrInvalidBundle
		}
		entries = append(entries, Entry{Record: rec, Auditor: auditor})
		raws = append(raws, append([]byte(nil), signed...))
	}
	// Re-encode to enforce canonical deterministic CBOR bytes.
	items := make([]any, 0, len(raws))
	for _, signed := range raws {
		items = append(items, signed)
	}
	canonical, err := cbor.Encode(map[string]any{
		"v": uint64(DenyBundleVersion), "records": items,
	})
	if err != nil || !bytes.Equal(canonical, raw) {
		return nil, nil, ErrInvalidBundle
	}
	return entries, raws, nil
}

// DecodeDenyBundle strict-decodes and verifies a canonical publication bundle
// against trusted auditor keys, returning metadata-only entries.
func DecodeDenyBundle(raw []byte, trustedAuditors []string) ([]Entry, error) {
	entries, _, err := decodeDenyBundleRecords(raw, trustedAuditors)
	return entries, err
}

// AddBundle verifies and atomically imports a canonical denylist publication
// bundle. Existing identical signed records are skipped idempotently; any
// invalid/untrusted/future record or capacity overflow rejects the whole
// bundle with no state mutation. Persistence failure rolls back all additions.
func (s *DenyStore) AddBundle(raw []byte) ([]Entry, error) {
	if s == nil {
		return nil, ErrInvalidStore
	}
	entries, raws, err := decodeDenyBundleRecords(raw, s.trusted)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	for _, entry := range entries {
		if time.UnixMilli(entry.Record.TimeMs).After(now.Add(MaxRecordClockSkew)) {
			return nil, ErrFutureRecord
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	type entryKey struct {
		Record  DenyRecord
		Auditor string
	}
	existing := make(map[entryKey]bool, len(s.records))
	for _, rec := range s.records {
		existing[entryKey{Record: rec.Record, Auditor: rec.Auditor}] = true
	}
	var added []Entry
	var addedRaw [][]byte
	for i, entry := range entries {
		key := entryKey{Record: entry.Record, Auditor: entry.Auditor}
		if existing[key] {
			continue
		}
		existing[key] = true
		added = append(added, entry)
		addedRaw = append(addedRaw, raws[i])
	}
	if len(added) == 0 {
		return []Entry{}, nil
	}
	if len(s.records)+len(added) > MaxDenylistRecords {
		return nil, ErrFull
	}
	for i := range added {
		s.records = append(s.records, storedRecord{Entry: added[i], raw: addedRaw[i]})
	}
	if err := s.saveLocked(); err != nil {
		s.records = s.records[:len(s.records)-len(added)]
		return nil, err
	}
	leases := map[string]bool{}
	for _, entry := range added {
		s.revokedLease[entry.Record.Lease] = true
		s.deniedDonor[entry.Record.Donor] = true
		leases[entry.Record.Lease] = true
	}
	if s.onRevoke != nil {
		for lease := range leases {
			s.onRevoke(lease)
		}
	}
	return added, nil
}
