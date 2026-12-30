// Package sharednet implements an HTTPS relay-only frame transport for the
// Phase 3 Shared protocol. The relay forwards opaque padded frames between a
// per-session requester and donor mailbox without inspecting or persisting
// payloads; clients validate HTTPS relay-only paths and perform the
// relaywire/relaywire X25519 introduce handshake over the relay before
// exchanging encrypted sharedproto messages.
//
// This is a deployable HTTP/TLS relay transport primitive and is exercised over
// real loopback TLS sockets in tests. iroh relay interoperability, production
// relay deployment and separate-host packet-capture evidence remain
// operational work.
package sharednet

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/clientaddr"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedsession"
)

const (
	RelayPath     = "/v1/relay/frame"
	HeaderTicket  = "X-QM-Relay-Ticket"
	HeaderSession = "X-QM-Session"
	HeaderRole    = "X-QM-Role"
	HeaderWaitMs  = "X-QM-Wait-Ms"
	// HeaderClaim is a random value that gives its sender sole use of its side
	// of a session. The relay refuses others on that side with 409.
	HeaderClaim     = "X-QM-Claim"
	defaultRelayTTL = 10 * time.Minute
	// defaultWait holds an empty long poll for 2s. Two waits plus tryTime
	// must stay under resendFor so a lost answer is retried within the
	// requester's 10s stall timeout (docs/design/relay-resend.md).
	defaultWait     = 2 * time.Second
	maxWait         = 5 * time.Second
	maxWaitHeaderMs = 5000
	maxSessions     = 4096
	maxFrames       = 256
	maxMailboxBytes = 16 << 20

	maxAddressSessions = 64
	maxAddressBytes    = 32 << 20
	maxBytes           = 1 << 30
	abandonedAfter     = 30 * time.Second
)

var (
	ErrInvalidConfig = errors.New("sharednet: invalid config")
	ErrInvalidFrame  = errors.New("sharednet: invalid frame")
	ErrRelayRejected = errors.New("sharednet: relay rejected request")
	// ErrRelayFull reports a relay that refused a new session because it is
	// at its session limit. Callers treat it as busy, not as a failed donor.
	ErrRelayFull = errors.New("sharednet: relay session limit reached")
	// ErrSessionInUse reports a session side another client has claimed.
	ErrSessionInUse = errors.New("sharednet: relay session in use")
	ErrPeerRejected = errors.New("sharednet: peer handshake rejected")
	ErrNotRelayOnly = errors.New("sharednet: relay-only https path required")
)

func relayHTTPError(status int, body []byte) error {
	if status == http.StatusConflict {
		return fmt.Errorf("%w: %w: HTTP %d", ErrRelayRejected, ErrSessionInUse, status)
	}
	if status == http.StatusServiceUnavailable && strings.Contains(string(body), "relay session limit reached") {
		return fmt.Errorf("%w: HTTP %d", ErrRelayFull, status)
	}
	return fmt.Errorf("%w: HTTP %d", ErrRelayRejected, status)
}

var (
	sessionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
)

func isAllZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func safeTicket(s string) bool {
	if len(s) == 0 || len(s) > relaywire.MaxRelayTicketLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func parseRole(raw string) (relaywire.Role, bool) {
	switch relaywire.Role(strings.ToLower(strings.TrimSpace(raw))) {
	case relaywire.RoleRequester:
		return relaywire.RoleRequester, true
	case relaywire.RoleDonor:
		return relaywire.RoleDonor, true
	default:
		return "", false
	}
}

// RelayConfig configures an in-memory opaque-frame relay. Zero values use
// conservative bounded defaults; no payload is persisted or logged.
type RelayConfig struct {
	Now            func() time.Time
	TTL            time.Duration
	MaxSessions    int
	MaxFrames      int
	MaxMailboxSize int
	MaxWait        time.Duration
	// MaxAddressSessions and MaxAddressBytes bound what the sessions one
	// client address opened may use, and MaxBytes what all of them may.
	MaxAddressSessions int
	MaxAddressBytes    int
	MaxBytes           int
	// TrustProxy takes client addresses from X-Forwarded-For. Only a relay
	// reached through a proxy that sets the header may trust it.
	TrustProxy bool
}

type mailbox struct {
	toRequester [][]byte
	toDonor     [][]byte
	bytes       int
	last        time.Time
	opened      time.Time
	notify      chan struct{}
	claims      map[relaywire.Role]string // see HeaderClaim
	lanes       map[relaywire.Role]*laneSet
	owner       *usage // of the address that opened it; nil is not limited
}

// usage is what one client address holds.
type usage struct {
	id       [sha256.Size]byte
	sessions int
	bytes    int
}

// Relay is a bounded in-memory HTTPS relay handler for opaque frames.
type Relay struct {
	cfg    RelayConfig
	mu     sync.Mutex
	boxes  map[string]*mailbox
	bytes  int
	key    [sha256.Size]byte // addresses are kept only as digests under it
	usage  map[[sha256.Size]byte]*usage
	closed bool
}

// NewRelay creates a relay with bounded mailbox state.
func NewRelay(cfg RelayConfig) *Relay {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.TTL <= 0 {
		cfg.TTL = defaultRelayTTL
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = maxSessions
	}
	if cfg.MaxFrames <= 0 {
		cfg.MaxFrames = maxFrames
	}
	if cfg.MaxMailboxSize <= 0 {
		cfg.MaxMailboxSize = maxMailboxBytes
	}
	if cfg.MaxWait <= 0 {
		cfg.MaxWait = defaultWait
	}
	if cfg.MaxWait > maxWait {
		cfg.MaxWait = maxWait
	}
	if cfg.MaxAddressSessions <= 0 {
		cfg.MaxAddressSessions = maxAddressSessions
	}
	if cfg.MaxAddressBytes <= 0 {
		cfg.MaxAddressBytes = maxAddressBytes
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = maxBytes
	}
	r := &Relay{cfg: cfg, boxes: map[string]*mailbox{}, usage: map[[sha256.Size]byte]*usage{}}
	_, _ = rand.Read(r.key[:]) // never fails
	return r
}

// Handler returns the relay HTTP handler.
func (r *Relay) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+RelayPath, r.handlePost)
	mux.HandleFunc("GET "+RelayPath, r.handleGet)
	return mux
}

func relayHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func writeRelayError(w http.ResponseWriter, status int, msg string) {
	relayHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":%q}`+"\n", msg)
}

func parseMailboxHeaders(r *http.Request) (ticket, session string, role relaywire.Role, ok bool) {
	ticket = strings.TrimSpace(r.Header.Get(HeaderTicket))
	session = strings.TrimSpace(r.Header.Get(HeaderSession))
	rawRole := strings.TrimSpace(r.Header.Get(HeaderRole))
	var good bool
	role, good = parseRole(rawRole)
	if !good || !safeTicket(ticket) || !sessionRE.MatchString(session) {
		return "", "", "", false
	}
	return ticket, session, role, true
}

func parseClaim(r *http.Request) (string, bool) {
	claim := r.Header.Get(HeaderClaim)
	return claim, claim == "" || safeTicket(claim)
}

func mailboxKey(ticket, session string) string {
	return ticket + "\x00" + session
}

// admit reports whether a client may use its side of the session. The first
// claim on a side holds for the session's life; clients that send no claim are
// admitted only while nobody holds one.
func (b *mailbox) admit(role relaywire.Role, claim string) bool {
	held, ok := b.claims[role]
	if ok || claim == "" {
		return held == claim
	}
	if b.claims == nil {
		b.claims = map[relaywire.Role]string{}
	}
	b.claims[role] = claim
	return true
}

func (r *Relay) pruneLocked(now time.Time) {
	for key, box := range r.boxes {
		if now.Sub(box.last) > r.cfg.TTL {
			r.dropLocked(key, box)
		}
	}
}

func (r *Relay) dropLocked(key string, box *mailbox) {
	delete(r.boxes, key)
	r.countLocked(box, -box.bytes)
	if u := box.owner; u != nil {
		if u.sessions--; u.sessions == 0 {
			delete(r.usage, u.id)
		}
	}
}

// countLocked adds n to the bytes box holds.
func (r *Relay) countLocked(box *mailbox, n int) {
	box.bytes += n
	r.bytes += n
	if box.owner != nil {
		box.owner.bytes += n
	}
}

// evictLocked drops the session unused longest, of owner's if it is not nil,
// and reports whether there was one. Both ends of a live session keep asking
// for frames, so one unused for abandonedAfter has been left behind.
func (r *Relay) evictLocked(owner *usage, now time.Time) bool {
	var oldestKey string
	var oldest *mailbox
	for key, box := range r.boxes {
		if (owner == nil || box.owner == owner) && now.Sub(box.last) > abandonedAfter &&
			(oldest == nil || box.last.Before(oldest.last)) {
			oldestKey, oldest = key, box
		}
	}
	if oldest == nil {
		return false
	}
	r.dropLocked(oldestKey, oldest)
	return true
}

// reclaimLocked drops one session of the address with the largest size, if that
// is more than to's plus n, so that no group of addresses keeps a full relay
// from others. The session with the most weight goes, or the newest of those.
func (r *Relay) reclaimLocked(to *usage, n int, size func(*usage) int, weight func(*mailbox) int) bool {
	if to != nil {
		n += size(to)
	}
	var most *usage
	for _, u := range r.usage {
		if size(u) > n {
			most, n = u, size(u)
		}
	}
	if most == nil {
		return false
	}
	var dropKey string
	var drop *mailbox
	for key, box := range r.boxes {
		if box.owner == most && (drop == nil || weight(box) > weight(drop) ||
			(weight(box) == weight(drop) && box.opened.After(drop.opened))) {
			dropKey, drop = key, box
		}
	}
	r.dropLocked(dropKey, drop)
	return true
}

// roomForSessionLocked makes room for one more session of owner. An address
// with no session may replace the only session of another, or addresses holding
// one each could keep everyone else out. Beyond the first session ties are
// refused, so that equal addresses do not keep ending each other's sessions.
func (r *Relay) roomForSessionLocked(owner *usage, now time.Time) bool {
	n := 1
	if owner != nil && owner.sessions == 0 {
		n = 0
	}
	return len(r.boxes) < r.cfg.MaxSessions || r.evictLocked(nil, now) ||
		r.reclaimLocked(owner, n, func(u *usage) int { return u.sessions }, func(*mailbox) int { return 0 })
}

// roomForBytesLocked makes room for n more bytes of owner.
func (r *Relay) roomForBytesLocked(owner *usage, n int) bool {
	for r.bytes+n > r.cfg.MaxBytes {
		if !r.reclaimLocked(owner, n, func(u *usage) int { return u.bytes }, func(b *mailbox) int { return b.bytes }) {
			return false
		}
	}
	return true
}

// ownerLocked is the usage a new session counts toward. Clients on the relay's
// own machine are not limited.
func (r *Relay) ownerLocked(addr clientaddr.Addr) *usage {
	if addr.Loopback {
		return nil
	}
	mac := hmac.New(sha256.New, r.key[:])
	mac.Write([]byte(addr.Key))
	var id [sha256.Size]byte
	mac.Sum(id[:0])
	if u := r.usage[id]; u != nil {
		return u
	}
	return &usage{id: id}
}

func (r *Relay) mailboxLocked(addr clientaddr.Addr, ticket, session string, now time.Time) *mailbox {
	key := mailboxKey(ticket, session)
	if box, ok := r.boxes[key]; ok {
		box.last = now
		return box
	}
	r.pruneLocked(now)
	owner := r.ownerLocked(addr)
	if owner != nil && owner.sessions >= r.cfg.MaxAddressSessions && !r.evictLocked(owner, now) {
		return nil
	}
	if !r.roomForSessionLocked(owner, now) {
		return nil
	}
	box := &mailbox{last: now, opened: now, notify: make(chan struct{}), owner: owner}
	if owner != nil {
		owner.sessions++
		r.usage[owner.id] = owner
	}
	r.boxes[key] = box
	return box
}

func (r *Relay) handlePost(w http.ResponseWriter, req *http.Request) {
	relayHeaders(w)
	if r == nil {
		writeRelayError(w, http.StatusServiceUnavailable, "relay unavailable")
		return
	}
	ticket, session, role, ok := parseMailboxHeaders(req)
	if !ok {
		writeRelayError(w, http.StatusBadRequest, "invalid relay headers")
		return
	}
	claim, ok := parseClaim(req)
	if !ok {
		writeRelayError(w, http.StatusBadRequest, "invalid relay headers")
		return
	}
	at, ok := parseLane(req)
	if !ok {
		writeRelayError(w, http.StatusBadRequest, "invalid relay headers")
		return
	}
	media, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || media != "application/octet-stream" {
		writeRelayError(w, http.StatusUnsupportedMediaType, "content type must be application/octet-stream")
		return
	}
	body := http.MaxBytesReader(w, req.Body, int64(relaywire.MaxFrameBytes))
	frame, err := io.ReadAll(body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeRelayError(w, http.StatusRequestEntityTooLarge, "frame too large")
			return
		}
		writeRelayError(w, http.StatusBadRequest, "could not read frame")
		return
	}
	if len(frame) == 0 || len(frame) > relaywire.MaxFrameBytes {
		writeRelayError(w, http.StatusBadRequest, "invalid frame size")
		return
	}
	addr := clientaddr.FromRequest(req, r.cfg.TrustProxy)
	now := r.cfg.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		writeRelayError(w, http.StatusServiceUnavailable, "relay unavailable")
		return
	}
	box := r.mailboxLocked(addr, ticket, session, now)
	if box == nil {
		writeRelayError(w, http.StatusServiceUnavailable, "relay session limit reached")
		return
	}
	if !box.admit(role, claim) {
		writeRelayError(w, http.StatusConflict, "relay session in use")
		return
	}
	post := box.lanesLocked(r, role, at).post(at)
	if post != nil && at.number <= *post {
		at.echo(w)
		w.WriteHeader(http.StatusAccepted) // a repeat of a frame already stored
		return
	}
	target := &box.toDonor
	if role == relaywire.RoleDonor {
		target = &box.toRequester
	}
	if len(*target) >= r.cfg.MaxFrames || box.bytes+len(frame) > r.cfg.MaxMailboxSize ||
		(box.owner != nil && box.owner.bytes+len(frame) > r.cfg.MaxAddressBytes) ||
		!r.roomForBytesLocked(box.owner, len(frame)) {
		writeRelayError(w, http.StatusTooManyRequests, "relay mailbox full")
		return
	}
	*target = append(*target, append([]byte(nil), frame...))
	r.countLocked(box, len(frame))
	if post != nil {
		*post = at.number
	}
	box.last = now
	close(box.notify)
	box.notify = make(chan struct{})
	at.echo(w)
	w.WriteHeader(http.StatusAccepted)
}

func (r *Relay) popLocked(box *mailbox, role relaywire.Role) ([]byte, bool) {
	queue := &box.toRequester
	if role == relaywire.RoleDonor {
		queue = &box.toDonor
	}
	if len(*queue) == 0 {
		return nil, false
	}
	frame := (*queue)[0]
	(*queue)[0] = nil
	*queue = (*queue)[1:]
	r.countLocked(box, -len(frame))
	return frame, true
}

func parseWaitMs(raw string, limit time.Duration) time.Duration {
	if strings.TrimSpace(raw) == "" {
		return limit
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return limit
	}
	if n > maxWaitHeaderMs {
		n = maxWaitHeaderMs
	}
	d := time.Duration(n) * time.Millisecond
	if d > limit {
		d = limit
	}
	return d
}

func (r *Relay) handleGet(w http.ResponseWriter, req *http.Request) {
	relayHeaders(w)
	if r == nil {
		writeRelayError(w, http.StatusServiceUnavailable, "relay unavailable")
		return
	}
	ticket, session, role, ok := parseMailboxHeaders(req)
	if !ok {
		writeRelayError(w, http.StatusBadRequest, "invalid relay headers")
		return
	}
	claim, ok := parseClaim(req)
	if !ok {
		writeRelayError(w, http.StatusBadRequest, "invalid relay headers")
		return
	}
	at, ok := parseLane(req)
	if !ok {
		writeRelayError(w, http.StatusBadRequest, "invalid relay headers")
		return
	}
	at.echo(w)
	wait := parseWaitMs(req.Header.Get(HeaderWaitMs), r.cfg.MaxWait)
	deadline := time.Now().Add(wait)
	addr := clientaddr.FromRequest(req, r.cfg.TrustProxy)
	for {
		now := r.cfg.Now().UTC()
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			writeRelayError(w, http.StatusServiceUnavailable, "relay unavailable")
			return
		}
		box := r.mailboxLocked(addr, ticket, session, now)
		if box == nil {
			r.mu.Unlock()
			writeRelayError(w, http.StatusServiceUnavailable, "relay session limit reached")
			return
		}
		if !box.admit(role, claim) {
			r.mu.Unlock()
			writeRelayError(w, http.StatusConflict, "relay session in use")
			return
		}
		frame, stale := r.fetchLocked(box, role, at)
		if stale {
			r.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if frame != nil {
			r.mu.Unlock()
			relayHeaders(w)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(frame)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(frame)
			return
		}
		notify := box.notify
		r.mu.Unlock()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			relayHeaders(w)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-req.Context().Done():
			timer.Stop()
			return
		case <-notify:
			timer.Stop()
		case <-timer.C:
			relayHeaders(w)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
}

// Close clears all relay mailboxes and wakes waiters. The relay should not be
// reused after Close.
func (r *Relay) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, box := range r.boxes {
		close(box.notify)
	}
	r.boxes, r.usage, r.bytes = map[string]*mailbox{}, map[[sha256.Size]byte]*usage{}, 0
}

// Sessions returns the number of live mailboxes (metadata-only diagnostic).
func (r *Relay) Sessions() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.boxes)
}

// EndpointConfig configures one relay client endpoint for a role.
type EndpointConfig struct {
	RelayURL    string
	RelayTicket string
	SessionID   string
	Role        relaywire.Role
	HTTP        *http.Client
	Wait        time.Duration
	// Claim takes this side of the session, so that a second client on it is
	// refused instead of taking this one's frames. Empty claims nothing.
	Claim string
}

// Endpoint is a relay-only HTTP(S) courier for one session/role. It is safe
// for concurrent Send or Recv calls (one sender and one receiver are expected
// per session side).
type Endpoint struct {
	frameURL  string
	ticket    string
	sessionID string
	role      relaywire.Role
	http      *http.Client
	wait      time.Duration
	claim     string

	instance     string
	posts, polls laneClient
	tryTime      time.Duration
	resends      atomic.Bool // the relay has shown that it knows HeaderFrame
}

// NewEndpoint validates the HTTPS relay-only path and creates a client.
func NewEndpoint(cfg EndpointConfig) (*Endpoint, error) {
	if !safeTicket(cfg.RelayTicket) || !sessionRE.MatchString(cfg.SessionID) {
		return nil, ErrInvalidConfig
	}
	role, ok := parseRole(string(cfg.Role))
	if !ok {
		return nil, ErrInvalidConfig
	}
	if err := relaywire.RequireRelayOnly(relaywire.Path{RelayURL: cfg.RelayURL, RelayTicket: cfg.RelayTicket}); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotRelayOnly, err)
	}
	base, err := url.Parse(cfg.RelayURL)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil {
		return nil, ErrNotRelayOnly
	}
	base.Path = strings.TrimRight(base.Path, "/") + RelayPath
	base.RawQuery, base.Fragment = "", ""
	client := cfg.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	wait := cfg.Wait
	if wait <= 0 {
		wait = defaultWait
	}
	if wait > maxWait {
		wait = maxWait
	}
	if cfg.Claim != "" && !safeTicket(cfg.Claim) {
		return nil, ErrInvalidConfig
	}
	return &Endpoint{
		claim:    cfg.Claim,
		frameURL: base.String(), ticket: cfg.RelayTicket, sessionID: cfg.SessionID,
		role: role, http: client, wait: wait, instance: newInstance(), tryTime: tryTime,
	}, nil
}

// NewClaim returns a random EndpointConfig.Claim.
func NewClaim() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}

// donorClaim is the same each time a donor opens a session, so that it can
// reopen one after a restart.
func donorClaim(key ed25519.PrivateKey, sessionID string) string {
	mac := hmac.New(sha256.New, key.Seed())
	mac.Write([]byte("quiltmesh-session-claim-v1\x00" + sessionID))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func (e *Endpoint) setHeaders(req *http.Request, lane int, number uint64) {
	req.Header.Set(HeaderTicket, e.ticket)
	req.Header.Set(HeaderSession, e.sessionID)
	req.Header.Set(HeaderRole, string(e.role))
	if e.claim != "" {
		req.Header.Set(HeaderClaim, e.claim)
	}
	req.Header.Set(HeaderFrame, laneAt{e.instance, lane, number}.String())
}

const maxRelayBackpressureWait = 30 * time.Second

// Send posts one opaque frame to the peer mailbox via the relay. A bounded
// 429 mailbox-full response is treated as back-pressure and retried with
// capped backoff while ctx allows (at most 30s when ctx has no deadline), so
// large multi-chunk tensors remain preemption-safe under a small relay
// mailbox without dropping or reordering frames. A post that fails on the way
// is repeated; see HeaderFrame.
func (e *Endpoint) Send(ctx context.Context, frame []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if e == nil || len(frame) == 0 || len(frame) > relaywire.MaxFrameBytes {
		return ErrInvalidFrame
	}
	lane, number, err := e.posts.take(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRelayRejected, err)
	}
	// A late copy of this post may still reach the relay, so its number is
	// never used again, even if it failed.
	defer e.posts.release(lane, true)
	start := time.Now()
	backoff := 10 * time.Millisecond
	for {
		var status int
		var body []byte
		err := e.repeat(ctx, func(ctx context.Context, try *attempt) error {
			try.allow(len(frame))
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.frameURL, bytes.NewReader(frame))
			if err != nil {
				return ErrInvalidConfig
			}
			e.setHeaders(req, lane, number)
			req.Header.Set("Content-Type", "application/octet-stream")
			resp, err := e.do(req)
			if err != nil {
				return err
			}
			body, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
			status = resp.StatusCode
			resp.Body.Close()
			return nil
		})
		if err != nil {
			return err
		}
		if status == http.StatusAccepted || status == http.StatusOK {
			return nil
		}
		if status != http.StatusTooManyRequests {
			return relayHTTPError(status, body)
		}
		if _, hasDeadline := ctx.Deadline(); !hasDeadline && time.Since(start) >= maxRelayBackpressureWait {
			return fmt.Errorf("%w: HTTP 429", ErrRelayRejected)
		}
		if err := sleep(ctx, backoff); err != nil {
			return fmt.Errorf("%w: %v", ErrRelayRejected, err)
		}
		backoff = min(2*backoff, 250*time.Millisecond)
	}
}

// Recv long-polls the relay until one opaque frame arrives or ctx ends.
func (e *Endpoint) Recv(ctx context.Context) ([]byte, error) {
	if e == nil {
		return nil, ErrInvalidConfig
	}
	for {
		raw, err := e.recvOnce(ctx, e.wait)
		if err != nil || raw != nil {
			return raw, err
		}
	}
}

// TryRecv asks the relay for one frame without waiting: nil, nil means the
// mailbox is empty.
func (e *Endpoint) TryRecv(ctx context.Context) ([]byte, error) {
	if e == nil {
		return nil, ErrInvalidConfig
	}
	return e.recvOnce(ctx, 0)
}

// recvOnce makes one GET; a 204 (no frame before the wait ends) is nil, nil.
// If it fails, the frame it may have taken comes with the next one.
func (e *Endpoint) recvOnce(ctx context.Context, wait time.Duration) (raw []byte, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lane, number, err := e.polls.take(ctx)
	if err != nil {
		return nil, err
	}
	answered := false
	defer func() { e.polls.release(lane, answered) }()
	err = e.repeat(ctx, func(ctx context.Context, try *attempt) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.frameURL, nil)
		if err != nil {
			return ErrInvalidConfig
		}
		e.setHeaders(req, lane, number)
		req.Header.Set(HeaderWaitMs, strconv.FormatInt(wait.Milliseconds(), 10))
		try.add(wait)
		resp, err := e.do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNoContent {
			answered = true
			return nil
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return relayHTTPError(resp.StatusCode, body)
		}
		try.allow(int(min(max(resp.ContentLength, 0), relaywire.MaxFrameBytes)))
		got, err := io.ReadAll(io.LimitReader(resp.Body, relaywire.MaxFrameBytes+1))
		if err != nil {
			return &lostError{errors.New("read frame")}
		}
		answered = true
		if len(got) == 0 || len(got) > relaywire.MaxFrameBytes {
			return ErrInvalidFrame
		}
		raw = got
		return nil
	})
	return raw, err
}

// PeerConfig configures a production relay-only Shared protocol peer.
type PeerConfig struct {
	RelayURL    string
	RelayTicket string
	SessionID   string
	Role        relaywire.Role
	Mode        sharedflow.Mode
	HTTP        *http.Client
	Now         func() time.Time
	TTL         time.Duration
	Wait        time.Duration
	// Claim is EndpointConfig.Claim. When empty, OpenPeer makes one; a
	// requester that may open the same session again passes its own.
	Claim string
	// PeerID is the node ID of the donor a requester means to reach. The
	// handshake fails unless that donor signed it. A requester sets this or
	// ExpectedPeerKey.
	PeerID string
	// IdentityKey is the node key a donor signs its side of the handshake
	// with. A donor sets this or OwnKey.
	IdentityKey ed25519.PrivateKey
	// OwnKey optionally supplies the local X25519 conversation key pair.
	// Attested private-network donors use the exact key bound into their
	// vendor attestation report; nil creates a fresh ephemeral key.
	OwnKey *relaywire.KeyPair
	// ExpectedPeerKey optionally pins the peer's 32-byte X25519 public key
	// after introduces are exchanged. Private-network clients set this to the
	// attested server session key so relay substitution fails closed.
	ExpectedPeerKey []byte
	// RelayClock moves Now to agree with the relay's HTTP Date header when
	// the two differ by more than a minute (bounded to an hour), so a host
	// with a wrong clock can still complete the handshake. Production peers
	// set it; tests with a fixed Now leave it off.
	RelayClock bool
}

// Peer is an established sharedsession over a relay-only HTTPS endpoint.
type Peer struct {
	endpoint  *Endpoint
	session   *sharedsession.Session
	role      relaywire.Role
	mode      sharedflow.Mode
	sessionID string
	ticket    string
}

// OpenPeer exchanges relaywire introduces over the relay and establishes the
// encrypted sharedsession. Both peers must use the same relay URL, ticket,
// session ID and complementary roles.
func OpenPeer(ctx context.Context, cfg PeerConfig) (*Peer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	role, ok := parseRole(string(cfg.Role))
	if !ok || (cfg.Mode != sharedflow.ModeWhole && cfg.Mode != sharedflow.ModePipeline) {
		return nil, ErrInvalidConfig
	}
	if len(cfg.ExpectedPeerKey) != 0 && (len(cfg.ExpectedPeerKey) != 32 || isAllZero(cfg.ExpectedPeerKey)) {
		return nil, ErrInvalidConfig
	}
	// Session IDs and tickets are public, so a requester must have a way to
	// tell its donor from anyone else who answers.
	switch {
	case role == relaywire.RoleRequester && ((cfg.PeerID == "" && len(cfg.ExpectedPeerKey) == 0) || len(cfg.IdentityKey) != 0),
		role == relaywire.RoleDonor && ((len(cfg.IdentityKey) == 0 && cfg.OwnKey == nil) || cfg.PeerID != ""),
		len(cfg.IdentityKey) != 0 && len(cfg.IdentityKey) != ed25519.PrivateKeySize:
		return nil, ErrInvalidConfig
	}
	claim := cfg.Claim
	if claim == "" {
		if claim = NewClaim(); len(cfg.IdentityKey) != 0 {
			claim = donorClaim(cfg.IdentityKey, cfg.SessionID)
		}
	}
	endpoint, err := NewEndpoint(EndpointConfig{
		RelayURL: cfg.RelayURL, RelayTicket: cfg.RelayTicket, SessionID: cfg.SessionID,
		Role: role, HTTP: cfg.HTTP, Wait: cfg.Wait, Claim: claim,
	})
	if err != nil {
		return nil, err
	}
	if cfg.RelayClock {
		now, err := RelayNow(ctx, cfg.HTTP, cfg.RelayURL, cfg.Now)
		if err != nil {
			return nil, err
		}
		cfg.Now = now
	}
	kp := cfg.OwnKey
	if kp == nil {
		var err error
		kp, err = relaywire.GenerateKey()
		if err != nil {
			return nil, err
		}
	}
	intro, err := relaywire.NewIntroduce(cfg.SessionID, cfg.RelayTicket, kp, cfg.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if len(cfg.IdentityKey) != 0 {
		if err := intro.Sign(cfg.IdentityKey); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
	}
	rawIntro, err := relaywire.EncodeIntroduce(intro)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if err := endpoint.Send(ctx, rawIntro); err != nil {
		return nil, err
	}
	rawPeerIntro, err := endpoint.Recv(ctx)
	if err != nil {
		return nil, err
	}
	peerIntro, err := relaywire.DecodeIntroduce(rawPeerIntro)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid peer introduce", ErrPeerRejected)
	}
	if peerIntro.SessionID != cfg.SessionID || peerIntro.RelayTicket != cfg.RelayTicket {
		return nil, fmt.Errorf("%w: peer session mismatch", ErrPeerRejected)
	}
	if len(cfg.ExpectedPeerKey) > 0 && subtle.ConstantTimeCompare(peerIntro.PublicKey, cfg.ExpectedPeerKey) != 1 {
		return nil, fmt.Errorf("%w: peer key mismatch", ErrPeerRejected)
	}
	if cfg.PeerID != "" && !peerIntro.SignedBy(cfg.PeerID) {
		return nil, fmt.Errorf("%w: the chosen donor did not sign the handshake", ErrPeerRejected)
	}
	path := relaywire.Path{RelayURL: cfg.RelayURL, RelayTicket: cfg.RelayTicket}
	transport, err := relaywire.Establish(relaywire.EstablishConfig{
		Role: role, OwnKey: kp, OwnIntroduce: intro, PeerIntroduce: peerIntro,
		Path: path, Now: cfg.Now, TTL: cfg.TTL,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPeerRejected, err)
	}
	flowRole := sharedflow.RoleRequester
	if role == relaywire.RoleDonor {
		flowRole = sharedflow.RoleDonor
	}
	machine, err := sharedflow.New(sharedflow.Config{Role: flowRole, Mode: cfg.Mode, Now: cfg.Now})
	if err != nil {
		transport.Close()
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	session, err := sharedsession.New(sharedsession.Config{
		Role: flowRole, Mode: cfg.Mode, Machine: machine, Transport: transport, Now: cfg.Now,
	})
	if err != nil {
		transport.Close()
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	return &Peer{endpoint: endpoint, session: session, role: role, mode: cfg.Mode, sessionID: cfg.SessionID, ticket: cfg.RelayTicket}, nil
}

func (p *Peer) SessionID() string     { return p.sessionID }
func (p *Peer) RelayTicket() string   { return p.ticket }
func (p *Peer) Role() relaywire.Role  { return p.role }
func (p *Peer) Mode() sharedflow.Mode { return p.mode }

// State returns the metadata-only sharedflow snapshot for tests/diagnostics.
func (p *Peer) State() sharedflow.Snapshot {
	if p == nil || p.session == nil {
		return sharedflow.Snapshot{}
	}
	return p.session.State()
}

// SendMessage seals one protocol message into an encrypted padded frame and
// posts it through the relay.
func (p *Peer) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if p == nil || p.session == nil {
		return ErrInvalidConfig
	}
	frame, err := p.session.Send(msg)
	if err != nil {
		return err
	}
	return p.endpoint.Send(ctx, frame)
}

// SendMessageUntil is SendMessage for a last message that must get through: while
// the relay cannot be reached it tries again until ctx ends. The message may
// then arrive twice.
func (p *Peer) SendMessageUntil(ctx context.Context, msg *sharedproto.Message) error {
	if p == nil || p.session == nil {
		return ErrInvalidConfig
	}
	frame, err := p.session.Send(msg)
	if err != nil {
		return err
	}
	for {
		err := p.endpoint.Send(ctx, frame)
		var lost *lostError
		if !errors.As(err, &lost) {
			return err
		}
		if err := sleep(ctx, p.endpoint.tryTime/12); err != nil {
			return fmt.Errorf("%w: %v", ErrRelayRejected, err)
		}
	}
}

// PollMessage returns the peer's next message if the relay already holds
// one, or nil, nil without waiting.
func (p *Peer) PollMessage(ctx context.Context) (*sharedproto.Message, error) {
	if p == nil || p.session == nil {
		return nil, ErrInvalidConfig
	}
	frame, err := p.endpoint.TryRecv(ctx)
	if err != nil || frame == nil {
		return nil, err
	}
	return p.session.Receive(frame)
}

// RecvMessage polls the relay, authenticates/decrypts one frame and applies
// the strict protocol state machine.
func (p *Peer) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	if p == nil || p.session == nil {
		return nil, ErrInvalidConfig
	}
	frame, err := p.endpoint.Recv(ctx)
	if err != nil {
		return nil, err
	}
	return p.session.Receive(frame)
}

// Close wipes session keys and makes the peer unusable.
func (p *Peer) Close() error {
	if p != nil && p.session != nil {
		p.session.Close()
	}
	return nil
}

// DefaultTLSClient returns a client using the system trust store with a
// bounded timeout for tests/dev callers that do not inject one. Loopback tests
// should inject httptest.Server.Client() to trust the ephemeral test CA.
func DefaultTLSClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second, Transport: RelayTransport(&tls.Config{MinVersion: tls.VersionTLS13})}
}

// RelayTransport returns the transport for a relay client.
func RelayTransport(conf *tls.Config) *http.Transport {
	return &http.Transport{
		TLSClientConfig: conf,
		// Setting TLSClientConfig would otherwise turn HTTP/2 off, and one
		// shared connection keeps its send window between tokens.
		ForceAttemptHTTP2: true,
		// Every request shares that connection, so a dead one is found and
		// closed soon enough for a repeat to use another.
		HTTP2:               &http.HTTP2Config{SendPingTimeout: 2 * time.Second, PingTimeout: 2 * time.Second},
		TLSHandshakeTimeout: 5 * time.Second,
	}
}
