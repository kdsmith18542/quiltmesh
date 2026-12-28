package watchdog

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

// ServerConfig configures the loopback governor watchdog IPC server.
type ServerConfig struct {
	Store       *EnvelopeStore
	APIToken    string
	NativeToken string
	// GuardTTL bounds how long a supervisor guard report is trusted. Zero
	// defaults to 5 seconds; stale/unknown guards fail closed.
	GuardTTL time.Duration
	Now      func() time.Time
	// GPUSampler and KillProcess are optional injection points for the
	// GPU/VRAM resource monitor (tests use deterministic fakes; production
	// defaults to nvidia-smi sampling and OS process kill).
	GPUSampler  hardware.GPUSampler
	KillProcess func(pid int) error
	// HostMetered measures the connection outside the daemon sandbox so a
	// sandboxed daemon can use the answer even when its own probe fails.
	HostMetered func() hardware.MeteredState
}

// Server is the authoritative watchdog governor. It owns envelope persistence,
// lease issuance/renewal/expiry and native-token-gated raises via loopback IPC.
type Server struct {
	mu         sync.Mutex
	store      *EnvelopeStore
	gov        *governor.Governor
	monitor    *governor.ResourceMonitor
	activity   *activity.Log
	apiToken   string
	nativeTok  string
	guardTTL   time.Duration
	now        func() time.Time
	instanceID string

	guards       governor.GuardState
	guardsAt     time.Time
	guardsSet    bool
	guardAllowed bool
	guardReason  governor.DenyReason
	guardLogged  bool
	sandbox      any
	onEnvelope   func(governor.Envelope)
	hostMetered  func() hardware.MeteredState
}

// NewServer opens the persisted envelope and creates the watchdog server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("watchdog: missing envelope store")
	}
	if strings.TrimSpace(cfg.APIToken) == "" || strings.TrimSpace(cfg.NativeToken) == "" {
		return nil, errors.New("watchdog: missing api/native token")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	ttl := cfg.GuardTTL
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	env, err := cfg.Store.Load()
	if err != nil {
		return nil, err
	}
	gov, err := governor.New(env, now())
	if err != nil {
		return nil, err
	}
	act, err := activity.Open(filepath.Join(filepath.Dir(cfg.Store.Path()), "activity.json"))
	if err != nil {
		return nil, err
	}
	id, err := randomHex16()
	if err != nil {
		return nil, err
	}
	s := &Server{
		store:       cfg.Store,
		gov:         gov,
		activity:    act,
		apiToken:    cfg.APIToken,
		nativeTok:   cfg.NativeToken,
		guardTTL:    ttl,
		now:         now,
		instanceID:  id,
		hostMetered: cfg.HostMetered,
	}
	monitor, err := governor.NewResourceMonitor(governor.ResourceMonitorConfig{
		Governor: gov,
		Sampler:  cfg.GPUSampler,
		Now:      now,
		Kill:     cfg.KillProcess,
		OnKill:   s.recordMonitorKill,
	})
	if err != nil {
		return nil, err
	}
	s.monitor = monitor
	return s, nil
}

func (s *Server) recordActivity(e activity.Event) {
	if e.Time.IsZero() {
		e.Time = s.now().UTC()
	}
	_ = s.activity.Add(e)
}

func (s *Server) recordMonitorKill(reason governor.DenyReason, bytes uint64) {
	s.recordActivity(activity.Event{
		Kind:    "resource",
		Outcome: "killed",
		Reason:  string(reason),
		Bytes:   bytes,
	})
}

// InstanceID returns this watchdog process's random instance identifier.
func (s *Server) InstanceID() string { return s.instanceID }

// Envelope returns the current authoritative envelope (not a network call).
func (s *Server) Envelope() governor.Envelope { return s.gov.Envelope() }

// RevokeAllLeases revokes all active donor leases immediately.
func (s *Server) RevokeAllLeases() { s.gov.RevokeAllLeases() }

// SetSandboxReport publishes the latest OS supervisor/sandbox report in
// metadata-only status responses.
func (s *Server) SetSandboxReport(report any) {
	s.mu.Lock()
	s.sandbox = report
	s.mu.Unlock()
}

// SetEnvelopeObserver registers a callback invoked after a successful
// persisted envelope update (lower-only UI or native approval).
func (s *Server) SetEnvelopeObserver(fn func(governor.Envelope)) {
	s.mu.Lock()
	s.onEnvelope = fn
	s.mu.Unlock()
}

// Snapshot returns metadata-only governor state.
func (s *Server) Snapshot() governor.GovernorSnapshot {
	return s.gov.Snapshot(s.now())
}

// Monitor returns the watchdog's GPU/VRAM resource monitor.
func (s *Server) Monitor() *governor.ResourceMonitor { return s.monitor }

// RunMonitor runs the GPU/VRAM sampling loop until ctx is cancelled.
func (s *Server) RunMonitor(ctx context.Context, interval time.Duration) {
	s.monitor.Run(ctx, interval)
}

// Handler returns the authenticated loopback HTTP API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", s.handleHealth)
	mux.HandleFunc("GET /v1/envelope", s.handleEnvelopeGet)
	mux.HandleFunc("PUT /v1/envelope", s.handleEnvelopeUI)
	mux.HandleFunc("PUT /v1/envelope/native", s.handleEnvelopeNative)
	mux.HandleFunc("PUT /v1/guards", s.handleGuardsPut)
	mux.HandleFunc("GET /v1/status", s.handleStatus)
	mux.HandleFunc("GET /v1/host/metered", s.handleHostMetered)
	mux.HandleFunc("POST /v1/admit", s.handleAdmit)
	mux.HandleFunc("POST /v1/quantum", s.handleQuantum)
	mux.HandleFunc("POST /v1/preempt", s.handlePreempt)
	mux.HandleFunc("POST /v1/debit", s.handleDebit)
	mux.HandleFunc("POST /v1/leases", s.handleLeaseGrant)
	mux.HandleFunc("POST /v1/leases/revoke-all", s.handleLeaseRevokeAll)
	mux.HandleFunc("POST /v1/leases/{id}/renew", s.handleLeaseRenew)
	mux.HandleFunc("DELETE /v1/leases/{id}", s.handleLeaseRevoke)
	mux.HandleFunc("POST /v1/processes", s.handleProcessTrack)
	mux.HandleFunc("DELETE /v1/processes/{pid}", s.handleProcessUntrack)
	mux.HandleFunc("GET /v1/activity", s.handleActivity)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// No browser page should talk to the governor IPC; rejecting Origin
		// also keeps injected web UIs from trying cross-origin requests.
		if r.Header.Get("Origin") != "" {
			writeErr(w, http.StatusForbidden, "origin not allowed")
			return
		}
		if r.URL.Path != "/v1/health" {
			auth := r.Header.Get("Authorization")
			tok := strings.TrimPrefix(auth, "Bearer ")
			if !strings.HasPrefix(auth, "Bearer ") ||
				subtle.ConstantTimeCompare([]byte(tok), []byte(s.apiToken)) != 1 {
				writeErr(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func decodeBody(w http.ResponseWriter, r *http.Request, max int64, dst any) bool {
	body := http.MaxBytesReader(w, r.Body, max)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON body")
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeErr(w, http.StatusBadRequest, "bad JSON body")
		return false
	}
	return true
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"instanceId": s.instanceID,
	})
}

func (s *Server) handleEnvelopeGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.gov.Envelope())
}

func (s *Server) applyEnvelope(next governor.Envelope, native bool) (governor.Envelope, error) {
	s.mu.Lock()
	cur := s.gov.Envelope()
	var out governor.Envelope
	var err error
	if native {
		out, err = governor.ApplyNativeUpdate(cur, next)
	} else {
		out, err = governor.ApplyUIUpdate(cur, next)
	}
	if err != nil {
		s.mu.Unlock()
		return governor.Envelope{}, err
	}
	if err := s.store.Save(out); err != nil {
		s.mu.Unlock()
		return governor.Envelope{}, err
	}
	if err := s.gov.SyncEnvelope(out, s.now()); err != nil {
		s.mu.Unlock()
		return governor.Envelope{}, err
	}
	obs := s.onEnvelope
	s.mu.Unlock()
	if obs != nil {
		obs(out.Clone())
	}
	mode := "ui"
	if native {
		mode = "native"
	}
	s.recordActivity(activity.Event{Kind: "governor", Outcome: "updated", Reason: mode})
	return out, nil
}

func (s *Server) handleEnvelopeUI(w http.ResponseWriter, r *http.Request) {
	var env governor.Envelope
	if !decodeBody(w, r, 32<<10, &env) {
		return
	}
	out, err := s.applyEnvelope(env, false)
	if err != nil {
		if errors.Is(err, governor.ErrNativeApprovalRequired) {
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleEnvelopeNative(w http.ResponseWriter, r *http.Request) {
	got := r.Header.Get("X-QM-Native-Approval")
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.nativeTok)) != 1 {
		writeErr(w, http.StatusForbidden, "native approval required")
		return
	}
	var env governor.Envelope
	if !decodeBody(w, r, 32<<10, &env) {
		return
	}
	out, err := s.applyEnvelope(env, true)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) guardsAllowedLocked(now time.Time) (bool, governor.DenyReason) {
	env := s.gov.Envelope()
	if !s.guardsSet {
		return false, governor.DenyGuardsStale
	}
	age := now.Sub(s.guardsAt)
	if age < 0 || age > s.guardTTL {
		return false, governor.DenyGuardsStale
	}
	return governor.EvaluateGuards(env, s.guards)
}

// recordGuardsLocked stores fresh guard inputs and revokes all leases
// immediately if the envelope/guards deny donor work. Guard state transitions
// are appended to the watchdog activity log (unchanged repeated denials do not
// flood it).
func (s *Server) recordGuardsLocked(g governor.GuardState, now time.Time) (bool, governor.DenyReason) {
	s.guards = g
	s.guardsAt = now
	s.guardsSet = true
	allowed, reason := s.guardsAllowedLocked(now)
	if !allowed {
		s.gov.RevokeAllLeases()
	}
	if !s.guardLogged || allowed != s.guardAllowed || reason != s.guardReason {
		if !allowed {
			s.recordActivity(activity.Event{Kind: "guard", Outcome: "paused", Reason: string(reason)})
		} else if s.guardLogged && !s.guardAllowed {
			s.recordActivity(activity.Event{Kind: "guard", Outcome: "resumed"})
		}
	}
	s.guardAllowed = allowed
	s.guardReason = reason
	s.guardLogged = true
	return allowed, reason
}

func (s *Server) handleGuardsPut(w http.ResponseWriter, r *http.Request) {
	var g governor.GuardState
	if !decodeBody(w, r, 4<<10, &g) {
		return
	}
	s.mu.Lock()
	allowed, reason := s.recordGuardsLocked(g, s.now())
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"allowed": allowed,
		"reason":  reason,
	})
}

func (s *Server) handleHostMetered(w http.ResponseWriter, r *http.Request) {
	state := hardware.MeteredUnknown
	if s.hostMetered != nil {
		state = s.hostMetered()
	}
	if state != hardware.MeteredYes && state != hardware.MeteredNo {
		state = hardware.MeteredUnknown
	}
	writeJSON(w, http.StatusOK, map[string]any{"metered": state})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	now := s.now()
	allowed, reason := s.guardsAllowedLocked(now)
	sandbox := s.sandbox
	s.mu.Unlock()
	resp := map[string]any{
		"instanceId":    s.instanceID,
		"envelope":      s.gov.Envelope(),
		"governor":      s.gov.Snapshot(now),
		"guardsAllowed": allowed,
		"guardReason":   reason,
	}
	if sandbox != nil {
		resp["sandbox"] = sandbox
	}
	writeJSON(w, http.StatusOK, resp)
}

type admitRPC struct {
	Request governor.AdmissionRequest `json:"request"`
	Limits  governor.AdmissionLimits  `json:"limits"`
	Guards  governor.GuardState       `json:"guards"`
}

func (s *Server) handleAdmit(w http.ResponseWriter, r *http.Request) {
	var req admitRPC
	if !decodeBody(w, r, 32<<10, &req) {
		return
	}
	s.mu.Lock()
	now := s.now()
	s.recordGuardsLocked(req.Guards, now)
	decision := s.gov.Admit(req.Request, req.Limits, req.Guards, now)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, decision)
}

type quantumRPC struct {
	LeaseID  string                `json:"leaseId"`
	Resource governor.ResourceKind `json:"resource"`
	Guards   governor.GuardState   `json:"guards"`
	Quantum  time.Duration         `json:"quantum,omitempty"`
}

type allowedResponse struct {
	Allowed bool                `json:"allowed"`
	Reason  governor.DenyReason `json:"reason,omitempty"`
}

func (s *Server) handleQuantum(w http.ResponseWriter, r *http.Request) {
	var req quantumRPC
	if !decodeBody(w, r, 8<<10, &req) {
		return
	}
	s.mu.Lock()
	now := s.now()
	s.recordGuardsLocked(req.Guards, now)
	ok, reason := s.gov.CanStartQuantum(req.LeaseID, req.Resource, req.Guards, now, req.Quantum)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, allowedResponse{Allowed: ok, Reason: reason})
}

func (s *Server) handlePreempt(w http.ResponseWriter, r *http.Request) {
	var req quantumRPC
	if !decodeBody(w, r, 8<<10, &req) {
		return
	}
	s.mu.Lock()
	now := s.now()
	s.recordGuardsLocked(req.Guards, now)
	ok, reason := s.gov.NextQuantumAllowed(req.LeaseID, req.Resource, req.Guards, now)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, allowedResponse{Allowed: ok, Reason: reason})
}

type debitRPC struct {
	Resource governor.ResourceKind `json:"resource"`
	Wall     time.Duration         `json:"wall,omitempty"`
	Actual   time.Duration         `json:"actual"`
}

func (s *Server) handleDebit(w http.ResponseWriter, r *http.Request) {
	var req debitRPC
	if !decodeBody(w, r, 8<<10, &req) {
		return
	}
	var (
		result governor.DebitResult
		err    error
	)
	if req.Wall > 0 {
		result, err = s.gov.DebitInterval(req.Resource, s.now(), req.Wall, req.Actual)
	} else {
		result, err = s.gov.Debit(req.Resource, s.now(), req.Actual)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleLeaseGrant(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > 0 {
		var empty struct{}
		if !decodeBody(w, r, 1<<10, &empty) {
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	allowed, reason := s.guardsAllowedLocked(now)
	if !s.gov.Envelope().Active() {
		writeErr(w, http.StatusForbidden, string(governor.DenySharedModeOff))
		return
	}
	if !allowed {
		s.gov.RevokeAllLeases()
		writeErr(w, http.StatusForbidden, string(reason))
		return
	}
	lease, err := s.gov.GrantLease(now)
	if err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, lease)
}

func (s *Server) handleLeaseRenew(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.gov.Envelope().Active() {
		s.gov.RevokeAllLeases()
		writeErr(w, http.StatusForbidden, string(governor.DenySharedModeOff))
		return
	}
	allowed, reason := s.guardsAllowedLocked(now)
	if !allowed {
		s.gov.RevokeAllLeases()
		writeErr(w, http.StatusForbidden, string(reason))
		return
	}
	lease, err := s.gov.RenewLease(id, now)
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, governor.ErrLeaseNotFound) || errors.Is(err, governor.ErrLeaseExpired) {
			status = http.StatusNotFound
		}
		writeErr(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, lease)
}

func (s *Server) handleLeaseRevoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.gov.RevokeLease(id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleLeaseRevokeAll(w http.ResponseWriter, r *http.Request) {
	s.gov.RevokeAllLeases()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type processTrackRPC struct {
	LeaseID string `json:"leaseId"`
	PID     int    `json:"pid"`
}

// handleProcessTrack registers a Shared donor PID with the resource monitor
// under an active lease; untracked/Local processes are never monitored or
// killed.
func (s *Server) handleProcessTrack(w http.ResponseWriter, r *http.Request) {
	var req processTrackRPC
	if !decodeBody(w, r, 1<<10, &req) {
		return
	}
	if err := s.monitor.TrackProcess(req.LeaseID, req.PID); err != nil {
		switch {
		case errors.Is(err, governor.ErrSharedModeOff),
			errors.Is(err, governor.ErrLeaseRequired),
			errors.Is(err, governor.ErrLeaseNotFound),
			errors.Is(err, governor.ErrLeaseExpired):
			writeErr(w, http.StatusForbidden, err.Error())
		default:
			writeErr(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleProcessUntrack(w http.ResponseWriter, r *http.Request) {
	pid, err := strconv.Atoi(r.PathValue("pid"))
	if err != nil || pid <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid pid")
		return
	}
	s.monitor.UntrackProcess(pid)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > activity.DefaultMaxEvents {
			writeErr(w, http.StatusBadRequest, "limit must be between 1 and 200")
			return
		}
		limit = n
	}
	events := s.activity.List(limit)
	if events == nil {
		events = []activity.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

// DecodeEnvelopeStrict is shared by tests/client parsing.
func DecodeEnvelopeStrict(raw []byte) (governor.Envelope, error) {
	env, err := decodeStrictEnvelope(raw)
	if err != nil {
		return governor.Envelope{}, fmt.Errorf("governor envelope: %w", err)
	}
	return env, nil
}
