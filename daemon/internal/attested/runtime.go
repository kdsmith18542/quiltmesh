// Package attested connects private-network attestation to the encrypted
// relay session used for gen_*/stage_* inference messages. The client obtains
// a fresh nonce-bound vendor report from an HTTPS attestation endpoint, checks
// it with the pluggable vendor ReportVerifier and image Policy, pins the
// attested X25519 session key during the relay introduce handshake, and only
// then exposes the encrypted peer. Any failure returns no peer: callers must
// never fall back to Shared mode.
package attested

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/attest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
)

const (
	Version            = 0
	AttestationPath    = "/v1/attest"
	MaxRequestBytes    = 4 << 10
	MaxResponseBytes   = attest.MaxReportBytes*2 + 16<<10
	DefaultSessionTTL  = 2 * time.Minute
	MaxSessionTTL      = 10 * time.Minute
	DefaultMaxPending  = 64
	MaxPending         = 256
	NonceSize          = 32
	DefaultDialTimeout = 10 * time.Second
	MaxDialTimeout     = 60 * time.Second
)

var (
	ErrInvalidConfig       = errors.New("attested: invalid config")
	ErrInvalidRequest      = errors.New("attested: invalid request")
	ErrInvalidResponse     = errors.New("attested: invalid attestation response")
	ErrAttestationRejected = errors.New("attested: attestation rejected")
	ErrPendingFull         = errors.New("attested: too many pending attestations")
	ErrPendingNotFound     = errors.New("attested: session key unavailable")
	ErrReplay              = errors.New("attested: replayed attestation request")
	ErrTLSRequired         = errors.New("attested: TLS required")
)

var sessionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// ReportIssuer produces a hardware/vendor attestation report bound to the
// client nonce and the server's 32-byte X25519 session public key. Real
// SEV-SNP/TDX/confidential-GPU quote generators plug in here; this package
// never fabricates reports itself.
type ReportIssuer interface {
	IssueReport(ctx context.Context, nonce, sessionKey []byte) ([]byte, error)
}

// ReportIssuerFunc adapts a function to ReportIssuer.
type ReportIssuerFunc func(ctx context.Context, nonce, sessionKey []byte) ([]byte, error)

func (f ReportIssuerFunc) IssueReport(ctx context.Context, nonce, sessionKey []byte) ([]byte, error) {
	return f(ctx, nonce, sessionKey)
}

// Request is the strict JSON body of an attestation request. It contains only
// a fresh client nonce and the opaque session id used to bind the pending
// server key; no prompt/request content is accepted.
type Request struct {
	V         int    `json:"v"`
	SessionID string `json:"session_id"`
	Nonce     []byte `json:"nonce"`
}

// Response is the strict JSON attestation response: the vendor report plus the
// server's ephemeral X25519 public key that the report must bind.
type Response struct {
	V          int    `json:"v"`
	Report     []byte `json:"report"`
	SessionKey []byte `json:"session_key"`
}

// ServerConfig configures the HTTPS attestation endpoint.
type ServerConfig struct {
	Now        func() time.Time
	SessionTTL time.Duration
	MaxPending int
}

// Server issues fresh session keys and vendor reports bound to client nonces.
// Pending keys are bounded, expire quickly and are consumed once by the donor
// transport when opening the matching relay peer.
type Server struct {
	issuer     ReportIssuer
	now        func() time.Time
	ttl        time.Duration
	maxPending int

	mu      sync.Mutex
	pending map[string]*pendingSession
	seen    map[string]time.Time
	ready   chan string
}

type pendingSession struct {
	sessionID string
	nonce     []byte
	key       *relaywire.KeyPair
	expires   time.Time
}

// PendingSession is one attested server session key waiting for the donor
// transport. KeyPair is the exact X25519 key the report bound to the client
// nonce; OpenDonorPeer uses it for the relay introduce handshake.
type PendingSession struct {
	SessionID string
	Nonce     []byte
	KeyPair   *relaywire.KeyPair
	ExpiresAt time.Time
}

// NewServer validates config and returns an attestation endpoint.
func NewServer(issuer ReportIssuer, cfg ServerConfig) (*Server, error) {
	if issuer == nil {
		return nil, ErrInvalidConfig
	}
	ttl := cfg.SessionTTL
	if ttl == 0 {
		ttl = DefaultSessionTTL
	}
	if ttl < time.Second || ttl > MaxSessionTTL {
		return nil, ErrInvalidConfig
	}
	maxPending := cfg.MaxPending
	if maxPending == 0 {
		maxPending = DefaultMaxPending
	}
	if maxPending < 1 || maxPending > MaxPending {
		return nil, ErrInvalidConfig
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Server{
		issuer: issuer, now: now, ttl: ttl, maxPending: maxPending,
		pending: map[string]*pendingSession{}, seen: map[string]time.Time{},
		ready: make(chan string, maxPending),
	}, nil
}

// Handler returns the HTTPS attestation endpoint handler (POST /v1/attest).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+AttestationPath, s.handleAttest)
	return mux
}

func (s *Server) pruneLocked(now time.Time) {
	for id, p := range s.pending {
		if !p.expires.After(now) {
			delete(s.pending, id)
		}
	}
	for key, exp := range s.seen {
		if !exp.After(now) {
			delete(s.seen, key)
		}
	}
}

func writeAttestError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (s *Server) handleAttest(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil {
		writeAttestError(w, http.StatusUpgradeRequired, "TLS required")
		return
	}
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if media, _, err := mime.ParseMediaType(ct); err != nil || media != "application/json" {
		writeAttestError(w, http.StatusUnsupportedMediaType, "JSON required")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > MaxRequestBytes {
		writeAttestError(w, http.StatusBadRequest, "invalid request")
		return
	}
	var req Request
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeAttestError(w, http.StatusBadRequest, "invalid request")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeAttestError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.V != Version || !sessionRE.MatchString(req.SessionID) ||
		len(req.Nonce) < attest.MinNonceBytes || len(req.Nonce) > attest.MaxNonceBytes || allZero(req.Nonce) {
		writeAttestError(w, http.StatusBadRequest, "invalid request")
		return
	}
	nonceKey := "n:" + hex.EncodeToString(req.Nonce)
	sessionKey := "s:" + req.SessionID
	now := s.now().UTC()
	s.mu.Lock()
	s.pruneLocked(now)
	if _, seen := s.seen[nonceKey]; seen {
		s.mu.Unlock()
		writeAttestError(w, http.StatusConflict, "replayed request")
		return
	}
	if _, seen := s.seen[sessionKey]; seen {
		s.mu.Unlock()
		writeAttestError(w, http.StatusConflict, "replayed request")
		return
	}
	if len(s.pending) >= s.maxPending || len(s.seen) >= s.maxPending*4 {
		s.mu.Unlock()
		writeAttestError(w, http.StatusServiceUnavailable, "attestation busy")
		return
	}
	s.mu.Unlock()

	key, err := relaywire.GenerateKey()
	if err != nil {
		writeAttestError(w, http.StatusServiceUnavailable, "attestation unavailable")
		return
	}
	report, err := s.issuer.IssueReport(r.Context(), append([]byte(nil), req.Nonce...), key.PublicKey())
	if err != nil || len(report) == 0 || len(report) > attest.MaxReportBytes {
		writeAttestError(w, http.StatusServiceUnavailable, "attestation unavailable")
		return
	}
	now = s.now().UTC()
	expires := now.Add(s.ttl)
	s.mu.Lock()
	s.pruneLocked(now)
	if _, seen := s.seen[nonceKey]; seen {
		s.mu.Unlock()
		writeAttestError(w, http.StatusConflict, "replayed request")
		return
	}
	if _, seen := s.seen[sessionKey]; seen {
		s.mu.Unlock()
		writeAttestError(w, http.StatusConflict, "replayed request")
		return
	}
	if len(s.pending) >= s.maxPending || len(s.seen) >= s.maxPending*4 {
		s.mu.Unlock()
		writeAttestError(w, http.StatusServiceUnavailable, "attestation busy")
		return
	}
	s.pending[req.SessionID] = &pendingSession{
		sessionID: req.SessionID, nonce: append([]byte(nil), req.Nonce...),
		key: key, expires: expires,
	}
	s.seen[nonceKey] = expires
	s.seen[sessionKey] = expires
	s.mu.Unlock()
	select {
	case s.ready <- req.SessionID:
	default:
	}
	resp := Response{V: Version, Report: report, SessionKey: key.PublicKey()}
	body, err := json.Marshal(resp)
	if err != nil || len(body) > MaxResponseBytes {
		writeAttestError(w, http.StatusInternalServerError, "attestation response unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// Take consumes and returns the pending attested key for sessionID.
func (s *Server) Take(sessionID string) (*PendingSession, error) {
	if s == nil {
		return nil, ErrInvalidConfig
	}
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	p, ok := s.pending[sessionID]
	if !ok {
		return nil, ErrPendingNotFound
	}
	delete(s.pending, sessionID)
	return &PendingSession{
		SessionID: p.sessionID, Nonce: append([]byte(nil), p.nonce...),
		KeyPair: p.key, ExpiresAt: p.expires,
	}, nil
}

// pendingCount reports the current bounded pending-key count.
func (s *Server) pendingCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now().UTC())
	return len(s.pending)
}

// Wait blocks until an attestation request creates a session key or ctx ends.
func (s *Server) Wait(ctx context.Context) (*PendingSession, error) {
	if s == nil {
		return nil, ErrInvalidConfig
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case id := <-s.ready:
			if p, err := s.Take(id); err == nil {
				return p, nil
			}
		}
	}
}

// OpenDonorPeer opens the donor side of the relay introduce handshake using
// the exact key pair bound into the vendor attestation report.
func (p *PendingSession) OpenDonorPeer(ctx context.Context, cfg sharednet.PeerConfig) (*sharednet.Peer, error) {
	if p == nil || p.KeyPair == nil || !sessionRE.MatchString(p.SessionID) {
		return nil, ErrPendingNotFound
	}
	if cfg.SessionID == "" {
		cfg.SessionID = p.SessionID
	} else if cfg.SessionID != p.SessionID {
		return nil, ErrInvalidConfig
	}
	cfg.OwnKey = p.KeyPair
	cfg.Role = relaywire.RoleDonor
	return sharednet.OpenPeer(ctx, cfg)
}

// ClientConfig configures an attestation client with the image policy and
// pluggable vendor ReportVerifier. Both must be present; missing wiring fails
// closed.
type ClientConfig struct {
	AttestURL   string
	HTTP        *http.Client
	Policy      *attest.Policy
	Reports     attest.ReportVerifier
	Now         func() time.Time
	Timeout     time.Duration
	NonceReader io.Reader
}

type Client struct {
	attestURL *url.URL
	http      *http.Client
	policy    *attest.Policy
	reports   attest.ReportVerifier
	now       func() time.Time
	timeout   time.Duration
	nonce     io.Reader
}

// NewClient validates the HTTPS attestation URL and required verification
// wiring.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Policy == nil || cfg.Reports == nil {
		return nil, ErrInvalidConfig
	}
	u, err := url.Parse(strings.TrimSpace(cfg.AttestURL))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, ErrInvalidConfig
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultDialTimeout
	}
	if timeout < 100*time.Millisecond || timeout > MaxDialTimeout {
		return nil, ErrInvalidConfig
	}
	httpClient := cfg.HTTP
	if httpClient == nil {
		httpClient = sharednet.DefaultTLSClient()
	}
	// Do not follow redirects: an attestation response must come directly from
	// the configured HTTPS endpoint (prevents downgrade/redirect substitution).
	copied := *httpClient
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	nonceReader := cfg.NonceReader
	if nonceReader == nil {
		nonceReader = rand.Reader
	}
	return &Client{
		attestURL: u, http: &copied, policy: cfg.Policy, reports: cfg.Reports,
		now: now, timeout: timeout, nonce: nonceReader,
	}, nil
}

// Attest requests a fresh nonce-bound attestation report and verifies it with
// the configured policy and ReportVerifier. It returns the metadata-only
// attestation and the verified 32-byte server session key.
func (c *Client) Attest(ctx context.Context, sessionID string) (*attest.Attestation, []byte, error) {
	if c == nil || c.policy == nil || c.reports == nil || c.http == nil || c.attestURL == nil {
		return nil, nil, ErrInvalidConfig
	}
	if !sessionRE.MatchString(sessionID) {
		return nil, nil, ErrInvalidRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nonce := make([]byte, NonceSize)
	if _, err := io.ReadFull(c.nonce, nonce); err != nil || allZero(nonce) {
		return nil, nil, ErrInvalidRequest
	}
	reqBody, err := json.Marshal(Request{V: Version, SessionID: sessionID, Nonce: nonce})
	if err != nil || len(reqBody) > MaxRequestBytes {
		return nil, nil, ErrInvalidRequest
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.attestURL.String(), bytes.NewReader(reqBody))
	if err != nil {
		return nil, nil, ErrInvalidRequest
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, nil, reqCtx.Err()
		}
		return nil, nil, fmt.Errorf("%w: request failed", ErrInvalidResponse)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, nil, fmt.Errorf("%w: HTTP %d", ErrAttestationRejected, resp.StatusCode)
	}
	if media, _, err := mime.ParseMediaType(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))); err != nil || media != "application/json" {
		return nil, nil, ErrInvalidResponse
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > MaxResponseBytes {
		return nil, nil, ErrInvalidResponse
	}
	var out Response
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return nil, nil, ErrInvalidResponse
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, nil, ErrInvalidResponse
	}
	if out.V != Version || len(out.Report) == 0 || len(out.Report) > attest.MaxReportBytes ||
		len(out.SessionKey) != attest.SessionKeySize || allZero(out.SessionKey) {
		return nil, nil, ErrInvalidResponse
	}
	verifier := &attest.Verifier{Policy: c.policy, Reports: c.reports, Now: c.now}
	att, err := verifier.Verify(reqCtx, out.Report, nonce, out.SessionKey)
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, nil, reqCtx.Err()
		}
		return nil, nil, fmt.Errorf("%w: %w", ErrAttestationRejected, err)
	}
	if subtle.ConstantTimeCompare(att.SessionKey, out.SessionKey) != 1 {
		return nil, nil, fmt.Errorf("%w: %w", ErrAttestationRejected, attest.ErrSessionMismatch)
	}
	return att, append([]byte(nil), out.SessionKey...), nil
}

// DialConfig configures one attested relay peer.
type DialConfig struct {
	RelayURL    string
	RelayTicket string
	SessionID   string
	Mode        sharedflow.Mode
	RelayHTTP   *http.Client
	Now         func() time.Time
	TTL         time.Duration
	Wait        time.Duration
}

// DialedPeer is the encrypted relay peer opened only after successful
// attestation and key pinning, plus metadata-only attestation results.
type DialedPeer struct {
	Peer        *sharednet.Peer
	Attestation *attest.Attestation
}

// Close wipes the peer session keys; nil-safe.
func (d *DialedPeer) Close() error {
	if d == nil || d.Peer == nil {
		return nil
	}
	return d.Peer.Close()
}

// Dial verifies the donor's fresh attestation first and then opens the
// relay-only encrypted session with the attested server key pinned. Any
// attestation or key mismatch returns an error and never opens a session or
// falls back to Shared mode.
func (c *Client) Dial(ctx context.Context, cfg DialConfig) (*DialedPeer, error) {
	if c == nil || !sessionRE.MatchString(cfg.SessionID) || cfg.RelayTicket == "" ||
		(cfg.Mode != sharedflow.ModeWhole && cfg.Mode != sharedflow.ModePipeline) {
		return nil, ErrInvalidRequest
	}
	if ctx == nil {
		ctx = context.Background()
	}
	att, sessionKey, err := c.Attest(ctx, cfg.SessionID)
	if err != nil {
		return nil, err
	}
	relayHTTP := cfg.RelayHTTP
	if relayHTTP == nil {
		relayHTTP = c.http
	}
	now := cfg.Now
	if now == nil {
		now = c.now
	}
	peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
		RelayURL: cfg.RelayURL, RelayTicket: cfg.RelayTicket, SessionID: cfg.SessionID,
		Role: relaywire.RoleRequester, Mode: cfg.Mode, HTTP: relayHTTP,
		Now: now, TTL: cfg.TTL, Wait: cfg.Wait, ExpectedPeerKey: sessionKey,
	})
	if err != nil {
		return nil, err
	}
	return &DialedPeer{Peer: peer, Attestation: att}, nil
}
