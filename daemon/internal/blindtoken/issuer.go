package blindtoken

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cloudflare/circl/blindsign/blindrsa"
)

const (
	IssueHandlerPath      = "/v1/tokens/issue"
	MaxIssueRequestBytes  = 8 << 10
	MaxIssueResponseBytes = 8 << 10
	DefaultIssueTimeout   = 10 * time.Second
	MaxIssueTimeout       = 60 * time.Second
)

// IssueRequest is the strict JSON issuance request: a device-key signature
// authenticates the request to the issuer only, while the blinded message
// hides the token's eventual nonce/prefix/signature value from the issuer.
type IssueRequest struct {
	V              int    `json:"v"`
	KeyID          string `json:"key_id"`
	BlindedMessage []byte `json:"blinded_message"`
	DeviceKey      []byte `json:"device_key"`
	IssuedAtMs     int64  `json:"issued_at_ms"`
	Signature      []byte `json:"signature"`
}

// IssueResponse is the strict JSON issuance response.
type IssueResponse struct {
	V              int    `json:"v"`
	KeyID          string `json:"key_id"`
	BlindSignature []byte `json:"blind_signature"`
}

// IssueAuthorizer optionally gates issuance after device-key authentication
// and before the per-device cap is debited. Production issuers plug earned
// credit/receipt verification (or another policy) in here; nil allows bounded
// device-key issuance for local/test issuers.
type IssueAuthorizer interface {
	AuthorizeIssue(ctx context.Context, deviceKey []byte) error
}

// IssueAuthorizerFunc adapts a function to IssueAuthorizer.
type IssueAuthorizerFunc func(ctx context.Context, deviceKey []byte) error

func (f IssueAuthorizerFunc) AuthorizeIssue(ctx context.Context, deviceKey []byte) error {
	return f(ctx, deviceKey)
}

// IssuerKey pairs a published Key with its RSA private signing key.
type IssuerKey struct {
	Key
	PrivateKey *rsa.PrivateKey
}

// IssuerConfig configures one blind-token issuer. Keys must carry valid
// private RSA keys matching their public metadata.
type IssuerConfig struct {
	Keys         []IssuerKey
	MaxPerDevice int
	MaxDevices   int
	// StatePath optionally persists only hashed device keys with per-key
	// device counts/expiry metadata in a strict private 0600 JSON file across
	// restarts.
	StatePath string
	Now       func() time.Time
	Authorize IssueAuthorizer
}

type deviceUsage struct {
	count   int
	expires int64
}

// Issuer signs blinded tokens after authenticating device-key requests and
// enforcing bounded per-device/per-key caps. It never sees the unblinded token
// and retains only hashed device-key counters (bounded, expired; optionally
// persisted as metadata-only 0600 JSON via StatePath).
type Issuer struct {
	keys         *KeySet
	priv         map[string]*rsa.PrivateKey
	now          func() time.Time
	maxPerDevice int
	maxDevices   int
	statePath    string
	authorize    IssueAuthorizer
	mu           sync.Mutex
	devices      map[string]deviceUsage
}

func NewIssuer(cfg IssuerConfig) (*Issuer, error) {
	if len(cfg.Keys) == 0 || len(cfg.Keys) > 64 {
		return nil, ErrInvalidConfig
	}
	maxPerDevice := cfg.MaxPerDevice
	if maxPerDevice == 0 {
		maxPerDevice = DefaultIssueCap
	}
	if maxPerDevice < 1 || maxPerDevice > MaxIssuePerDevice {
		return nil, ErrInvalidConfig
	}
	maxDevices := cfg.MaxDevices
	if maxDevices == 0 {
		maxDevices = MaxDevices
	}
	if maxDevices < 1 || maxDevices > MaxDevices {
		return nil, ErrInvalidConfig
	}
	publicKeys := make([]Key, 0, len(cfg.Keys))
	privs := make(map[string]*rsa.PrivateKey, len(cfg.Keys))
	for _, ik := range cfg.Keys {
		if ik.PrivateKey == nil {
			return nil, ErrInvalidKey
		}
		if err := ik.PrivateKey.Validate(); err != nil {
			return nil, ErrInvalidKey
		}
		k := cloneKey(ik.Key)
		if k.PublicKey == nil {
			pk := ik.PrivateKey.PublicKey
			k.PublicKey = &pk
		} else if k.PublicKey.N.Cmp(ik.PrivateKey.PublicKey.N) != 0 || k.PublicKey.E != ik.PrivateKey.PublicKey.E {
			return nil, ErrInvalidKey
		}
		if err := validateKey(k); err != nil {
			return nil, err
		}
		if _, dup := privs[k.ID]; dup {
			return nil, ErrInvalidKey
		}
		publicKeys = append(publicKeys, k)
		privs[k.ID] = ik.PrivateKey
	}
	ks, err := NewKeySet(publicKeys)
	if err != nil {
		return nil, err
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	i := &Issuer{
		keys: ks, priv: privs, now: now, maxPerDevice: maxPerDevice, maxDevices: maxDevices,
		authorize: cfg.Authorize, devices: make(map[string]deviceUsage),
	}
	if cfg.StatePath != "" {
		if err := ensureStateDir(cfg.StatePath); err != nil {
			return nil, ErrIssuerState
		}
		i.statePath = cfg.StatePath
		if err := i.loadStateLocked(); err != nil {
			return nil, err
		}
	}
	return i, nil
}

type issuerDeviceState struct {
	DeviceHash string `json:"device_hash"`
	KeyID      string `json:"key_id"`
	Count      int    `json:"count"`
	ExpiresMs  int64  `json:"expires_ms"`
}

type issuerStateFile struct {
	V       int                 `json:"v"`
	Devices []issuerDeviceState `json:"devices"`
}

func (i *Issuer) loadStateLocked() error {
	raw, exists, err := readPrivateState(i.statePath)
	if err != nil || !exists {
		if err != nil {
			return ErrIssuerState
		}
		return nil
	}
	var f issuerStateFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return ErrIssuerState
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ErrIssuerState
	}
	if f.V != stateVersion || len(f.Devices) > MaxDevices {
		return ErrIssuerState
	}
	nowMs := i.now().UTC().UnixMilli()
	for _, row := range f.Devices {
		digest, derr := decodeStateDigest(row.DeviceHash)
		if derr != nil || !keyIDRE.MatchString(row.KeyID) || row.Count < 1 || row.Count > MaxIssuePerDevice ||
			row.ExpiresMs <= 0 {
			return ErrIssuerState
		}
		key, ok := i.keys.Key(row.KeyID)
		if !ok {
			// Rotated-out issuer keys no longer issue tokens.
			continue
		}
		if row.ExpiresMs != key.ExpiresMs {
			return ErrIssuerState
		}
		if row.ExpiresMs <= nowMs || nowMs < key.NotBeforeMs {
			continue
		}
		usageKey := string(digest[:]) + "\x00" + row.KeyID
		if _, dup := i.devices[usageKey]; dup {
			return ErrIssuerState
		}
		i.devices[usageKey] = deviceUsage{count: row.Count, expires: key.ExpiresMs}
	}
	if len(i.devices) > i.maxDevices {
		return ErrIssuerState
	}
	return nil
}

func (i *Issuer) saveStateLocked() error {
	if i.statePath == "" {
		return nil
	}
	rows := make([]issuerDeviceState, 0, len(i.devices))
	for key, usage := range i.devices {
		// The map key is a raw 32-byte digest (which may contain NUL bytes)
		// followed by a NUL separator and the key id. Do not split on NUL
		// because a digest byte can be zero.
		if len(key) <= 33 || key[32] != 0 || !keyIDRE.MatchString(key[33:]) {
			return errors.New("blindtoken: invalid issuer state key")
		}
		var digest [32]byte
		copy(digest[:], []byte(key[:32]))
		rows = append(rows, issuerDeviceState{
			DeviceHash: encodeStateDigest(digest), KeyID: key[33:],
			Count: usage.count, ExpiresMs: usage.expires,
		})
	}
	sort.Slice(rows, func(a, b int) bool {
		if rows[a].DeviceHash != rows[b].DeviceHash {
			return rows[a].DeviceHash < rows[b].DeviceHash
		}
		return rows[a].KeyID < rows[b].KeyID
	})
	return writePrivateState(i.statePath, issuerStateFile{V: stateVersion, Devices: rows})
}

// Keys exposes the issuer's public metadata keys.
func (i *Issuer) Keys() *KeySet {
	if i == nil {
		return nil
	}
	return i.keys
}

func issueSignatureMessage(req IssueRequest) []byte {
	b := make([]byte, 0, len(IssueDomain)+len(req.KeyID)+len(req.BlindedMessage)+len(req.DeviceKey)+16)
	b = append(b, IssueDomain...)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(req.KeyID)))
	b = append(b, lenBuf[:]...)
	b = append(b, req.KeyID...)
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(req.BlindedMessage)))
	b = append(b, lenBuf[:]...)
	b = append(b, req.BlindedMessage...)
	b = append(b, req.DeviceKey...)
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(req.IssuedAtMs))
	b = append(b, ts[:]...)
	return b
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func (i *Issuer) pruneDevicesLocked(nowMs int64) {
	for k, u := range i.devices {
		if u.expires <= nowMs {
			delete(i.devices, k)
		}
	}
}

// Issue authenticates and blind-signs one token request under the published
// per-device cap. Error values are fixed sentinels and never echo token or
// device bytes.
func (i *Issuer) Issue(ctx context.Context, req IssueRequest) (IssueResponse, error) {
	if i == nil || i.keys == nil {
		return IssueResponse{}, ErrInvalidConfig
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return IssueResponse{}, err
	}
	if req.V != Version || !keyIDRE.MatchString(req.KeyID) || len(req.DeviceKey) != ed25519.PublicKeySize ||
		allZero(req.DeviceKey) || len(req.Signature) != ed25519.SignatureSize || req.IssuedAtMs <= 0 {
		return IssueResponse{}, ErrInvalidRequest
	}
	priv, ok := i.priv[req.KeyID]
	if !ok {
		return IssueResponse{}, ErrUnknownKey
	}
	key, _ := i.keys.Key(req.KeyID)
	nowMs := i.now().UTC().UnixMilli()
	if req.IssuedAtMs > nowMs+DefaultIssueWindow.Milliseconds() ||
		req.IssuedAtMs < nowMs-DefaultIssueWindow.Milliseconds() {
		return IssueResponse{}, ErrRequestTime
	}
	if nowMs < key.NotBeforeMs || nowMs >= key.ExpiresMs {
		return IssueResponse{}, ErrKeyUnavailable
	}
	if len(req.BlindedMessage) != priv.Size() || len(req.BlindedMessage) > MaxBlindedMessage {
		return IssueResponse{}, ErrInvalidRequest
	}
	if !ed25519.Verify(ed25519.PublicKey(req.DeviceKey), issueSignatureMessage(req), req.Signature) {
		return IssueResponse{}, ErrDeviceSignature
	}
	if i.authorize != nil {
		if err := i.authorize.AuthorizeIssue(ctx, append([]byte(nil), req.DeviceKey...)); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return IssueResponse{}, err
			}
			return IssueResponse{}, ErrNotAuthorized
		}
	}
	deviceHash := sha256.Sum256(req.DeviceKey)
	usageKey := string(deviceHash[:]) + "\x00" + req.KeyID
	i.mu.Lock()
	defer i.mu.Unlock()
	i.pruneDevicesLocked(nowMs)
	usage := i.devices[usageKey]
	if usage.count >= i.maxPerDevice {
		return IssueResponse{}, ErrIssuanceCap
	}
	if _, exists := i.devices[usageKey]; !exists && len(i.devices) >= i.maxDevices {
		return IssueResponse{}, ErrIssuerBusy
	}
	signer := blindrsa.NewSigner(priv)
	blindSig, err := signer.BlindSign(append([]byte(nil), req.BlindedMessage...))
	if err != nil || len(blindSig) != priv.Size() {
		return IssueResponse{}, ErrInvalidRequest
	}
	prev, existed := i.devices[usageKey]
	usage.count++
	usage.expires = key.ExpiresMs
	i.devices[usageKey] = usage
	if err := i.saveStateLocked(); err != nil {
		if existed {
			i.devices[usageKey] = prev
		} else {
			delete(i.devices, usageKey)
		}
		return IssueResponse{}, ErrIssuerState
	}
	return IssueResponse{V: Version, KeyID: req.KeyID, BlindSignature: blindSig}, nil
}

func writeIssueError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func issueErrorStatus(err error) int {
	switch {
	case errors.Is(err, ErrIssuanceCap):
		return http.StatusTooManyRequests
	case errors.Is(err, ErrIssuerBusy), errors.Is(err, ErrIssuerState):
		return http.StatusServiceUnavailable
	case errors.Is(err, ErrUnknownKey), errors.Is(err, ErrKeyUnavailable):
		return http.StatusForbidden
	case errors.Is(err, ErrDeviceSignature):
		return http.StatusUnauthorized
	case errors.Is(err, ErrNotAuthorized):
		return http.StatusForbidden
	case errors.Is(err, ErrRequestTime):
		return http.StatusBadRequest
	default:
		return http.StatusBadRequest
	}
}

// Handler returns the TLS-only strict JSON issuance endpoint
// (POST /v1/tokens/issue). Error responses carry fixed codes only.
func (i *Issuer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+IssueHandlerPath, func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			writeIssueError(w, http.StatusUpgradeRequired, "TLS required")
			return
		}
		media, _, err := mime.ParseMediaType(strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))))
		if err != nil || media != "application/json" {
			writeIssueError(w, http.StatusUnsupportedMediaType, "JSON required")
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, MaxIssueRequestBytes+1))
		if err != nil || len(raw) == 0 || len(raw) > MaxIssueRequestBytes {
			writeIssueError(w, http.StatusBadRequest, "invalid request")
			return
		}
		var req IssueRequest
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeIssueError(w, http.StatusBadRequest, "invalid request")
			return
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			writeIssueError(w, http.StatusBadRequest, "invalid request")
			return
		}
		resp, err := i.Issue(r.Context(), req)
		if err != nil {
			writeIssueError(w, issueErrorStatus(err), "issuance rejected")
			return
		}
		body, err := json.Marshal(resp)
		if err != nil || len(body) > MaxIssueResponseBytes {
			writeIssueError(w, http.StatusInternalServerError, "issuance response unavailable")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
	return mux
}

// IssueClientConfig configures the device-authenticated token acquisition
// client. DeviceKey is used only on the issuance link and never included in a
// token.
type IssueClientConfig struct {
	URL       string
	HTTP      *http.Client
	Keys      *KeySet
	DeviceKey ed25519.PrivateKey
	Now       func() time.Time
	Timeout   time.Duration
	Random    io.Reader
}

type IssueClient struct {
	url     *url.URL
	http    *http.Client
	keys    *KeySet
	dev     ed25519.PrivateKey
	now     func() time.Time
	timeout time.Duration
	random  io.Reader
}

func NewIssueClient(cfg IssueClientConfig) (*IssueClient, error) {
	if cfg.Keys == nil || len(cfg.DeviceKey) != ed25519.PrivateKeySize {
		return nil, ErrInvalidConfig
	}
	u, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, ErrInvalidConfig
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultIssueTimeout
	}
	if timeout < 100*time.Millisecond || timeout > MaxIssueTimeout {
		return nil, ErrInvalidConfig
	}
	httpClient := cfg.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	copied := *httpClient
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	r := cfg.Random
	if r == nil {
		r = rand.Reader
	}
	return &IssueClient{
		url: u, http: &copied, keys: cfg.Keys, dev: append(ed25519.PrivateKey(nil), cfg.DeviceKey...),
		now: now, timeout: timeout, random: r,
	}, nil
}

// Issue obtains one blind signature and returns the unblinded token plus its
// bounded wire proof. The issuer sees only the blinded message and device-key
// authentication; it never sees the token nonce/prefix/signature or any
// verifier/route destination.
func (c *IssueClient) Issue(ctx context.Context, keyID string) (Token, []byte, error) {
	if c == nil || c.keys == nil || len(c.dev) != ed25519.PrivateKeySize {
		return Token{}, nil, ErrInvalidConfig
	}
	key, ok := c.keys.Key(keyID)
	if !ok {
		return Token{}, nil, ErrUnknownKey
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nowMs := c.now().UTC().UnixMilli()
	if nowMs < key.NotBeforeMs {
		return Token{}, nil, ErrTokenNotYetValid
	}
	if nowMs >= key.ExpiresMs {
		return Token{}, nil, ErrTokenExpired
	}
	tok := Token{
		Version: Version, KeyID: key.ID, Epoch: key.Epoch,
		Denomination: key.Denomination, ExpiresMs: key.ExpiresMs,
	}
	if _, err := io.ReadFull(c.random, tok.Nonce[:]); err != nil || allZero(tok.Nonce[:]) {
		return Token{}, nil, ErrInvalidToken
	}
	blindClient, err := blindrsa.NewClient(blindrsa.SHA384PSSRandomized, key.PublicKey)
	if err != nil {
		return Token{}, nil, ErrInvalidKey
	}
	prepared, err := blindClient.Prepare(c.random, tokenMessage(tok))
	if err != nil || len(prepared) != 32+len(tokenMessage(tok)) {
		return Token{}, nil, ErrInvalidToken
	}
	copy(tok.Prefix[:], prepared[:32])
	blinded, state, err := blindClient.Blind(c.random, prepared)
	if err != nil || len(blinded) != key.PublicKey.Size() {
		return Token{}, nil, ErrInvalidToken
	}
	req := IssueRequest{
		V: Version, KeyID: key.ID, BlindedMessage: blinded,
		DeviceKey:  append([]byte(nil), c.dev.Public().(ed25519.PublicKey)...),
		IssuedAtMs: nowMs,
	}
	req.Signature = ed25519.Sign(c.dev, issueSignatureMessage(req))
	body, err := json.Marshal(req)
	if err != nil || len(body) > MaxIssueRequestBytes {
		return Token{}, nil, ErrInvalidRequest
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	hreq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.url.String(), bytes.NewReader(body))
	if err != nil {
		return Token{}, nil, ErrInvalidRequest
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(hreq)
	if err != nil {
		if reqCtx.Err() != nil {
			return Token{}, nil, reqCtx.Err()
		}
		return Token{}, nil, ErrIssuerUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		switch resp.StatusCode {
		case http.StatusTooManyRequests:
			return Token{}, nil, ErrIssuanceCap
		case http.StatusServiceUnavailable:
			return Token{}, nil, ErrIssuerBusy
		case http.StatusUnauthorized:
			return Token{}, nil, ErrDeviceSignature
		case http.StatusForbidden:
			return Token{}, nil, ErrKeyUnavailable
		case http.StatusBadRequest:
			return Token{}, nil, ErrInvalidRequest
		default:
			return Token{}, nil, ErrIssuerUnavailable
		}
	}
	media, _, err := mime.ParseMediaType(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))))
	if err != nil || media != "application/json" {
		return Token{}, nil, ErrInvalidRequest
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxIssueResponseBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > MaxIssueResponseBytes {
		return Token{}, nil, ErrInvalidRequest
	}
	var out IssueResponse
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return Token{}, nil, ErrInvalidRequest
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return Token{}, nil, ErrInvalidRequest
	}
	if out.V != Version || out.KeyID != key.ID || len(out.BlindSignature) != key.PublicKey.Size() {
		return Token{}, nil, ErrInvalidRequest
	}
	sig, err := blindClient.Finalize(state, out.BlindSignature)
	if err != nil || len(sig) != key.PublicKey.Size() {
		return Token{}, nil, ErrInvalidSignature
	}
	tok.Signature = sig
	if err := blindClient.Verify(prepared, sig); err != nil {
		return Token{}, nil, ErrInvalidSignature
	}
	proof, err := tok.Encode()
	if err != nil || len(proof) > MaxTokenBytes {
		return Token{}, nil, ErrInvalidToken
	}
	return tok, proof, nil
}
