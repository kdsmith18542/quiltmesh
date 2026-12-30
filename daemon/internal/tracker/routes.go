package tracker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/clientaddr"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

// WholeModelStage is the route stage id of a whole-model route.
const WholeModelStage = "model"

const (
	maxRouteAnnounceSkew = 15 * time.Minute
	maxRouteHintBytes    = 64 << 10
	maxRouteHorizon      = 24 * time.Hour
	maxRouteHintsPerMan  = 1024

	maxChainHintsPerMan      = 1024
	reservedChainHintsPerMan = 24

	maxOperatorCertBytes = 32 << 10
)

var (
	routeManRE     = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	routeStageRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	routeSessionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
	routeCapsRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)
)

// RouteHint is a metadata-only warm-route availability hint (09 §3/§5.4).
// It contains no prompt, request ID, user identity or model content; the
// donor node key signs the canonical announcement so clients can verify it
// independently of the tracker they received it from.
type RouteHint struct {
	Manifest           string  `json:"manifest"`
	Stage              string  `json:"stage"`
	DonorID            string  `json:"donor_id"`
	RelayURL           string  `json:"relay_url"`
	RelayTicket        string  `json:"relay_ticket"`
	SessionID          string  `json:"session_id"`
	CapsClass          string  `json:"caps_class,omitempty"`
	Loaded             bool    `json:"loaded,omitempty"`
	MemoryBytes        uint64  `json:"memory_bytes"`
	ContextMax         uint32  `json:"context_max"`
	MaxBatch           uint64  `json:"max_batch"`
	RTTMs              uint64  `json:"rtt_ms,omitempty"`
	BandwidthMbps      float64 `json:"bandwidth_mbps,omitempty"`
	QueuePosition      uint64  `json:"queue_position,omitempty"` // for a chain donor, the chats it serves already
	LeaseExpiresMs     int64   `json:"lease_expires_ms"`
	ExpiresAtMs        int64   `json:"expires_at_ms"`
	LayerStart         uint32  `json:"layer_start,omitempty"`         // first layer of a chain donor's run
	LayerEnd           uint32  `json:"layer_end,omitempty"`           // one past the last layer of that run
	OperatorCert       string  `json:"operator_cert,omitempty"`       // base64 DSSE role certificate envelope
	OperatorPossession string  `json:"operator_possession,omitempty"` // base64 Ed25519 session possession proof
}

// WarmRouteEntry converts the hint into a planner route entry.
func (h RouteHint) WarmRouteEntry() warmroute.RouteEntry {
	return warmroute.RouteEntry{
		Manifest: h.Manifest, DonorID: h.DonorID,
		RelayURL: h.RelayURL, RelayTicket: h.RelayTicket,
		SessionID: h.SessionID, CapsClass: h.CapsClass,
		Stage: h.Stage, Loaded: h.Loaded, MemoryBytes: h.MemoryBytes,
		ContextMax: h.ContextMax, MaxBatch: h.MaxBatch, RTTMs: h.RTTMs,
		BandwidthMbps: h.BandwidthMbps, QueuePosition: h.QueuePosition,
		LeaseExpires: time.UnixMilli(h.LeaseExpiresMs).UTC(),
		ExpiresAt:    time.UnixMilli(h.ExpiresAtMs).UTC(),
		OperatorCert: h.OperatorCert, OperatorPossession: h.OperatorPossession,
	}
}

// RoutePossessionContext is the canonical session-bound context signed by a
// donor node key to prove possession of the key certified by its optional
// operator role certificate. It binds manifest/stage, donor id, relay path and
// session id, and the layers when set, so proofs cannot be replayed on another
// route or session.
func RoutePossessionContext(h RouteHint) []byte {
	raw, _ := manifest.CanonicalJSON(struct {
		V           int    `json:"v"`
		Manifest    string `json:"manifest"`
		Stage       string `json:"stage"`
		DonorID     string `json:"donor_id"`
		RelayURL    string `json:"relay_url"`
		RelayTicket string `json:"relay_ticket"`
		SessionID   string `json:"session_id"`
		LayerStart  uint32 `json:"layer_start,omitempty"`
		LayerEnd    uint32 `json:"layer_end,omitempty"`
	}{
		V: 0, Manifest: h.Manifest, Stage: h.Stage, DonorID: h.DonorID,
		RelayURL: h.RelayURL, RelayTicket: h.RelayTicket, SessionID: h.SessionID,
		LayerStart: h.LayerStart, LayerEnd: h.LayerEnd,
	})
	return raw
}

// RouteAnnounceRequest is one signed donor warm-route announcement.
type RouteAnnounceRequest struct {
	Hint RouteHint `json:"hint"`
	TS   int64     `json:"ts"`
	Sig  string    `json:"sig"`
}

type routeAnnouncePayload struct {
	Hint RouteHint `json:"hint"`
	TS   int64     `json:"ts"`
}

func routeAnnounceSigningBytes(req RouteAnnounceRequest) ([]byte, error) {
	return manifest.CanonicalJSON(routeAnnouncePayload{Hint: req.Hint, TS: req.TS})
}

func validateRouteHint(h RouteHint, now time.Time) error {
	if !routeManRE.MatchString(h.Manifest) || !routeStageRE.MatchString(h.Stage) {
		return errors.New("invalid route manifest/stage")
	}
	if h.Stage == ChainStageID {
		if h.LayerStart >= h.LayerEnd {
			return errors.New("invalid route layers")
		}
	} else if h.LayerStart != 0 || h.LayerEnd != 0 {
		return errors.New("route layers without a chain stage")
	}
	if _, err := identity.ParseNodeID(h.DonorID); err != nil {
		return errors.New("invalid route donor id")
	}
	if err := relaywire.RequireRelayOnly(relaywire.Path{RelayURL: h.RelayURL, RelayTicket: h.RelayTicket}); err != nil {
		return errors.New("invalid route relay path")
	}
	if !routeSessionRE.MatchString(h.SessionID) {
		return errors.New("invalid route session id")
	}
	if h.CapsClass != "" && !routeCapsRE.MatchString(h.CapsClass) {
		return errors.New("invalid route capability class")
	}
	if h.MemoryBytes == 0 || h.ContextMax == 0 || h.ContextMax > (1<<24) ||
		h.MaxBatch == 0 || h.MaxBatch > (1<<20) || h.QueuePosition > (1<<32) {
		return errors.New("invalid route bounds")
	}
	if math.IsNaN(h.BandwidthMbps) || math.IsInf(h.BandwidthMbps, 0) ||
		h.BandwidthMbps < 0 || h.BandwidthMbps > 1e6 || h.RTTMs > uint64(maxRouteHorizon/time.Millisecond) {
		return errors.New("invalid route metrics")
	}
	nowMs := now.UTC().UnixMilli()
	horizon := now.Add(maxRouteHorizon).UnixMilli()
	if h.LeaseExpiresMs <= nowMs || h.LeaseExpiresMs > horizon || h.ExpiresAtMs <= nowMs || h.ExpiresAtMs > horizon {
		return errors.New("invalid route expiry")
	}
	if (h.OperatorCert == "") != (h.OperatorPossession == "") {
		return errors.New("invalid route operator credential pairing")
	}
	if h.OperatorCert != "" {
		rawCert, err := base64.StdEncoding.DecodeString(h.OperatorCert)
		if err != nil || len(rawCert) == 0 || len(rawCert) > maxOperatorCertBytes {
			return errors.New("invalid route operator certificate")
		}
		env, err := rolecert.DecodeEnvelope(rawCert)
		if err != nil || env.PayloadType != rolecert.CertificatePayloadType {
			return errors.New("invalid route operator certificate")
		}
		rawSig, err := base64.StdEncoding.DecodeString(h.OperatorPossession)
		if err != nil || len(rawSig) != ed25519.SignatureSize {
			return errors.New("invalid route operator possession proof")
		}
		pub, err := identity.ParseNodeID(h.DonorID)
		if err != nil || rolecert.VerifyPossession(pub, RoutePossessionContext(h), rawSig) != nil {
			return errors.New("invalid route operator possession proof")
		}
	}
	return nil
}

// SignRouteAnnounce fills DonorID/TS/Sig on a metadata-only warm route
// announcement using the donor node key.
func SignRouteAnnounce(hint RouteHint, priv ed25519.PrivateKey, now time.Time) (RouteAnnounceRequest, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return RouteAnnounceRequest{}, errors.New("missing donor signing key")
	}
	now = now.UTC()
	hint.DonorID = identity.NodeID(priv.Public().(ed25519.PublicKey))
	if err := validateRouteHint(hint, now); err != nil {
		return RouteAnnounceRequest{}, err
	}
	req := RouteAnnounceRequest{Hint: hint, TS: now.Unix()}
	raw, err := routeAnnounceSigningBytes(req)
	if err != nil {
		return RouteAnnounceRequest{}, err
	}
	req.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
	return req, nil
}

// VerifyRouteAnnounce checks the route hint bounds, timestamp window and
// donor node signature.
func VerifyRouteAnnounce(req RouteAnnounceRequest, now time.Time) error {
	now = now.UTC()
	if err := validateRouteHint(req.Hint, now); err != nil {
		return err
	}
	if req.TS == 0 {
		return errors.New("missing route announce timestamp")
	}
	skew := now.Sub(time.Unix(req.TS, 0))
	if skew > maxRouteAnnounceSkew || skew < -maxRouteAnnounceSkew {
		return errors.New("stale route announce timestamp")
	}
	pub, err := identity.ParseNodeID(req.Hint.DonorID)
	if err != nil {
		return errors.New("invalid route donor id")
	}
	sig, err := base64.StdEncoding.DecodeString(req.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("bad route announce signature encoding")
	}
	raw, err := routeAnnounceSigningBytes(req)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, raw, sig) {
		return errors.New("bad route announce signature")
	}
	return nil
}

// RouteWithdrawRequest withdraws a donor's warm route hint (for example when
// Shared mode is disabled or the donor session ends).
type RouteWithdrawRequest struct {
	Manifest string `json:"manifest"`
	Stage    string `json:"stage"`
	DonorID  string `json:"donor_id"`
	Serving  bool   `json:"serving,omitempty"` // unlisted because it is serving a reply
	TS       int64  `json:"ts"`
	Sig      string `json:"sig"`
}

type routeWithdrawPayload struct {
	Manifest string `json:"manifest"`
	Stage    string `json:"stage"`
	DonorID  string `json:"donor_id"`
	Serving  bool   `json:"serving,omitempty"`
	TS       int64  `json:"ts"`
}

func routeWithdrawSigningBytes(req RouteWithdrawRequest) ([]byte, error) {
	return manifest.CanonicalJSON(routeWithdrawPayload{
		Manifest: req.Manifest, Stage: req.Stage, DonorID: req.DonorID, Serving: req.Serving, TS: req.TS,
	})
}

// SignRouteWithdraw signs a withdrawal request for one donor/stage hint.
func SignRouteWithdraw(man, stage string, priv ed25519.PrivateKey, now time.Time) (RouteWithdrawRequest, error) {
	return signRouteWithdraw(man, stage, false, priv, now)
}

// SignRouteWithdrawServing signs a withdrawal by a donor that starts serving a
// reply and will be listed again.
func SignRouteWithdrawServing(man, stage string, priv ed25519.PrivateKey, now time.Time) (RouteWithdrawRequest, error) {
	return signRouteWithdraw(man, stage, true, priv, now)
}

func signRouteWithdraw(man, stage string, serving bool, priv ed25519.PrivateKey, now time.Time) (RouteWithdrawRequest, error) {
	if len(priv) != ed25519.PrivateKeySize || !routeManRE.MatchString(man) || !routeStageRE.MatchString(stage) {
		return RouteWithdrawRequest{}, errors.New("invalid route withdraw request")
	}
	req := RouteWithdrawRequest{
		Manifest: man, Stage: stage,
		DonorID: identity.NodeID(priv.Public().(ed25519.PublicKey)),
		Serving: serving,
		TS:      now.UTC().Unix(),
	}
	raw, err := routeWithdrawSigningBytes(req)
	if err != nil {
		return RouteWithdrawRequest{}, err
	}
	req.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
	return req, nil
}

// VerifyRouteWithdraw checks a signed warm-route withdrawal.
func VerifyRouteWithdraw(req RouteWithdrawRequest, now time.Time) error {
	if !routeManRE.MatchString(req.Manifest) || !routeStageRE.MatchString(req.Stage) {
		return errors.New("invalid route withdraw fields")
	}
	if req.TS == 0 {
		return errors.New("missing route withdraw timestamp")
	}
	skew := now.UTC().Sub(time.Unix(req.TS, 0))
	if skew > maxRouteAnnounceSkew || skew < -maxRouteAnnounceSkew {
		return errors.New("stale route withdraw timestamp")
	}
	pub, err := identity.ParseNodeID(req.DonorID)
	if err != nil {
		return errors.New("invalid route withdraw donor id")
	}
	sig, err := base64.StdEncoding.DecodeString(req.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("bad route withdraw signature encoding")
	}
	raw, err := routeWithdrawSigningBytes(req)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, raw, sig) {
		return errors.New("bad route withdraw signature")
	}
	return nil
}

// RouteAnnounceResponse is returned by POST /v0/routes/announce.
type RouteAnnounceResponse struct {
	Interval int `json:"interval"`
}

// RouteWithdrawResponse is returned by POST /v0/routes/withdraw.
type RouteWithdrawResponse struct {
	Withdrawn bool `json:"withdrawn"`
}

// RouteResponse is returned by GET /v0/routes.
type RouteResponse struct {
	Routes   []RouteAnnounceRequest `json:"routes"`
	Interval int                    `json:"interval"`
}

type storedRoute struct {
	req        RouteAnnounceRequest
	lastSeen   time.Time
	maintainer bool // its operator certificate was verified against configured roots
}

func routeKey(donorID, stage string) string { return donorID + "\x00" + stage }

func (t *Tracker) pruneRoutesLocked(man string, now time.Time) {
	routes := t.routes[man]
	if routes == nil {
		return
	}
	nowMs := now.UnixMilli()
	for key, e := range routes {
		ttl := t.ttl
		if e.req.Hint.Stage == ChainStageID {
			ttl = min(ttl, chainTTL)
		}
		if now.Sub(e.lastSeen) > ttl || e.req.Hint.ExpiresAtMs <= nowMs || e.req.Hint.LeaseExpiresMs <= nowMs {
			delete(routes, key)
		}
	}
	if len(routes) == 0 {
		delete(t.routes, man)
	}
}

func (t *Tracker) pruneAllRoutesLocked(now time.Time) {
	for man := range t.routes {
		t.pruneRoutesLocked(man, now)
	}
}

func (t *Tracker) handleRouteAnnounce(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, maxRouteHintBytes)
	var req RouteAnnounceRequest
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad route announce JSON")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad route announce JSON")
		return
	}
	now := t.now().UTC()
	if err := VerifyRouteAnnounce(req, now); err != nil {
		writeError(w, http.StatusBadRequest, "invalid route announce")
		return
	}
	// A whole-model route is maintainer-only: volunteer donors announce model
	// slices (pipeline stages) and never a whole model.
	if req.Hint.Stage == WholeModelStage && req.Hint.OperatorCert == "" {
		writeError(w, http.StatusBadRequest, "whole-model routes are maintainer-only")
		return
	}
	if err := checkChainHint(t.enabledChainModels(), req.Hint); err != nil {
		writeError(w, http.StatusBadRequest, "invalid route announce")
		return
	}
	maintainer := false
	if req.Hint.OperatorCert != "" {
		if tr := t.operatorTrust(); tr != nil {
			if err := verifyOperatorCredential(tr, req.Hint.OperatorCert, req.Hint.OperatorPossession, RoutePossessionContext(req.Hint), now); err != nil {
				writeError(w, http.StatusBadRequest, "invalid route operator credentials")
				return
			}
			maintainer = true
		}
	}
	var sum [sha256.Size]byte
	if req.Hint.Stage == ChainStageID {
		raw, err := routeAnnounceSigningBytes(req)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid route announce")
			return
		}
		sum = sha256.Sum256(raw)
	}
	interval, refused := t.storeAnnounce(req, sum, maintainer, t.clientAddr(r), now)
	if refused != nil {
		refused.write(w)
		return
	}
	writeJSON(w, http.StatusOK, RouteAnnounceResponse{Interval: interval})
}

// storeAnnounce lists a verified announcement. sum is the digest of its signed
// bytes for stage "chain".
func (t *Tracker) storeAnnounce(req RouteAnnounceRequest, sum [sha256.Size]byte, maintainer bool, from clientaddr.Addr, now time.Time) (interval int, refused *refusal) {
	h := req.Hint
	chain := h.Stage == ChainStageID
	t.mu.Lock()
	defer t.mu.Unlock()
	if chain {
		now = t.now().UTC()
		repeat, ok := t.chainOrderLocked(h.DonorID, req.TS, sum, now)
		if repeat {
			return t.interval, nil
		}
		if !ok {
			return 0, &refusal{status: http.StatusConflict, msg: "route announce is not newer than the last one"}
		}
		if refused := t.admitDonorLocked(h.DonorID, from, maintainer, now); refused != nil {
			return 0, refused
		}
	}
	if len(t.buckets) > 1024 {
		t.pruneBucketsLocked(now)
	}
	// A project server lists a new session after every request it serves, so
	// the limit would cap how many requests it can take.
	projectServer := maintainer && h.Stage == WholeModelStage
	if !projectServer && !t.allowAnnounceLocked(h.DonorID, now) {
		return 0, tooMany("5", "route announce rate limit exceeded")
	}
	// The shared models are few, so chain donors of one need no room among the
	// manifests, which other stages can fill.
	shared := chain && slices.ContainsFunc(t.chainModels, func(m chainplan.Model) bool { return m.Manifest == h.Manifest })
	if !shared && len(t.routes) >= t.maxManifests && t.routes[h.Manifest] == nil {
		t.pruneAllRoutesLocked(now)
		if len(t.routes) >= t.maxManifests {
			return 0, tooMany("", "route manifest capacity reached")
		}
	}
	t.pruneRoutesLocked(h.Manifest, now)
	routes := t.routes[h.Manifest]
	key := routeKey(h.DonorID, h.Stage)
	if _, exists := routes[key]; !exists && !t.roomForHint(routes, chain, maintainer) {
		return 0, tooMany("", "route hint capacity reached")
	}
	if routes == nil {
		routes = map[string]storedRoute{}
		t.routes[h.Manifest] = routes
	}
	if chain && routes[key].req.Hint.SessionID != h.SessionID {
		// The session that a requester was given is used up.
		delete(t.holds, h.DonorID)
	}
	routes[key] = storedRoute{req: req, lastSeen: now, maintainer: maintainer}
	if chain {
		rec := t.donorRecordLocked(h.DonorID)
		rec.signedTS, rec.signedSum = req.TS, sum
		t.chainAnnouncedLocked(rec, h)
	}
	return t.interval, nil
}

// roomForHint reports whether a manifest's routes have room for another hint.
// Chain hints and those of all other stages are counted apart, so that neither
// can crowd out the other.
func (t *Tracker) roomForHint(routes map[string]storedRoute, chain, maintainer bool) bool {
	room := t.maxRouteHintsPerManifest
	if chain {
		room = t.maxChainHints
		if !maintainer {
			room -= t.reservedChainHints
		}
	}
	n := 0
	for _, e := range routes {
		if (e.req.Hint.Stage == ChainStageID) == chain {
			n++
		}
	}
	return n < room
}

func (t *Tracker) handleRouteWithdraw(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, maxRouteHintBytes)
	var req RouteWithdrawRequest
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad route withdraw JSON")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad route withdraw JSON")
		return
	}
	now := t.now().UTC()
	if err := VerifyRouteWithdraw(req, now); err != nil {
		writeError(w, http.StatusBadRequest, "invalid route withdraw")
		return
	}
	var sum [sha256.Size]byte
	if req.Stage == ChainStageID {
		raw, err := routeWithdrawSigningBytes(req)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid route withdraw")
			return
		}
		sum = sha256.Sum256(raw)
	}
	withdrawn, refused := t.storeWithdraw(req, sum, t.clientAddr(r), now)
	if refused != nil {
		refused.write(w)
		return
	}
	writeJSON(w, http.StatusOK, RouteWithdrawResponse{Withdrawn: withdrawn})
}

// storeWithdraw ends a listing after a verified withdrawal. sum is the digest
// of its signed bytes for stage "chain".
func (t *Tracker) storeWithdraw(req RouteWithdrawRequest, sum [sha256.Size]byte, from clientaddr.Addr, now time.Time) (withdrawn bool, refused *refusal) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if req.Stage == ChainStageID {
		now = t.now().UTC()
		repeat, ok := t.chainOrderLocked(req.DonorID, req.TS, sum, now)
		if repeat {
			return false, nil
		}
		if !ok {
			return false, &refusal{status: http.StatusConflict, msg: "route withdraw is not newer than the last message"}
		}
		// Without a record, an announcement signed before this withdrawal could
		// still be replayed, so one is needed even for a donor not listed here.
		if refused := t.admitDonorLocked(req.DonorID, from, false, now); refused != nil {
			return false, refused
		}
		delete(t.holds, req.DonorID)
	}
	t.pruneRoutesLocked(req.Manifest, now)
	var was *storedRoute
	if routes := t.routes[req.Manifest]; routes != nil {
		if e, ok := routes[routeKey(req.DonorID, req.Stage)]; ok {
			was = &e
			delete(routes, routeKey(req.DonorID, req.Stage))
			withdrawn = true
		}
		if len(routes) == 0 {
			delete(t.routes, req.Manifest)
		}
	}
	if req.Stage == ChainStageID {
		rec := t.donorRecordLocked(req.DonorID)
		rec.signedTS, rec.signedSum = req.TS, sum
		t.chainWithdrawnLocked(rec, req, was, now)
	}
	return withdrawn, nil
}

func (t *Tracker) handleRoutes(w http.ResponseWriter, r *http.Request) {
	man := r.URL.Query().Get("man")
	if !routeManRE.MatchString(man) {
		writeError(w, http.StatusBadRequest, "bad manifest digest")
		return
	}
	stage := r.URL.Query().Get("stage")
	if stage != "" && !routeStageRE.MatchString(stage) {
		writeError(w, http.StatusBadRequest, "bad stage")
		return
	}
	now := t.now().UTC()
	t.mu.Lock()
	t.pruneRoutesLocked(man, now)
	out := make([]RouteAnnounceRequest, 0)
	for _, e := range t.routes[man] {
		if stage != "" && e.req.Hint.Stage != stage {
			continue
		}
		out = append(out, e.req)
	}
	interval := t.interval
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Hint.DonorID != out[j].Hint.DonorID {
			return out[i].Hint.DonorID < out[j].Hint.DonorID
		}
		return out[i].Hint.Stage < out[j].Hint.Stage
	})
	writeJSON(w, http.StatusOK, RouteResponse{Routes: out, Interval: interval})
}

func (c *Client) doJSON(req *http.Request, out any) error {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tracker returned %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode tracker response: %w", err)
	}
	return nil
}

// AnnounceRoute registers a signed warm-route hint with the tracker.
func (c *Client) AnnounceRoute(ctx context.Context, req RouteAnnounceRequest) (RouteAnnounceResponse, error) {
	var resp RouteAnnounceResponse
	raw, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v0/routes/announce", bytes.NewReader(raw))
	if err != nil {
		return resp, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	return resp, c.doJSON(hreq, &resp)
}

// WithdrawRoute removes a previously announced warm-route hint.
func (c *Client) WithdrawRoute(ctx context.Context, req RouteWithdrawRequest) (RouteWithdrawResponse, error) {
	var resp RouteWithdrawResponse
	raw, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v0/routes/withdraw", bytes.NewReader(raw))
	if err != nil {
		return resp, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	return resp, c.doJSON(hreq, &resp)
}

// Routes lists signed warm-route hints for one manifest and optional stage.
func (c *Client) Routes(ctx context.Context, man, stage string) (RouteResponse, error) {
	var resp RouteResponse
	u := c.BaseURL + "/v0/routes?man=" + url.QueryEscape(man)
	if stage != "" {
		u += "&stage=" + url.QueryEscape(stage)
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return resp, err
	}
	return resp, c.doJSON(hreq, &resp)
}
