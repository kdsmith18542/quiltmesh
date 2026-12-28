package governor

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"
)

// Lease errors are content-free metadata errors.
var (
	ErrLeaseNotFound = errors.New("lease not found or already revoked")
	ErrLeaseExpired  = errors.New("lease expired")
	ErrLeaseRequired = errors.New("donor work requires a valid lease")
	ErrSharedModeOff = errors.New("Shared mode is off")
)

// Lease is a short-lived grant that must be renewed by the governor; if it
// lapses/expires the donor must refuse/stop work (fail closed).
type Lease struct {
	ID        string    `json:"id"`
	GrantedAt time.Time `json:"grantedAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type leaseEntry struct {
	grantedAt time.Time
	expiresAt time.Time
}

// LeaseManager tracks finite donor work leases. Expiry is strict:
// now < ExpiresAt is valid; at/after expiry the lease is invalid and removed.
type LeaseManager struct {
	mu     sync.Mutex
	ttl    time.Duration
	leases map[string]leaseEntry
}

// NewLeaseManager creates a lease manager with ttl (must be >0).
func NewLeaseManager(ttl time.Duration) (*LeaseManager, error) {
	if ttl <= 0 {
		return nil, errors.New("lease ttl must be positive")
	}
	return &LeaseManager{ttl: ttl, leases: map[string]leaseEntry{}}, nil
}

func (m *LeaseManager) TTL() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ttl
}

// SetTTL updates the TTL for new grants/renewals. When it shrinks, existing
// leases are cut to the new TTL counted from their last renewal.
func (m *LeaseManager) SetTTL(ttl time.Duration) error {
	if ttl <= 0 {
		return errors.New("lease ttl must be positive")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cut := m.ttl - ttl; cut > 0 {
		for id, e := range m.leases {
			e.expiresAt = e.expiresAt.Add(-cut)
			m.leases[id] = e
		}
	}
	m.ttl = ttl
	return nil
}

func randomLeaseID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "lease-" + hex.EncodeToString(raw[:]), nil
}

// Grant issues a new lease starting at now and expiring at now+TTL.
func (m *LeaseManager) Grant(now time.Time) (Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ttl <= 0 {
		return Lease{}, errors.New("lease ttl is not configured")
	}
	id, err := randomLeaseID()
	if err != nil {
		return Lease{}, err
	}
	now = now.UTC()
	expires := now.Add(m.ttl)
	m.leases[id] = leaseEntry{grantedAt: now, expiresAt: expires}
	return Lease{ID: id, GrantedAt: now, ExpiresAt: expires}, nil
}

// Renew extends an unexpired lease from now. Expired or unknown leases cannot
// be renewed; the caller must request a fresh lease/admission.
func (m *LeaseManager) Renew(id string, now time.Time) (Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.leases[id]
	if !ok {
		return Lease{}, ErrLeaseNotFound
	}
	now = now.UTC()
	if !now.Before(e.expiresAt) {
		delete(m.leases, id)
		return Lease{}, ErrLeaseExpired
	}
	e.expiresAt = now.Add(m.ttl)
	m.leases[id] = e
	return Lease{ID: id, GrantedAt: e.grantedAt, ExpiresAt: e.expiresAt}, nil
}

// Validate checks a lease at now. Empty ids fail closed with ErrLeaseRequired.
func (m *LeaseManager) Validate(id string, now time.Time) error {
	if id == "" {
		return ErrLeaseRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.leases[id]
	if !ok {
		return ErrLeaseNotFound
	}
	if !now.UTC().Before(e.expiresAt) {
		delete(m.leases, id)
		return ErrLeaseExpired
	}
	return nil
}

// Revoke removes one lease.
func (m *LeaseManager) Revoke(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.leases, id)
}

// RevokeAll clears all leases immediately (Shared mode off/foreground stop).
func (m *LeaseManager) RevokeAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leases = map[string]leaseEntry{}
}

// Import mirrors an externally granted lease into this manager. Callers must
// only pass leases authorized by the governor watchdog; expiry is still
// enforced strictly against the supplied timestamps.
func (m *LeaseManager) Import(l Lease) {
	if l.ID == "" {
		return
	}
	granted := l.GrantedAt.UTC()
	expires := l.ExpiresAt.UTC()
	if !expires.After(granted) {
		return
	}
	m.mu.Lock()
	m.leases[l.ID] = leaseEntry{grantedAt: granted, expiresAt: expires}
	m.mu.Unlock()
}

// Active returns unexpired leases sorted by ID and prunes expired entries.
func (m *LeaseManager) Active(now time.Time) []Lease {
	m.mu.Lock()
	defer m.mu.Unlock()
	now = now.UTC()
	out := make([]Lease, 0, len(m.leases))
	for id, e := range m.leases {
		if !now.Before(e.expiresAt) {
			delete(m.leases, id)
			continue
		}
		out = append(out, Lease{ID: id, GrantedAt: e.grantedAt, ExpiresAt: e.expiresAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
