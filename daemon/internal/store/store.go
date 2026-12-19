// Package store holds the minimal persistent daemon state for the MVP:
// local model records and donation settings. It writes a small JSON state
// file atomically under the private state directory. The SQLite tile/metadata
// index from the architecture can replace this behind the same API later.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// LocalFile is one verified upstream file of a locally downloaded model.
type LocalFile struct {
	Path   string `json:"path"`
	Size   uint64 `json:"size"`
	SHA256 string `json:"sha256"`
}

type LocalModel struct {
	ID           string      `json:"id"`
	Path         string      `json:"path"` // primary file (first file for multi-file models)
	Size         uint64      `json:"size"` // total bytes across files
	SHA256       string      `json:"sha256"`
	Tiler        string      `json:"tiler"`
	DownloadedAt time.Time   `json:"downloaded_at"`
	Files        []LocalFile `json:"files,omitempty"`
}

type DonationSettings struct {
	// SharedMode is the explicit opt-in master switch. When false
	// (the default), the machine is in Local inference: no donation,
	// no peer transfer/tracker/listener/port mapping.
	SharedMode   bool `json:"sharedMode"`
	Seeding      bool `json:"seeding"`
	StorageCache bool `json:"storageCache"`
	CPU          bool `json:"cpu"`
	GPU          bool `json:"gpu"`
	UploadCapPct int  `json:"uploadCapPct"`
	DiskCapGb    int  `json:"diskCapGb"`
	IdleOnly     bool `json:"idleOnly"`
	Paused       bool `json:"paused"`
}

func DefaultDonation() DonationSettings {
	return DonationSettings{
		SharedMode:   false,
		Seeding:      false,
		StorageCache: false,
		CPU:          false,
		GPU:          false,
		UploadCapPct: 10,
		DiskCapGb:    50,
		IdleOnly:     true,
		Paused:       false,
	}
}

// MonthlyUploadLimitBytes is the default hard monthly upload ceiling
// (50 GiB, 06 #4). The daemon enforces it before starting or continuing
// seeding.
const MonthlyUploadLimitBytes uint64 = 50 << 30

// UploadUsage is the seeding upload counter for one UTC calendar month.
type UploadUsage struct {
	Month string `json:"month"` // YYYY-MM (UTC)
	Bytes uint64 `json:"bytes"`
}

type stateFile struct {
	Version  int                   `json:"version"`
	Models   map[string]LocalModel `json:"models"`
	Donation DonationSettings      `json:"donation"`
	Upload   UploadUsage           `json:"upload"`
}

type Store struct {
	mu    sync.Mutex
	path  string
	state stateFile
}

// Open loads or creates state in dir (expected to be a private 0700 dir).
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		path: filepath.Join(dir, "state.json"),
		state: stateFile{
			Version:  1,
			Models:   map[string]LocalModel{},
			Donation: DefaultDonation(),
		},
	}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &s.state); err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	if s.state.Models == nil {
		s.state.Models = map[string]LocalModel{}
	}
	if s.state.Version == 0 {
		s.state.Version = 1
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	return os.Chmod(s.path, 0o600)
}

func (s *Store) LocalModel(id string) (LocalModel, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.state.Models[id]
	return m, ok
}

func (s *Store) LocalModels() []LocalModel {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]LocalModel, 0, len(s.state.Models))
	for _, m := range s.state.Models {
		out = append(out, m)
	}
	return out
}

func (s *Store) MarkDownloaded(m LocalModel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Models[m.ID] = m
	return s.saveLocked()
}

func (s *Store) RemoveLocal(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.state.Models, id)
	return s.saveLocked()
}

// MonthKey returns the UTC calendar-month key used for upload quota resets.
func MonthKey(t time.Time) string { return t.UTC().Format("2006-01") }

// UploadUsage returns the current UTC month's seeding upload counter.
func (s *Store) UploadUsage(now time.Time) (string, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	month := MonthKey(now)
	if s.state.Upload.Month != month {
		return month, 0
	}
	return month, s.state.Upload.Bytes
}

// AddUploadBytes records uploaded seeding bytes in the current UTC month and
// persists the counter. A new month starts from zero.
func (s *Store) AddUploadBytes(n uint64, now time.Time) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	month := MonthKey(now)
	if s.state.Upload.Month != month {
		s.state.Upload = UploadUsage{Month: month}
	}
	if n > ^uint64(0)-s.state.Upload.Bytes {
		s.state.Upload.Bytes = ^uint64(0)
	} else {
		s.state.Upload.Bytes += n
	}
	err := s.saveLocked()
	return s.state.Upload.Bytes, err
}

func (s *Store) Donation() DonationSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Donation
}

var ErrCapRaise = errors.New("caps can only be lowered through this API")

// UpdateDonation validates and stores settings. It enforces the hard ceiling
// and the "user can only lower" rule: this API can never raise caps or enable
// future resource types that are not implemented in this MVP.
func (s *Store) UpdateDonation(next DonationSettings) (DonationSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.state.Donation
	if next.UploadCapPct < 0 || next.UploadCapPct > 10 || next.DiskCapGb < 0 || next.DiskCapGb > 50 {
		return cur, ErrCapRaise
	}
	if next.UploadCapPct > cur.UploadCapPct || next.DiskCapGb > cur.DiskCapGb {
		return cur, ErrCapRaise
	}
	if !next.SharedMode {
		// Local inference: no contribution state survives. Re-entering
		// Shared mode starts from all-off and requires fresh opt-ins.
		next.Seeding = false
		next.StorageCache = false
		next.CPU = false
		next.GPU = false
		next.Paused = false
	}
	if next.StorageCache || next.CPU || next.GPU {
		return cur, errors.New("storage cache and CPU/GPU donation are not available in this build")
	}
	if !next.IdleOnly && cur.IdleOnly {
		// leaving idle-only would weaken the default safety envelope
		return cur, ErrCapRaise
	}
	s.state.Donation = next
	if err := s.saveLocked(); err != nil {
		return cur, err
	}
	return next, nil
}
