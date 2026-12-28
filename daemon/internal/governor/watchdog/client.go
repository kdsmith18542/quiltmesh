package watchdog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

// updateTimeout is how long an envelope update may take. The watchdog saves it,
// then applies the new limits to the running daemon before it answers, which
// may take systemd up to 5 seconds. It stays below the app's 10 seconds.
const updateTimeout = 8 * time.Second

// ClientConfig configures the daemon-side watchdog IPC client.
type ClientConfig struct {
	URL   string
	Token string
	// Pipe optionally selects a Windows named-pipe endpoint for watchdog IPC
	// (used by the AppContainer-sandboxed daemon). URL remains required and is
	// used as the request base/Host; the transport dials the pipe instead of
	// loopback TCP.
	Pipe       string
	Now        func() time.Time
	HTTPClient *http.Client
}

// Client is the daemon-side adapter for the separate governor watchdog. It
// keeps a local mirror of the authoritative envelope/duty/lease expiry for
// fast gate checks, while lease grant/renew/revoke and envelope updates are
// authorized by the watchdog over loopback IPC. Any IPC failure is fail
// closed (ErrGovernorUnavailable) for Shared work.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
	updates *http.Client
	now     func() time.Time
	mirror  *governor.Governor

	hostMeteredMu  sync.Mutex
	hostMeteredAt  time.Time
	hostMeteredVal hardware.MeteredState
}

const hostMeteredTTL = 30 * time.Second

var _ governor.Controller = (*Client)(nil)

func normalizeLoopbackURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("watchdog: governor URL must be loopback http")
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return "", errors.New("watchdog: governor URL must be loopback")
	}
	if u.Path != "" && u.Path != "/" {
		return "", errors.New("watchdog: governor URL must not have a path")
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host, "/"), nil
}

// NewClient validates the IPC URL/token, fetches the authoritative envelope
// and initializes the local mirror.
func NewClient(cfg ClientConfig) (*Client, error) {
	base, err := normalizeLoopbackURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("watchdog: missing API token")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	hc := cfg.HTTPClient
	if cfg.Pipe != "" {
		if hc != nil {
			return nil, errors.New("watchdog: Pipe and HTTPClient are mutually exclusive")
		}
		var err error
		hc, err = namedPipeHTTPClient(cfg.Pipe)
		if err != nil {
			return nil, err
		}
	}
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Second}
	}
	updates := *hc
	if updates.Timeout > 0 && updates.Timeout < updateTimeout {
		updates.Timeout = updateTimeout
	}
	c := &Client{baseURL: base, token: cfg.Token, http: hc, updates: &updates, now: now}
	env, err := c.fetchEnvelopeRaw()
	if err != nil {
		return nil, err
	}
	gov, err := governor.New(env, now())
	if err != nil {
		return nil, fmt.Errorf("%w: invalid envelope: %v", governor.ErrGovernorUnavailable, err)
	}
	c.mirror = gov
	return c, nil
}

func (c *Client) request(method, path string, body any, headers map[string]string) (int, []byte, error) {
	return c.requestWith(c.http, method, path, body, headers)
}

func (c *Client) requestWith(hc *http.Client, method, path string, body any, headers map[string]string) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.baseURL+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %v", governor.ErrGovernorUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: read response: %v", governor.ErrGovernorUnavailable, err)
	}
	return resp.StatusCode, raw, nil
}

func errorMessage(raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && strings.TrimSpace(e.Error) != "" {
		return e.Error
	}
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		return "empty governor response"
	}
	return msg
}

func (c *Client) fetchEnvelopeRaw() (governor.Envelope, error) {
	status, raw, err := c.request(http.MethodGet, "/v1/envelope", nil, nil)
	if err != nil {
		return governor.Envelope{}, err
	}
	if status != http.StatusOK {
		if status == http.StatusUnauthorized || status >= 500 {
			return governor.Envelope{}, fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
		}
		return governor.Envelope{}, fmt.Errorf("governor envelope: %s", errorMessage(raw))
	}
	env, err := DecodeEnvelopeStrict(raw)
	if err != nil {
		return governor.Envelope{}, fmt.Errorf("%w: %v", governor.ErrGovernorUnavailable, err)
	}
	return env, nil
}

// FetchEnvelope refreshes the local mirror from the watchdog.
func (c *Client) FetchEnvelope() (governor.Envelope, error) {
	env, err := c.fetchEnvelopeRaw()
	if err != nil {
		return governor.Envelope{}, err
	}
	if err := c.mirror.SyncEnvelope(env, c.now()); err != nil {
		return governor.Envelope{}, err
	}
	return env, nil
}

// UpdateUI sends a lower-only envelope update to the watchdog. Enabling
// Shared work/raising caps returns an error wrapping
// governor.ErrNativeApprovalRequired and persists nothing.
func (c *Client) UpdateUI(next governor.Envelope) (governor.Envelope, error) {
	status, raw, err := c.requestWith(c.updates, http.MethodPut, "/v1/envelope", next, nil)
	if err != nil {
		return governor.Envelope{}, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusForbidden:
		return governor.Envelope{}, fmt.Errorf("%w: %s", governor.ErrNativeApprovalRequired, errorMessage(raw))
	case http.StatusUnauthorized:
		return governor.Envelope{}, fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
	default:
		if status >= 500 {
			return governor.Envelope{}, fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
		}
		return governor.Envelope{}, fmt.Errorf("governor update rejected: %s", errorMessage(raw))
	}
	env, err := DecodeEnvelopeStrict(raw)
	if err != nil {
		return governor.Envelope{}, fmt.Errorf("%w: %v", governor.ErrGovernorUnavailable, err)
	}
	if err := c.mirror.SyncEnvelope(env, c.now()); err != nil {
		return governor.Envelope{}, err
	}
	return env, nil
}

// UpdateNative forwards a native-approved envelope with the native approval
// header; the watchdog verifies the header against its separate token file.
func (c *Client) UpdateNative(next governor.Envelope, approvalHeader string) (governor.Envelope, error) {
	headers := map[string]string{}
	if approvalHeader != "" {
		headers["X-QM-Native-Approval"] = approvalHeader
	}
	status, raw, err := c.requestWith(c.updates, http.MethodPut, "/v1/envelope/native", next, headers)
	if err != nil {
		return governor.Envelope{}, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusForbidden, http.StatusUnauthorized:
		return governor.Envelope{}, fmt.Errorf("%w: %s", governor.ErrNativeApprovalRequired, errorMessage(raw))
	default:
		if status >= 500 {
			return governor.Envelope{}, fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
		}
		return governor.Envelope{}, fmt.Errorf("native governor update rejected: %s", errorMessage(raw))
	}
	env, err := DecodeEnvelopeStrict(raw)
	if err != nil {
		return governor.Envelope{}, fmt.Errorf("%w: %v", governor.ErrGovernorUnavailable, err)
	}
	if err := c.mirror.SyncEnvelope(env, c.now()); err != nil {
		return governor.Envelope{}, err
	}
	return env, nil
}

// ReportGuards sends fresh supervisor guard inputs to the watchdog. Stale or
// denied guards cause lease grants/renewals to fail closed.
func (c *Client) ReportGuards(guards governor.GuardState) error {
	status, raw, err := c.request(http.MethodPut, "/v1/guards", guards, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		if status == http.StatusUnauthorized || status >= 500 {
			return fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
		}
		return fmt.Errorf("governor guard report rejected: %s", errorMessage(raw))
	}
	return nil
}

func (c *Client) decodeLease(status int, raw []byte) (governor.Lease, error) {
	if status != http.StatusOK && status != http.StatusCreated {
		switch {
		case status == http.StatusUnauthorized || status >= 500:
			return governor.Lease{}, fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
		default:
			return governor.Lease{}, fmt.Errorf("governor lease denied: %s", errorMessage(raw))
		}
	}
	var lease governor.Lease
	if err := json.Unmarshal(raw, &lease); err != nil {
		return governor.Lease{}, fmt.Errorf("%w: invalid lease response: %v", governor.ErrGovernorUnavailable, err)
	}
	if lease.ID == "" || !lease.ExpiresAt.After(lease.GrantedAt) {
		return governor.Lease{}, fmt.Errorf("%w: invalid lease response", governor.ErrGovernorUnavailable)
	}
	return lease, nil
}

// GrantLease requests a new donor-work lease from the watchdog.
func (c *Client) GrantLease(now time.Time) (governor.Lease, error) {
	status, raw, err := c.request(http.MethodPost, "/v1/leases", struct{}{}, nil)
	if err != nil {
		return governor.Lease{}, err
	}
	lease, err := c.decodeLease(status, raw)
	if err != nil {
		return governor.Lease{}, err
	}
	c.mirror.ImportLease(lease)
	return lease, nil
}

// RenewLease renews an active watchdog lease. Any failure revokes the local
// mirror copy immediately (fail closed).
func (c *Client) RenewLease(id string, now time.Time) (governor.Lease, error) {
	if id == "" {
		return governor.Lease{}, governor.ErrLeaseRequired
	}
	status, raw, err := c.request(http.MethodPost, "/v1/leases/"+url.PathEscape(id)+"/renew", struct{}{}, nil)
	if err != nil {
		c.mirror.RevokeLease(id)
		return governor.Lease{}, err
	}
	lease, err := c.decodeLease(status, raw)
	if err != nil {
		c.mirror.RevokeLease(id)
		return governor.Lease{}, err
	}
	c.mirror.ImportLease(lease)
	return lease, nil
}

// RevokeLease revokes a lease at the watchdog and in the local mirror.
func (c *Client) RevokeLease(id string) {
	if id == "" {
		return
	}
	_, _, _ = c.request(http.MethodDelete, "/v1/leases/"+url.PathEscape(id), nil, nil)
	c.mirror.RevokeLease(id)
}

// RevokeAllLeases revokes every active watchdog lease and clears the mirror.
func (c *Client) RevokeAllLeases() {
	_, _, _ = c.request(http.MethodPost, "/v1/leases/revoke-all", struct{}{}, nil)
	c.mirror.RevokeAllLeases()
}

// TrackProcess registers a Shared donor PID and its lease with the watchdog's
// GPU/VRAM resource monitor. IPC failure fails closed with
// ErrGovernorUnavailable so Shared execution never runs unmetered.
func (c *Client) TrackProcess(leaseID string, pid int) error {
	body := struct {
		LeaseID string `json:"leaseId"`
		PID     int    `json:"pid"`
	}{LeaseID: leaseID, PID: pid}
	status, raw, err := c.request(http.MethodPost, "/v1/processes", body, nil)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusForbidden:
		return fmt.Errorf("governor process tracking rejected: %s", errorMessage(raw))
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
	default:
		if status >= 500 {
			return fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
		}
		return fmt.Errorf("governor process tracking rejected: %s", errorMessage(raw))
	}
}

// UntrackProcess removes a PID from watchdog resource monitoring (best
// effort; the monitor ignores untracked PIDs either way).
func (c *Client) UntrackProcess(pid int) {
	if pid <= 0 {
		return
	}
	_, _, _ = c.request(http.MethodDelete, "/v1/processes/"+strconv.Itoa(pid), nil, nil)
}

// Activity returns up to limit watchdog-side metadata-only activity events
// newest first (envelope updates, guard transitions, monitor kills).
func (c *Client) Activity(limit int) ([]activity.Event, error) {
	if limit <= 0 || limit > activity.DefaultMaxEvents {
		limit = 50
	}
	status, raw, err := c.request(http.MethodGet, "/v1/activity?limit="+strconv.Itoa(limit), nil, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		if status == http.StatusUnauthorized || status >= 500 {
			return nil, fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
		}
		return nil, fmt.Errorf("governor activity rejected: %s", errorMessage(raw))
	}
	var resp struct {
		Events []activity.Event `json:"events"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("%w: invalid activity response", governor.ErrGovernorUnavailable)
	}
	if resp.Events == nil {
		resp.Events = []activity.Event{}
	}
	if len(resp.Events) > limit {
		resp.Events = resp.Events[:limit]
	}
	return resp.Events, nil
}

// HostMetered returns the governor's out-of-sandbox metered measurement,
// cached briefly because guard checks are frequent. IPC failure returns
// Unknown, which fails closed when the metered guard is enabled.
func (c *Client) HostMetered() hardware.MeteredState {
	c.hostMeteredMu.Lock()
	defer c.hostMeteredMu.Unlock()
	now := c.now()
	if !c.hostMeteredAt.IsZero() {
		if age := now.Sub(c.hostMeteredAt); age >= 0 && age < hostMeteredTTL {
			return c.hostMeteredVal
		}
	}
	state := hardware.MeteredUnknown
	status, raw, err := c.request(http.MethodGet, "/v1/host/metered", nil, nil)
	if err == nil && status == http.StatusOK {
		var resp struct {
			Metered hardware.MeteredState `json:"metered"`
		}
		if json.Unmarshal(raw, &resp) == nil {
			state = resp.Metered
		}
	}
	if state != hardware.MeteredYes && state != hardware.MeteredNo {
		state = hardware.MeteredUnknown
	}
	c.hostMeteredAt = now
	c.hostMeteredVal = state
	return state
}

// Close releases idle HTTP connections.
func (c *Client) Close() {
	if tr, ok := c.http.Transport.(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	} else {
		c.http.CloseIdleConnections()
	}
}

// Envelope returns the locally mirrored envelope.
func (c *Client) Envelope() governor.Envelope { return c.mirror.Envelope() }

// SyncEnvelope updates the local mirror with an envelope already accepted by
// the watchdog/API (hard ceilings still checked).
func (c *Client) SyncEnvelope(env governor.Envelope, now time.Time) error {
	return c.mirror.SyncEnvelope(env, now)
}

func (c *Client) GuardsAllowed(guards governor.GuardState) (bool, governor.DenyReason) {
	return c.mirror.GuardsAllowed(guards)
}

func (c *Client) NetworkWorkAllowed(leaseID string, guards governor.GuardState, now time.Time) (bool, governor.DenyReason) {
	return c.mirror.NetworkWorkAllowed(leaseID, guards, now)
}

// Admit asks the watchdog to admit/queue/deny donor work against the
// authoritative envelope, duty buckets, lease and guards. IPC failure fails
// closed with DenyGovernorUnavailable.
func (c *Client) Admit(req governor.AdmissionRequest, limits governor.AdmissionLimits, guards governor.GuardState, now time.Time) governor.AdmissionDecision {
	body := struct {
		Request governor.AdmissionRequest `json:"request"`
		Limits  governor.AdmissionLimits  `json:"limits"`
		Guards  governor.GuardState       `json:"guards"`
	}{Request: req, Limits: limits, Guards: guards}
	status, raw, err := c.request(http.MethodPost, "/v1/admit", body, nil)
	if err != nil || status != http.StatusOK {
		return governor.AdmissionDecision{Reason: governor.DenyGovernorUnavailable}
	}
	var decision governor.AdmissionDecision
	if err := json.Unmarshal(raw, &decision); err != nil {
		return governor.AdmissionDecision{Reason: governor.DenyGovernorUnavailable}
	}
	if !decision.Admitted && !decision.Queued && decision.Reason == "" {
		decision.Reason = governor.DenyGovernorUnavailable
	}
	return decision
}

func (c *Client) quantumCheck(path, leaseID string, resource governor.ResourceKind, guards governor.GuardState, quantum time.Duration) (bool, governor.DenyReason) {
	body := struct {
		LeaseID  string                `json:"leaseId"`
		Resource governor.ResourceKind `json:"resource"`
		Guards   governor.GuardState   `json:"guards"`
		Quantum  time.Duration         `json:"quantum,omitempty"`
	}{LeaseID: leaseID, Resource: resource, Guards: guards, Quantum: quantum}
	status, raw, err := c.request(http.MethodPost, path, body, nil)
	if err != nil || status != http.StatusOK {
		return false, governor.DenyGovernorUnavailable
	}
	var resp struct {
		Allowed bool                `json:"allowed"`
		Reason  governor.DenyReason `json:"reason"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return false, governor.DenyGovernorUnavailable
	}
	if !resp.Allowed && resp.Reason == "" {
		resp.Reason = governor.DenyGovernorUnavailable
	}
	return resp.Allowed, resp.Reason
}

// CanStartQuantum asks the watchdog for the per-quantum preemption and duty
// budget gate. IPC failure fails closed.
func (c *Client) CanStartQuantum(leaseID string, resource governor.ResourceKind, guards governor.GuardState, now time.Time, quantum time.Duration) (bool, governor.DenyReason) {
	return c.quantumCheck("/v1/quantum", leaseID, resource, guards, quantum)
}

// NextQuantumAllowed asks the watchdog for the per-quantum preemption check
// without a duty-budget query. IPC failure fails closed.
func (c *Client) NextQuantumAllowed(leaseID string, resource governor.ResourceKind, guards governor.GuardState, now time.Time) (bool, governor.DenyReason) {
	return c.quantumCheck("/v1/preempt", leaseID, resource, guards, 0)
}

// Debit records measured resource-time in the watchdog's duty buckets. IPC
// failure returns an error wrapping ErrGovernorUnavailable (fail closed).
func (c *Client) Debit(resource governor.ResourceKind, now time.Time, actual time.Duration) (governor.DebitResult, error) {
	return c.DebitInterval(resource, now, actual, actual)
}

// DebitInterval records measured resource-time spent over wall in the
// watchdog's duty buckets (CPU passes normalized process CPU time).
func (c *Client) DebitInterval(resource governor.ResourceKind, now time.Time, wall, actual time.Duration) (governor.DebitResult, error) {
	body := struct {
		Resource governor.ResourceKind `json:"resource"`
		Wall     time.Duration         `json:"wall,omitempty"`
		Actual   time.Duration         `json:"actual"`
	}{Resource: resource, Wall: wall, Actual: actual}
	status, raw, err := c.request(http.MethodPost, "/v1/debit", body, nil)
	if err != nil {
		return governor.DebitResult{}, err
	}
	if status != http.StatusOK {
		if status == http.StatusUnauthorized || status >= 500 {
			return governor.DebitResult{}, fmt.Errorf("%w: %s", governor.ErrGovernorUnavailable, errorMessage(raw))
		}
		return governor.DebitResult{}, fmt.Errorf("governor debit rejected: %s", errorMessage(raw))
	}
	var result governor.DebitResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return governor.DebitResult{}, fmt.Errorf("%w: invalid debit response: %v", governor.ErrGovernorUnavailable, err)
	}
	return result, nil
}

// Snapshot fetches metadata-only governor state from the watchdog; if it is
// unreachable it falls back to the locally mirrored envelope/lease state so
// /api/status remains renderable while donor work is already failing closed.
func (c *Client) Snapshot(now time.Time) governor.GovernorSnapshot {
	status, raw, err := c.request(http.MethodGet, "/v1/status", nil, nil)
	if err == nil && status == http.StatusOK {
		var resp struct {
			Governor governor.GovernorSnapshot `json:"governor"`
		}
		if json.Unmarshal(raw, &resp) == nil && resp.Governor.Envelope.V == governor.EnvelopeVersion {
			return resp.Governor
		}
	}
	return c.mirror.Snapshot(now)
}
