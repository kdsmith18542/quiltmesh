// Package watchdog implements the separate governor watchdog process's
// governor-owned envelope store and loopback lease/approval IPC (11 §6, §8
// work package 2). The daemon talks to it with a short-lived bearer token; the
// native approval token is never stored in the daemon config.
package watchdog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

// EnvelopeFileName is the settings file in the governor state directory.
const EnvelopeFileName = "envelope.json"

// EnvelopeStore persists the authoritative envelope in the governor-owned
// state directory (outside the daemon's writable state files).
type EnvelopeStore struct {
	mu   sync.Mutex
	path string
}

// OpenEnvelopeStore ensures dir is a private 0700 directory and returns a
// store backed by <dir>/envelope.json.
func OpenEnvelopeStore(dir string) (*EnvelopeStore, error) {
	if dir == "" {
		return nil, errors.New("watchdog: empty state dir")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	return &EnvelopeStore{path: filepath.Join(dir, EnvelopeFileName)}, nil
}

// Path returns the envelope file path (useful for diagnostics/tests).
func (s *EnvelopeStore) Path() string { return s.path }

func decodeStrictEnvelope(raw []byte) (governor.Envelope, error) {
	var env governor.Envelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return governor.Envelope{}, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return governor.Envelope{}, errors.New("trailing data after envelope")
	}
	if err := env.Validate(); err != nil {
		return governor.Envelope{}, err
	}
	return env.Normalized(), nil
}

// Load reads the persisted envelope. A missing file starts from the safe
// Local-inference default. Existing unreadable, insecure-permission or
// invalid files fail closed.
func (s *EnvelopeStore) Load() (governor.Envelope, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Lstat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return governor.DefaultEnvelope(), nil
	}
	if err != nil {
		return governor.Envelope{}, fmt.Errorf("read governor envelope: %w", err)
	}
	if !info.Mode().IsRegular() {
		return governor.Envelope{}, fmt.Errorf("governor envelope %s is not a regular file", s.path)
	}
	if !securefile.Private(s.path, info) {
		return governor.Envelope{}, fmt.Errorf("governor envelope %s is group/world accessible (want 0600)", s.path)
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return governor.Envelope{}, fmt.Errorf("read governor envelope: %w", err)
	}
	env, err := decodeStrictEnvelope(raw)
	if err != nil {
		return governor.Envelope{}, fmt.Errorf("governor envelope %s invalid: %w", s.path, err)
	}
	return env, nil
}

// Save atomically persists the validated, normalized envelope with 0600
// permissions.
func (s *EnvelopeStore) Save(env governor.Envelope) error {
	if err := env.Validate(); err != nil {
		return fmt.Errorf("governor envelope invalid: %w", err)
	}
	env = env.Normalized()
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".envelope-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := securefile.Restrict(tmpName); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := securefile.Restrict(s.path); err != nil {
		return err
	}
	if err := os.Chmod(s.path, 0o600); err != nil {
		return err
	}
	return nil
}
