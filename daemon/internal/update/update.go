// Package update implements threshold-signed update/release verification and
// rollback/delay protection primitives from 03 / 06 #13: hybrid Ed25519+ML-DSA-65
// release envelopes requiring 2-of-3 pinned signer identities (all pinned
// signatures for emergency releases), a 48-hour logged/observed delay before
// install, monotonic per-channel sequence rollback protection, strict 0600
// state persistence and fail-closed error handling. It never modifies the
// governor envelope or enables Shared mode/caps.
package update

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

const (
	ReleasePayloadType = "application/vnd.quiltmesh.release+json; v=0"
	SchemaVersion      = 0
	NormalThreshold    = 2
	EmergencyThreshold = 3
	LogDelay           = 48 * time.Hour
	MaxClockSkew       = 5 * time.Minute
	MaxArtifacts       = 32
	MaxURLsPerArtifact = 8
	MaxArtifactBytes   = uint64(1) << 42
	storeVersion       = 1
	maxStoreBytes      = 4 << 20
	maxChannels        = 32
	maxKeysFileBytes   = 1 << 20
)

var (
	ErrInvalidRelease     = errors.New("update: invalid release")
	ErrReleaseFuture      = errors.New("update: release timestamp in the future")
	ErrThreshold          = errors.New("update: threshold signatures not met")
	ErrEmergencyThreshold = errors.New("update: emergency release requires all pinned keys")
	ErrUnknownSigner      = errors.New("update: envelope contains an unknown signature key")
	ErrRollback           = errors.New("update: release sequence rollback/conflict")
	ErrAlreadyInstalled   = errors.New("update: release already installed")
	ErrDelayNotElapsed    = errors.New("update: release delay has not elapsed")
	ErrNotPending         = errors.New("update: release is not the pending candidate")
	ErrClockRollback      = errors.New("update: local clock moved before pending first-seen")
	ErrInvalidManager     = errors.New("update: invalid update manager config")
	ErrInvalidStateFile   = errors.New("update: invalid update state file")
)

var (
	versionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]{1,64})?$`)
	channelRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	targetRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	shaRE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hashRE    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type Artifact struct {
	Target string   `json:"target"`
	Size   uint64   `json:"size"`
	SHA256 string   `json:"sha256"`
	URLs   []string `json:"urls"`
}

type Release struct {
	V           int        `json:"v"`
	Sequence    uint64     `json:"sequence"`
	Version     string     `json:"version"`
	Channel     string     `json:"channel"`
	CreatedAt   time.Time  `json:"created_at"`
	Emergency   bool       `json:"emergency,omitempty"`
	Artifacts   []Artifact `json:"artifacts"`
	SBOMHash    string     `json:"sbom_hash"`
	NotesDigest string     `json:"notes_digest,omitempty"`
}

func validHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return false
	}
	return true
}

func ValidateRelease(r *Release) error {
	if r == nil || r.V != SchemaVersion {
		return ErrInvalidRelease
	}
	if r.Sequence == 0 || !versionRE.MatchString(r.Version) || !channelRE.MatchString(r.Channel) || r.CreatedAt.IsZero() {
		return ErrInvalidRelease
	}
	if len(r.Artifacts) == 0 || len(r.Artifacts) > MaxArtifacts {
		return ErrInvalidRelease
	}
	targets := map[string]bool{}
	for _, a := range r.Artifacts {
		if !targetRE.MatchString(a.Target) || strings.Contains(a.Target, "..") || strings.HasPrefix(a.Target, "/") {
			return ErrInvalidRelease
		}
		key := strings.ToLower(a.Target)
		if targets[key] {
			return ErrInvalidRelease
		}
		targets[key] = true
		if a.Size == 0 || a.Size > MaxArtifactBytes || !shaRE.MatchString(a.SHA256) {
			return ErrInvalidRelease
		}
		if len(a.URLs) == 0 || len(a.URLs) > MaxURLsPerArtifact {
			return ErrInvalidRelease
		}
		for _, u := range a.URLs {
			if !validHTTPS(u) {
				return ErrInvalidRelease
			}
		}
	}
	if !hashRE.MatchString(r.SBOMHash) {
		return ErrInvalidRelease
	}
	if r.NotesDigest != "" && !hashRE.MatchString(r.NotesDigest) {
		return ErrInvalidRelease
	}
	return nil
}

// SignRelease signs one canonical release payload with one or more hybrid
// signer identities, combining all signatures into one DSSE envelope.
func SignRelease(signers []*provenance.Signer, rel *Release) (*provenance.Envelope, error) {
	if err := ValidateRelease(rel); err != nil {
		return nil, err
	}
	if len(signers) == 0 || len(signers) > 16 {
		return nil, ErrThreshold
	}
	payload, err := manifest.CanonicalJSON(rel)
	if err != nil {
		return nil, err
	}
	var env *provenance.Envelope
	seen := map[string]bool{}
	for _, s := range signers {
		if s == nil || len(s.Ed25519) == 0 || s.MLDSA65 == nil {
			return nil, ErrThreshold
		}
		part, err := s.Sign(ReleasePayloadType, payload)
		if err != nil {
			return nil, err
		}
		if env == nil {
			env = &provenance.Envelope{PayloadType: ReleasePayloadType, Payload: part.Payload}
		} else if env.Payload != part.Payload {
			return nil, ErrInvalidRelease
		}
		for _, sig := range part.Signatures {
			if seen[sig.KeyID] {
				return nil, ErrThreshold
			}
			seen[sig.KeyID] = true
			env.Signatures = append(env.Signatures, sig)
		}
	}
	return env, nil
}

// VerifiedRelease is a release whose threshold signatures and metadata passed.
type VerifiedRelease struct {
	Release       Release
	SignedBy      []string
	PayloadDigest string
}

// VerifyRelease checks strict canonical payload, metadata bounds, pinned-key
// threshold, unknown signatures and emergency all-keys threshold.
func VerifyRelease(env *provenance.Envelope, pinned []provenance.SignerKeys, now time.Time) (*VerifiedRelease, error) {
	if len(pinned) < NormalThreshold {
		return nil, ErrThreshold
	}
	seenKeys := map[provenance.SignerKeys]bool{}
	for _, k := range pinned {
		if err := provenance.ValidateSignerKeys(k); err != nil || seenKeys[k] {
			return nil, ErrThreshold
		}
		seenKeys[k] = true
	}
	if now.IsZero() {
		now = time.Now()
	}
	verified, err := provenance.VerifyEnvelope(env, ReleasePayloadType)
	if err != nil {
		return nil, err
	}
	var rel Release
	if err := json.Unmarshal(verified.Payload, &rel); err != nil {
		return nil, ErrInvalidRelease
	}
	canonical, err := manifest.CanonicalJSON(&rel)
	if err != nil || !bytes.Equal(canonical, verified.Payload) {
		return nil, provenance.ErrCanonicalMismatch
	}
	if err := ValidateRelease(&rel); err != nil {
		return nil, err
	}
	if rel.CreatedAt.After(now.Add(MaxClockSkew)) {
		return nil, ErrReleaseFuture
	}
	knownEd := map[string]bool{}
	knownML := map[string]bool{}
	for _, k := range pinned {
		knownEd[k.Ed25519] = true
		knownML[k.MLDSA65] = true
	}
	for id := range verified.Ed25519 {
		if !knownEd[id] {
			return nil, ErrUnknownSigner
		}
	}
	for id := range verified.MLDSA65 {
		if !knownML[id] {
			return nil, ErrUnknownSigner
		}
	}
	signedBy := make([]string, 0, len(pinned))
	for i, k := range pinned {
		if verified.HasSigner(k) {
			signedBy = append(signedBy, fmt.Sprintf("pinned-%d", i))
		}
	}
	if rel.Emergency {
		if len(pinned) < EmergencyThreshold || len(signedBy) != len(pinned) {
			return nil, ErrEmergencyThreshold
		}
	} else if len(signedBy) < NormalThreshold {
		return nil, ErrThreshold
	}
	sum := sha256.Sum256(verified.Payload)
	return &VerifiedRelease{
		Release: rel, SignedBy: signedBy, PayloadDigest: "sha256:" + hex.EncodeToString(sum[:]),
	}, nil
}

type channelState struct {
	InstalledSequence uint64    `json:"installed_sequence,omitempty"`
	InstalledDigest   string    `json:"installed_digest,omitempty"`
	PendingSequence   uint64    `json:"pending_sequence,omitempty"`
	PendingDigest     string    `json:"pending_digest,omitempty"`
	PendingFirstSeen  time.Time `json:"pending_first_seen,omitempty"`
	HighestSeen       uint64    `json:"highest_seen_sequence,omitempty"`
}

type managerFile struct {
	Version  int                      `json:"version"`
	Channels map[string]*channelState `json:"channels"`
}

// Decision is returned by Observe/MarkInstalled with metadata-only state.
type Decision struct {
	State        string `json:"state"` // installed | pending | eligible
	Release      VerifiedRelease
	InstallAfter time.Time `json:"install_after"`
}

type ManagerConfig struct {
	Path       string
	PinnedKeys []provenance.SignerKeys
	Now        func() time.Time
	Delay      time.Duration
}

// Manager persists monotonic release state per channel and enforces delay and
// rollback rules. It does not install binaries itself.
type Manager struct {
	mu       sync.Mutex
	path     string
	pinned   []provenance.SignerKeys
	now      func() time.Time
	delay    time.Duration
	channels map[string]*channelState
}

// OpenManager loads or creates strict private update state.
func OpenManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.Path == "" || len(cfg.PinnedKeys) < NormalThreshold {
		return nil, ErrInvalidManager
	}
	seen := map[provenance.SignerKeys]bool{}
	for _, k := range cfg.PinnedKeys {
		if err := provenance.ValidateSignerKeys(k); err != nil || seen[k] {
			return nil, ErrInvalidManager
		}
		seen[k] = true
	}
	delay := cfg.Delay
	if delay == 0 {
		delay = LogDelay
	}
	if delay < 0 || delay > 30*24*time.Hour {
		return nil, ErrInvalidManager
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	dir := filepath.Dir(cfg.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if dir != "." && dir != string(filepath.Separator) {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, ErrInvalidStateFile
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}
	m := &Manager{
		path: cfg.Path, pinned: append([]provenance.SignerKeys(nil), cfg.PinnedKeys...),
		now: now, delay: delay, channels: map[string]*channelState{},
	}
	info, err := os.Lstat(cfg.Path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !securefile.Private(cfg.Path, info) || info.Size() > maxStoreBytes {
		return nil, ErrInvalidStateFile
	}
	raw, err := os.ReadFile(cfg.Path)
	if err != nil {
		return nil, err
	}
	var f managerFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, ErrInvalidStateFile
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidStateFile
	}
	if f.Version != storeVersion || len(f.Channels) > maxChannels {
		return nil, ErrInvalidStateFile
	}
	for ch, st := range f.Channels {
		if !channelRE.MatchString(ch) || st == nil {
			return nil, ErrInvalidStateFile
		}
		if st.InstalledSequence > st.HighestSeen ||
			(st.InstalledDigest != "" && !hashRE.MatchString(st.InstalledDigest)) ||
			(st.InstalledSequence == 0) != (st.InstalledDigest == "") {
			return nil, ErrInvalidStateFile
		}
		if st.PendingSequence == 0 {
			if st.PendingDigest != "" || !st.PendingFirstSeen.IsZero() {
				return nil, ErrInvalidStateFile
			}
		} else {
			if st.PendingSequence > st.HighestSeen || st.PendingSequence <= st.InstalledSequence ||
				!hashRE.MatchString(st.PendingDigest) || st.PendingFirstSeen.IsZero() {
				return nil, ErrInvalidStateFile
			}
		}
	}
	if f.Channels != nil {
		m.channels = f.Channels
	}
	return m, nil
}

func (m *Manager) saveLocked() error {
	raw, err := json.MarshalIndent(managerFile{Version: storeVersion, Channels: m.channels}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(raw) > maxStoreBytes {
		return ErrInvalidStateFile
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := securefile.Restrict(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, m.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return securefile.Restrict(m.path)
}

// Observe verifies a release and records its first-seen time. It returns
// pending until the delay elapses, eligible once it may be installed, or
// installed for the same already-installed release; rollback/conflicts fail.
func (m *Manager) Observe(env *provenance.Envelope) (Decision, error) {
	if m == nil {
		return Decision{}, ErrInvalidManager
	}
	now := m.now().UTC()
	vr, err := VerifyRelease(env, m.pinned, now)
	if err != nil {
		return Decision{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := vr.Release.Channel
	st, ok := m.channels[ch]
	if !ok {
		if len(m.channels) >= maxChannels {
			return Decision{}, ErrInvalidStateFile
		}
		st = &channelState{}
	}
	if st.InstalledSequence > 0 {
		if vr.Release.Sequence < st.InstalledSequence {
			return Decision{}, ErrRollback
		}
		if vr.Release.Sequence == st.InstalledSequence {
			if vr.PayloadDigest != st.InstalledDigest {
				return Decision{}, ErrRollback
			}
			return Decision{State: "installed", Release: *vr}, nil
		}
	}
	if vr.Release.Sequence < st.HighestSeen {
		return Decision{}, ErrRollback
	}
	if vr.Release.Sequence == st.HighestSeen {
		if st.PendingSequence == 0 {
			return Decision{}, ErrRollback
		}
		if st.PendingSequence != vr.Release.Sequence || st.PendingDigest != vr.PayloadDigest {
			return Decision{}, ErrRollback
		}
		if now.Before(st.PendingFirstSeen) {
			return Decision{}, ErrClockRollback
		}
	} else {
		// New highest sequence: start/persist first-seen time.
		st.HighestSeen = vr.Release.Sequence
		st.PendingSequence = vr.Release.Sequence
		st.PendingDigest = vr.PayloadDigest
		st.PendingFirstSeen = now
		m.channels[ch] = st
		if err := m.saveLocked(); err != nil {
			return Decision{}, err
		}
	}
	installAfter := st.PendingFirstSeen.Add(m.delay)
	if vr.Release.Emergency {
		installAfter = st.PendingFirstSeen
	}
	state := "eligible"
	if now.Before(installAfter) {
		state = "pending"
	}
	return Decision{State: state, Release: *vr, InstallAfter: installAfter}, nil
}

// MarkInstalled commits a previously observed eligible release.
func (m *Manager) MarkInstalled(env *provenance.Envelope) (Decision, error) {
	if m == nil {
		return Decision{}, ErrInvalidManager
	}
	now := m.now().UTC()
	vr, err := VerifyRelease(env, m.pinned, now)
	if err != nil {
		return Decision{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.channels[vr.Release.Channel]
	if !ok {
		return Decision{}, ErrNotPending
	}
	if st.InstalledSequence == vr.Release.Sequence && st.InstalledDigest == vr.PayloadDigest {
		return Decision{State: "installed", Release: *vr}, nil
	}
	if st.PendingSequence != vr.Release.Sequence || st.PendingDigest != vr.PayloadDigest {
		return Decision{}, ErrNotPending
	}
	if now.Before(st.PendingFirstSeen) {
		return Decision{}, ErrClockRollback
	}
	installAfter := st.PendingFirstSeen.Add(m.delay)
	if vr.Release.Emergency {
		installAfter = st.PendingFirstSeen
	}
	if now.Before(installAfter) {
		return Decision{}, ErrDelayNotElapsed
	}
	st.InstalledSequence = vr.Release.Sequence
	st.InstalledDigest = vr.PayloadDigest
	st.PendingSequence = 0
	st.PendingDigest = ""
	st.PendingFirstSeen = time.Time{}
	if err := m.saveLocked(); err != nil {
		return Decision{}, err
	}
	return Decision{State: "installed", Release: *vr, InstallAfter: installAfter}, nil
}

// ChannelStatus returns metadata state for one channel (or empty).
type ChannelStatus struct {
	InstalledSequence uint64    `json:"installed_sequence"`
	InstalledDigest   string    `json:"installed_digest,omitempty"`
	PendingSequence   uint64    `json:"pending_sequence,omitempty"`
	PendingDigest     string    `json:"pending_digest,omitempty"`
	PendingFirstSeen  time.Time `json:"pending_first_seen,omitempty"`
	HighestSeen       uint64    `json:"highest_seen_sequence,omitempty"`
}

type ChannelStateInfo struct {
	Channel string `json:"channel"`
	ChannelStatus
}

// Statuses returns sorted per-channel metadata state.
func (m *Manager) Statuses() []ChannelStateInfo {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.channels))
	for name := range m.channels {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ChannelStateInfo, 0, len(names))
	for _, name := range names {
		st := m.channels[name]
		out = append(out, ChannelStateInfo{
			Channel: name,
			ChannelStatus: ChannelStatus{
				InstalledSequence: st.InstalledSequence, InstalledDigest: st.InstalledDigest,
				PendingSequence: st.PendingSequence, PendingDigest: st.PendingDigest,
				PendingFirstSeen: st.PendingFirstSeen, HighestSeen: st.HighestSeen,
			},
		})
	}
	return out
}

func (m *Manager) Status(channel string) ChannelStatus {
	if m == nil {
		return ChannelStatus{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.channels[channel]
	if st == nil {
		return ChannelStatus{}
	}
	return ChannelStatus{
		InstalledSequence: st.InstalledSequence, InstalledDigest: st.InstalledDigest,
		PendingSequence: st.PendingSequence, PendingDigest: st.PendingDigest,
		PendingFirstSeen: st.PendingFirstSeen, HighestSeen: st.HighestSeen,
	}
}

// LoadKeysFile reads strict pinned update signer identities:
// {"schema":0,"update_keys":[{ed25519,mldsa65}...]}.
func LoadKeysFile(path string) ([]provenance.SignerKeys, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxKeysFileBytes {
		return nil, ErrInvalidManager
	}
	var f struct {
		Schema int                     `json:"schema"`
		Keys   []provenance.SignerKeys `json:"update_keys"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, ErrInvalidManager
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidManager
	}
	if f.Schema != SchemaVersion || len(f.Keys) < NormalThreshold {
		return nil, ErrInvalidManager
	}
	seen := map[provenance.SignerKeys]bool{}
	for _, k := range f.Keys {
		if err := provenance.ValidateSignerKeys(k); err != nil || seen[k] {
			return nil, ErrInvalidManager
		}
		seen[k] = true
	}
	// Keep deterministic ordering separate from input order for predictable
	// signatures/IDs.
	out := append([]provenance.SignerKeys(nil), f.Keys...)
	sort.Slice(out, func(i, j int) bool { return out[i].Ed25519 < out[j].Ed25519 })
	return out, nil
}
