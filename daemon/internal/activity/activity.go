// Package activity implements the metadata-only local activity log from
// 11-resource-governor-design.md §5. Events carry fixed identifiers, counts,
// durations and cap/error codes only; there is no free-text field, so prompt,
// answer or tensor content cannot be recorded.
package activity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

const (
	// SchemaVersion is the persisted activity-log schema.
	SchemaVersion = 0
	// DefaultMaxEvents bounds retained events.
	DefaultMaxEvents = 200
	maxFileBytes     = 1 << 20
)

// ErrInvalidRetention reports a non-positive activity retention duration.
var ErrInvalidRetention = errors.New("activity: retention duration must be positive")

// Event is one metadata-only local activity entry. All string values are
// validated fixed-token fields; manifests use man:<64 hex> and leases use the
// rotated lease-<32 hex> form.
type Event struct {
	Time       time.Time `json:"time"`
	Kind       string    `json:"kind"`
	Outcome    string    `json:"outcome"`
	Reason     string    `json:"reason,omitempty"`
	Manifest   string    `json:"manifest,omitempty"`
	Lease      string    `json:"lease,omitempty"`
	Bytes      uint64    `json:"bytes,omitempty"`
	DurationMs int64     `json:"durationMs,omitempty"`
	Tokens     uint64    `json:"tokens,omitempty"`
	Tiles      uint64    `json:"tiles,omitempty"`
	Steps      uint64    `json:"steps,omitempty"`
}

type fileRecord struct {
	Schema int     `json:"schema"`
	Events []Event `json:"events"`
}

// Log is a bounded, persisted metadata-only activity log. A nil *Log is a
// valid no-op recorder.
type Log struct {
	mu     sync.Mutex
	path   string
	max    int
	events []Event
	now    func() time.Time
}

// Open loads or creates the activity log at path. Existing files must be
// private regular files (0600) with valid strict JSON; malformed or insecure
// files fail closed.
func Open(path string) (*Log, error) {
	return OpenWithOptions(path, DefaultMaxEvents)
}

// OpenWithOptions opens an activity log retaining at most max events.
func OpenWithOptions(path string, max int) (*Log, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("activity: empty path")
	}
	if max <= 0 {
		max = DefaultMaxEvents
	}
	l := &Log{path: path, max: max, events: []Event{}, now: time.Now}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, fmt.Errorf("activity: stat log: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("activity: log is not a regular file")
	}
	if !securefile.Private(path, info) {
		return nil, errors.New("activity: log is group/world accessible (want 0600)")
	}
	if info.Size() > maxFileBytes {
		return nil, errors.New("activity: log is too large")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("activity: read log: %w", err)
	}
	var rec fileRecord
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return nil, errors.New("activity: invalid log JSON")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("activity: trailing data after log")
	}
	if rec.Schema != SchemaVersion {
		return nil, fmt.Errorf("activity: unsupported schema %d", rec.Schema)
	}
	if len(rec.Events) > max {
		rec.Events = rec.Events[len(rec.Events)-max:]
	}
	for i := range rec.Events {
		if err := Validate(rec.Events[i]); err != nil {
			return nil, fmt.Errorf("activity: event %d: %w", i, err)
		}
		rec.Events[i].Time = rec.Events[i].Time.UTC()
	}
	if rec.Events != nil {
		l.events = rec.Events
	}
	return l, nil
}

// Path returns the persisted log path.
func (l *Log) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

func validToken(s string, max int) bool {
	if len(s) == 0 || len(s) > max {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			continue
		}
		return false
	}
	return true
}

func validHexPrefixed(s, prefix string, hexLen int) bool {
	if len(s) != len(prefix)+hexLen || !strings.HasPrefix(s, prefix) {
		return false
	}
	for i := len(prefix); i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// Validate checks an event's metadata-only schema. Errors never echo field
// values so invalid content cannot leak into logs.
func Validate(e Event) error {
	if e.Time.IsZero() {
		return errors.New("time is required")
	}
	if !validToken(e.Kind, 32) {
		return errors.New("invalid kind")
	}
	if !validToken(e.Outcome, 32) {
		return errors.New("invalid outcome")
	}
	if e.Reason != "" && !validToken(e.Reason, 64) {
		return errors.New("invalid reason")
	}
	if e.Manifest != "" && !validHexPrefixed(e.Manifest, "man:", 64) {
		return errors.New("invalid manifest digest")
	}
	if e.Lease != "" && !validHexPrefixed(e.Lease, "lease-", 32) {
		return errors.New("invalid lease id")
	}
	if e.DurationMs < 0 {
		return errors.New("durationMs must not be negative")
	}
	return nil
}

// Add validates and persists one event, trimming the oldest events beyond the
// configured bound. Zero Time is stamped with the current UTC time.
func (l *Log) Add(e Event) error {
	if l == nil {
		return nil
	}
	if e.Time.IsZero() {
		e.Time = l.now().UTC()
	} else {
		e.Time = e.Time.UTC()
	}
	if err := Validate(e); err != nil {
		return fmt.Errorf("activity: %w", err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	next := make([]Event, 0, len(l.events)+1)
	next = append(next, l.events...)
	next = append(next, e)
	if len(next) > l.max {
		next = append([]Event(nil), next[len(next)-l.max:]...)
	}
	if err := l.saveLocked(next); err != nil {
		return err
	}
	l.events = next
	return nil
}

// PruneOlderThan removes persisted metadata-only events older than maxAge
// relative to the log clock and returns how many were pruned. It never touches
// other state files or writes any event content.
func (l *Log) PruneOlderThan(maxAge time.Duration) (int, error) {
	if l == nil {
		return 0, nil
	}
	if maxAge <= 0 {
		return 0, ErrInvalidRetention
	}
	cutoff := l.now().UTC().Add(-maxAge)
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := make([]Event, 0, len(l.events))
	removed := 0
	for _, e := range l.events {
		if e.Time.Before(cutoff) {
			removed++
			continue
		}
		kept = append(kept, e)
	}
	if removed == 0 {
		return 0, nil
	}
	if err := l.saveLocked(kept); err != nil {
		return 0, err
	}
	l.events = kept
	return removed, nil
}

// List returns up to limit events, newest first. A nil log returns an empty
// slice.
func (l *Log) List(limit int) []Event {
	if l == nil {
		return []Event{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if limit <= 0 || limit > len(l.events) {
		limit = len(l.events)
	}
	out := make([]Event, 0, limit)
	for i := len(l.events) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, l.events[i])
	}
	return out
}

// Len returns the number of retained events.
func (l *Log) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.events)
}

func (l *Log) saveLocked(events []Event) error {
	raw, err := json.MarshalIndent(fileRecord{Schema: SchemaVersion, Events: events}, "", "  ")
	if err != nil {
		return fmt.Errorf("activity: encode log: %w", err)
	}
	raw = append(raw, '\n')
	if len(raw) > maxFileBytes {
		return errors.New("activity: log is too large")
	}
	dir := filepath.Dir(l.path)
	tmp, err := os.CreateTemp(dir, ".activity-*")
	if err != nil {
		return fmt.Errorf("activity: create temp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := securefile.Restrict(tmpName); err != nil {
		cleanup()
		return fmt.Errorf("activity: restrict temp: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return fmt.Errorf("activity: write log: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("activity: sync log: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("activity: close log: %w", err)
	}
	if err := os.Rename(tmpName, l.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("activity: replace log: %w", err)
	}
	if err := securefile.Restrict(l.path); err != nil {
		return fmt.Errorf("activity: restrict log: %w", err)
	}
	return nil
}
