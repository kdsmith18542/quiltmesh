package watchdog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
)

// ClientConfig configures the daemon-side watchdog IPC client.
type ClientConfig struct {
	URL        string
	Token      string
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
	now     func() time.Time
	mirror  *governor.Governor
}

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
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Second}
	}
	c := &Client{baseURL: base, token: cfg.Token, http: hc, now: now}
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
	resp, err := c.http.Do(req)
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
	status, raw, err := c.request(http.MethodPut, "/v1/envelope", next, nil)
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
	status, raw, err := c.request(http.MethodPut, "/v1/envelope/native", next, headers)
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

func (c *Client) Admit(req governor.AdmissionRequest, limits governor.AdmissionLimits, guards governor.GuardState, now time.Time) governor.AdmissionDecision {
	return c.mirror.Admit(req, limits, guards, now)
}

func (c *Client) CanStartQuantum(leaseID string, resource governor.ResourceKind, guards governor.GuardState, now time.Time, quantum time.Duration) (bool, governor.DenyReason) {
	return c.mirror.CanStartQuantum(leaseID, resource, guards, now, quantum)
}

func (c *Client) NextQuantumAllowed(leaseID string, resource governor.ResourceKind, guards governor.GuardState, now time.Time) (bool, governor.DenyReason) {
	return c.mirror.NextQuantumAllowed(leaseID, resource, guards, now)
}

func (c *Client) Debit(resource governor.ResourceKind, now time.Time, actual time.Duration) (governor.DebitResult, error) {
	return c.mirror.Debit(resource, now, actual)
}

func (c *Client) Snapshot(now time.Time) governor.GovernorSnapshot {
	return c.mirror.Snapshot(now)
}
