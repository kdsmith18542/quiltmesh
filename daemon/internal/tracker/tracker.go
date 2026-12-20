// Package tracker implements a small HTTPS/loopback peer tracker for the
// Phase 0 MVP. The public API follows SPEC §6 (/v0/announce) plus a read-only
// GET /v0/peers lookup used by the daemon before a sidecar fetch job.
package tracker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
)

type AnnounceRequest struct {
	Man      string          `json:"man"`
	NodeID   string          `json:"node_id,omitempty"`
	RelayURL string          `json:"relay_url,omitempty"`
	Have     string          `json:"have,omitempty"`
	Ticket   json.RawMessage `json:"ticket"`
	TS       int64           `json:"ts,omitempty"`
	Sig      string          `json:"sig,omitempty"`
}

const maxAnnounceSkew = 15 * time.Minute

type announcePayload struct {
	Man      string          `json:"man"`
	NodeID   string          `json:"node_id"`
	RelayURL string          `json:"relay_url,omitempty"`
	Have     string          `json:"have,omitempty"`
	Ticket   json.RawMessage `json:"ticket"`
	TS       int64           `json:"ts"`
}

func announceSigningBytes(req AnnounceRequest) ([]byte, error) {
	return manifest.CanonicalJSON(announcePayload{
		Man:      req.Man,
		NodeID:   req.NodeID,
		RelayURL: req.RelayURL,
		Have:     req.Have,
		Ticket:   req.Ticket,
		TS:       req.TS,
	})
}

// SignAnnounce fills NodeID, TS and Sig on an announce request using the
// node's Ed25519 key.
func SignAnnounce(req AnnounceRequest, priv ed25519.PrivateKey, now time.Time) (AnnounceRequest, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return req, errors.New("missing node signing key")
	}
	pub := priv.Public().(ed25519.PublicKey)
	req.NodeID = identity.NodeID(pub)
	req.TS = now.UTC().Unix()
	req.Sig = ""
	raw, err := announceSigningBytes(req)
	if err != nil {
		return req, err
	}
	req.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
	return req, nil
}

// VerifyAnnounce checks the node signature and timestamp window of an
// announce request.
func VerifyAnnounce(req AnnounceRequest, now time.Time) error {
	if !validManifestID(req.Man) {
		return errors.New("bad manifest digest")
	}
	pub, err := identity.ParseNodeID(req.NodeID)
	if err != nil {
		return fmt.Errorf("bad node id: %w", err)
	}
	if req.TS == 0 {
		return errors.New("missing announce timestamp")
	}
	skew := now.UTC().Sub(time.Unix(req.TS, 0))
	if skew > maxAnnounceSkew || skew < -maxAnnounceSkew {
		return errors.New("stale announce timestamp")
	}
	sig, err := base64.StdEncoding.DecodeString(req.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("bad announce signature encoding")
	}
	raw, err := announceSigningBytes(req)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, raw, sig) {
		return errors.New("bad announce signature")
	}
	return nil
}

type Peer struct {
	NodeID   string          `json:"node_id,omitempty"`
	RelayURL string          `json:"relay_url,omitempty"`
	Ticket   json.RawMessage `json:"ticket"`
}

type Response struct {
	Peers    []Peer `json:"peers"`
	Interval int    `json:"interval"`
}

type entry struct {
	peer     Peer
	lastSeen time.Time
}

type rateBucket struct {
	tokens float64
	last   time.Time
}

type Tracker struct {
	mu       sync.Mutex
	byMan    map[string]map[string]entry
	routes   map[string]map[string]storedRoute
	ttl      time.Duration
	interval int
	now      func() time.Time

	buckets                  map[string]*rateBucket
	announceRate             float64 // tokens per second per node
	announceBurst            float64
	maxPeersPerManifest      int
	maxRouteHintsPerManifest int
	maxManifests             int
}

func New(ttl time.Duration, intervalSeconds int) *Tracker {
	if ttl <= 0 {
		ttl = 60 * time.Minute
	}
	if intervalSeconds <= 0 {
		intervalSeconds = 1800
	}
	return &Tracker{
		byMan:                    map[string]map[string]entry{},
		routes:                   map[string]map[string]storedRoute{},
		ttl:                      ttl,
		interval:                 intervalSeconds,
		now:                      time.Now,
		buckets:                  map[string]*rateBucket{},
		announceRate:             12.0 / 60.0, // 12 announces/min per signed node
		announceBurst:            10,
		maxPeersPerManifest:      1024,
		maxRouteHintsPerManifest: maxRouteHintsPerMan,
		maxManifests:             10000,
	}
}

func (t *Tracker) pruneLocked(man string) {
	now := t.now()
	peers := t.byMan[man]
	for key, e := range peers {
		if now.Sub(e.lastSeen) > t.ttl {
			delete(peers, key)
		}
	}
	if len(peers) == 0 {
		delete(t.byMan, man)
	}
}

func (t *Tracker) allowAnnounceLocked(nodeID string, now time.Time) bool {
	b, ok := t.buckets[nodeID]
	if !ok {
		b = &rateBucket{tokens: t.announceBurst, last: now}
		t.buckets[nodeID] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * t.announceRate
		if b.tokens > t.announceBurst {
			b.tokens = t.announceBurst
		}
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens -= 1
	return true
}

func (t *Tracker) pruneBucketsLocked(now time.Time) {
	cutoff := now.Add(-10 * time.Minute)
	for id, b := range t.buckets {
		if b.last.Before(cutoff) {
			delete(t.buckets, id)
		}
	}
}

func (t *Tracker) pruneAllLocked() {
	for man := range t.byMan {
		t.pruneLocked(man)
	}
}

func (t *Tracker) peersLocked(man string, excludeKey string) []Peer {
	t.pruneLocked(man)
	out := make([]Peer, 0, len(t.byMan[man]))
	for key, e := range t.byMan[man] {
		if key == excludeKey {
			continue
		}
		out = append(out, e.peer)
	}
	return out
}

func (t *Tracker) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /v0/stats", t.handleStats)
	mux.HandleFunc("POST /v0/announce", t.handleAnnounce)
	mux.HandleFunc("GET /v0/peers", t.handlePeers)
	mux.HandleFunc("POST /v0/routes/announce", t.handleRouteAnnounce)
	mux.HandleFunc("POST /v0/routes/withdraw", t.handleRouteWithdraw)
	mux.HandleFunc("GET /v0/routes", t.handleRoutes)
	return mux
}

type Stats struct {
	Manifests      int    `json:"manifests"`
	Peers          int    `json:"peers"`
	Nodes          int    `json:"nodes"`
	RouteManifests int    `json:"routeManifests"`
	RouteHints     int    `json:"routeHints"`
	TTL            string `json:"ttl"`
	TTLSeconds     int64  `json:"ttlSeconds"`
	Interval       int    `json:"interval"`
	RateLimit      struct {
		Burst     float64 `json:"burst"`
		PerMinute float64 `json:"perMinute"`
	} `json:"rateLimit"`
	MaxPeersPerManifest int `json:"maxPeersPerManifest"`
	MaxRouteHints       int `json:"maxRouteHints"`
	MaxManifests        int `json:"maxManifests"`
}

func (t *Tracker) handleStats(w http.ResponseWriter, r *http.Request) {
	t.mu.Lock()
	peers := 0
	nodes := map[string]bool{}
	for man := range t.byMan {
		t.pruneLocked(man)
		for key, e := range t.byMan[man] {
			peers++
			if e.peer.NodeID != "" {
				nodes[e.peer.NodeID] = true
			} else {
				nodes[key] = true
			}
		}
	}
	routeHints := 0
	now := t.now().UTC()
	for man := range t.routes {
		t.pruneRoutesLocked(man, now)
		routeHints += len(t.routes[man])
	}
	st := Stats{
		Manifests:           len(t.byMan),
		Peers:               peers,
		Nodes:               len(nodes),
		RouteManifests:      len(t.routes),
		RouteHints:          routeHints,
		TTL:                 t.ttl.String(),
		TTLSeconds:          int64(t.ttl.Seconds()),
		Interval:            t.interval,
		MaxPeersPerManifest: t.maxPeersPerManifest,
		MaxRouteHints:       t.maxRouteHintsPerManifest,
		MaxManifests:        t.maxManifests,
	}
	st.RateLimit.Burst = t.announceBurst
	st.RateLimit.PerMinute = t.announceRate * 60
	t.mu.Unlock()
	writeJSON(w, http.StatusOK, st)
}

func validManifestID(man string) bool {
	return len(man) >= len("man:")+64 && strings.HasPrefix(man, "man:")
}

func (t *Tracker) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, 64<<10)
	var req AnnounceRequest
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad announce JSON")
		return
	}
	if !validManifestID(req.Man) {
		writeError(w, http.StatusBadRequest, "bad manifest digest")
		return
	}
	var probe map[string]any
	if len(req.Ticket) == 0 || json.Unmarshal(req.Ticket, &probe) != nil || len(probe) == 0 {
		writeError(w, http.StatusBadRequest, "missing ticket")
		return
	}
	if err := VerifyAnnounce(req, t.now()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	key := req.NodeID
	if len(key) > 1024 {
		writeError(w, http.StatusBadRequest, "node key too long")
		return
	}
	now := t.now()
	t.mu.Lock()
	if len(t.buckets) > 1024 {
		t.pruneBucketsLocked(now)
	}
	if !t.allowAnnounceLocked(key, now) {
		t.mu.Unlock()
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusTooManyRequests, "announce rate limit exceeded")
		return
	}
	peers := t.byMan[req.Man]
	existing := false
	if peers != nil {
		_, existing = peers[key]
	}
	if !existing {
		if len(t.byMan) >= t.maxManifests && t.byMan[req.Man] == nil {
			t.pruneAllLocked()
		}
		if t.byMan[req.Man] == nil && len(t.byMan) >= t.maxManifests {
			t.mu.Unlock()
			writeError(w, http.StatusTooManyRequests, "tracker manifest capacity reached")
			return
		}
		if len(peers) >= t.maxPeersPerManifest {
			t.mu.Unlock()
			writeError(w, http.StatusTooManyRequests, "manifest peer capacity reached")
			return
		}
	}
	if t.byMan[req.Man] == nil {
		t.byMan[req.Man] = map[string]entry{}
	}
	t.byMan[req.Man][key] = entry{
		peer: Peer{
			NodeID:   req.NodeID,
			RelayURL: req.RelayURL,
			Ticket:   append(json.RawMessage(nil), req.Ticket...),
		},
		lastSeen: now,
	}
	resp := Response{Peers: t.peersLocked(req.Man, key), Interval: t.interval}
	t.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (t *Tracker) handlePeers(w http.ResponseWriter, r *http.Request) {
	man := r.URL.Query().Get("man")
	if !validManifestID(man) {
		writeError(w, http.StatusBadRequest, "bad manifest digest")
		return
	}
	t.mu.Lock()
	resp := Response{Peers: t.peersLocked(man, ""), Interval: t.interval}
	t.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Client is the daemon-side tracker client.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

func NewClient(baseURL string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), HTTP: hc}
}

func (c *Client) Announce(ctx context.Context, req AnnounceRequest) (Response, error) {
	var resp Response
	raw, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v0/announce", bytes.NewReader(raw))
	if err != nil {
		return resp, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	return c.do(hreq, &resp)
}

func (c *Client) Peers(ctx context.Context, man string) (Response, error) {
	var resp Response
	u := c.BaseURL + "/v0/peers?man=" + url.QueryEscape(man)
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return resp, err
	}
	return c.do(hreq, &resp)
}

func (c *Client) do(req *http.Request, out *Response) (Response, error) {
	var empty Response
	if err := c.doJSON(req, out); err != nil {
		return empty, err
	}
	return *out, nil
}

var ErrNoPeers = errors.New("no peers")
