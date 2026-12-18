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

type LocalModel struct {
	ID           string    `json:"id"`
	Path         string    `json:"path"`
	Size         uint64    `json:"size"`
	SHA256       string    `json:"sha256"`
	Tiler        string    `json:"tiler"`
	DownloadedAt time.Time `json:"downloaded_at"`
}

type DonationSettings struct {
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

type stateFile struct {
	Version  int                   `json:"version"`
	Models   map[string]LocalModel `json:"models"`
	Donation DonationSettings      `json:"donation"`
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
