package requests

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound              = errors.New("request not found")
	ErrDuplicate             = errors.New("duplicate request")
	ErrAcceptedNeedsManifest = errors.New("accepted requests require a linked manifest")
)

type fileData struct {
	Version  int       `json:"version"`
	Requests []Request `json:"requests"`
	Reports  []Report  `json:"reports,omitempty"`
}

// Store persists public request metadata and private moderation reports in an
// atomic 0600 JSON file. Anonymous rate buckets and voter data are never
// stored here.
type Store struct {
	mu   sync.Mutex
	path string
	data fileData
}

// Open loads or creates the request board store at path.
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("requests: missing data file path")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if dir != "." && dir != string(filepath.Separator) {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}
	s := &Store{path: path, data: fileData{Version: 1}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &s.data); err != nil {
		return nil, fmt.Errorf("requests: read %s: %w", path, err)
	}
	if s.data.Version == 0 {
		s.data.Version = 1
	}
	if s.data.Version != 1 {
		return nil, fmt.Errorf("requests: unsupported data version %d", s.data.Version)
	}
	seen := map[string]bool{}
	for i := range s.data.Requests {
		r := &s.data.Requests[i]
		if r.ID == "" || seen[r.ID] {
			return nil, errors.New("requests: invalid or duplicate request id in store")
		}
		seen[r.ID] = true
		if r.Status == "" {
			r.Status = StatusOpen
		}
		if !validStatus(r.Status) {
			return nil, fmt.Errorf("requests: invalid status %q", r.Status)
		}
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(s.path, 0o600)
}

func nextRequestIDLocked(reqs []Request, now time.Time) string {
	prefix := fmt.Sprintf("req-%04d-", now.UTC().Year())
	max := 0
	for _, r := range reqs {
		if !strings.HasPrefix(r.ID, prefix) {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(r.ID, prefix)); err == nil && n > max {
			max = n
		}
	}
	return fmt.Sprintf("%s%04d", prefix, max+1)
}

func nextReportIDLocked(reports []Report, now time.Time) string {
	prefix := fmt.Sprintf("rep-%04d-", now.UTC().Year())
	max := 0
	for _, r := range reports {
		if !strings.HasPrefix(r.ID, prefix) {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(r.ID, prefix)); err == nil && n > max {
			max = n
		}
	}
	return fmt.Sprintf("%s%04d", prefix, max+1)
}

// List returns copies of all public request records.
func (s *Store) List() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, len(s.data.Requests))
	for i, r := range s.data.Requests {
		out[i] = cloneRequest(r)
	}
	return out
}

func (s *Store) Get(id string) (Request, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.data.Requests {
		if r.ID == id {
			return cloneRequest(r), true
		}
	}
	return Request{}, false
}

// Create validates and stores a metadata-only request. A normalized duplicate
// of an active request merges into the canonical record and returns
// created=false. The anonymous rate bucket is never accepted or persisted.
func (s *Store) Create(in CreateInput, now time.Time) (Request, bool, error) {
	req, err := normalizeCreate(in)
	if err != nil {
		return Request{}, false, err
	}
	now = now.UTC()
	key := dedupeKey(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.data.Requests {
		existing := &s.data.Requests[i]
		if existing.Status != StatusOpen && existing.Status != StatusUnderReview && existing.Status != StatusAccepted {
			continue
		}
		if dedupeKey(*existing) != key {
			continue
		}
		before := cloneRequest(*existing)
		existing.WantedVariants = mergeVariants(existing.WantedVariants, req.WantedVariants)
		if existing.Notes == "" && req.Notes != "" {
			existing.Notes = req.Notes
		}
		existing.UpdatedAt = now
		if err := s.saveLocked(); err != nil {
			*existing = before
			return Request{}, false, err
		}
		return cloneRequest(*existing), false, nil
	}
	req.ID = nextRequestIDLocked(s.data.Requests, now)
	req.CreatedAt = now
	req.UpdatedAt = now
	s.data.Requests = append(s.data.Requests, req)
	if err := s.saveLocked(); err != nil {
		s.data.Requests = s.data.Requests[:len(s.data.Requests)-1]
		return Request{}, false, err
	}
	return cloneRequest(req), true, nil
}

// AddVote increments the aggregate vote counter for one request. Callers
// enforce per-bucket dedupe/rate limits before calling; only the count is
// persisted.
func (s *Store) AddVote(id string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.data.Requests {
		r := &s.data.Requests[i]
		if r.ID != id {
			continue
		}
		r.Votes++
		if err := s.saveLocked(); err != nil {
			r.Votes--
			return 0, err
		}
		return r.Votes, nil
	}
	return 0, ErrNotFound
}

// AddReport stores a private moderation report and returns its assigned ID.
func (s *Store) AddReport(reqID, reason, note, contact string, now time.Time) (Report, error) {
	now = now.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for _, r := range s.data.Requests {
		if r.ID == reqID {
			found = true
			break
		}
	}
	if !found {
		return Report{}, ErrNotFound
	}
	rep := Report{
		ID:        nextReportIDLocked(s.data.Reports, now),
		RequestID: reqID,
		Reason:    reason,
		Note:      note,
		Contact:   contact,
		CreatedAt: now,
	}
	s.data.Reports = append(s.data.Reports, rep)
	if err := s.saveLocked(); err != nil {
		s.data.Reports = s.data.Reports[:len(s.data.Reports)-1]
		return Report{}, err
	}
	return rep, nil
}

// Reports returns private moderation reports for maintainer endpoints only.
func (s *Store) Reports() []Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Report, len(s.data.Reports))
	copy(out, s.data.Reports)
	return out
}

// Patch applies a maintainer review update. Votes are never changed by a
// maintainer patch, and status changes never publish manifests or files.
func (s *Store) Patch(id string, p AdminPatch, now time.Time) (Request, error) {
	var status string
	if p.Status != nil {
		status = strings.TrimSpace(*p.Status)
		if !validStatus(status) {
			return Request{}, fmt.Errorf("invalid status %q", status)
		}
	}
	var statusNote string
	if p.StatusNote != nil {
		cleaned, err := cleanText(*p.StatusNote, 1000, true)
		if err != nil {
			return Request{}, errors.New("invalid statusNote")
		}
		statusNote = cleaned
	}
	var manifests []ManifestRef
	var manifestsSet bool
	if p.Manifests != nil {
		manifestsSet = true
		cleaned, err := validateManifestRefs(*p.Manifests)
		if err != nil {
			return Request{}, err
		}
		manifests = cleaned
	}
	dup := ""
	dupSet := false
	if p.DuplicateOf != nil {
		dup = strings.TrimSpace(*p.DuplicateOf)
		dupSet = true
	}
	now = now.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i := range s.data.Requests {
		if s.data.Requests[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return Request{}, ErrNotFound
	}
	targetExists := func(target string) bool {
		for i := range s.data.Requests {
			if s.data.Requests[i].ID == target {
				return true
			}
		}
		return false
	}
	existing := s.data.Requests[idx]
	next := cloneRequest(existing)
	if p.Status != nil {
		next.Status = status
	}
	if p.StatusNote != nil {
		next.StatusNote = statusNote
	}
	if manifestsSet {
		next.Manifests = manifests
	}
	if dupSet {
		next.DuplicateOf = dup
	}
	if next.Status == StatusDuplicate {
		if next.DuplicateOf == "" {
			return Request{}, errors.New("duplicate status requires duplicateOf")
		}
		if next.DuplicateOf == next.ID {
			return Request{}, errors.New("a request cannot duplicate itself")
		}
		if !targetExists(next.DuplicateOf) {
			return Request{}, errors.New("duplicateOf target not found")
		}
	} else if p.Status != nil && p.DuplicateOf == nil {
		next.DuplicateOf = ""
	}
	if next.Status == StatusAccepted && len(next.Manifests) == 0 {
		return Request{}, ErrAcceptedNeedsManifest
	}
	next.UpdatedAt = now
	s.data.Requests[idx] = next
	if err := s.saveLocked(); err != nil {
		s.data.Requests[idx] = existing
		return Request{}, err
	}
	return cloneRequest(next), nil
}
