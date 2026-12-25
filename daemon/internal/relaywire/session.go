// Package relaywire implements the Phase 3 relay-only Shared inference
// session/framing primitives from 08 §5 and 13: fresh per-conversation X25519
// keys, an authenticated introduce handshake, HKDF-SHA256 directional keys,
// AES-256-GCM frames with sequence anti-replay, wire-size bucket padding and
// fail-closed relay-only path enforcement (direct inference paths are refused).
// Actual relay deployment/packet-capture evidence and the Shared executor
// remain pending.
package relaywire

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net/url"
	"regexp"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/privacy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
)

const (
	Version           = 0
	ProtocolLabel     = "quiltmesh/shared-session/v0"
	MaxControlPayload = 64<<10 - 4
	MaxDataPayload    = 1<<20 - 4
	MaxFrameBytes     = 1<<20 + 128
	MaxSessionTTL     = 24 * time.Hour
	DefaultSessionTTL = 15 * time.Minute
	MaxClockSkew      = 5 * time.Minute
	MaxRelayTicketLen = 1024
	maxIntroduceBytes = 4 << 10
	frameHeaderSize   = 10 // version(1) + kind(1) + seq(8)
	frameNonceSize    = 12
	frameTagSize      = 16
)

type Role string

const (
	RoleRequester Role = "requester"
	RoleDonor     Role = "donor"
)

type FrameKind byte

const (
	FrameControl FrameKind = 0
	FrameData    FrameKind = 1
)

var (
	ErrInvalidConfig    = errors.New("relaywire: invalid session config")
	ErrInvalidIntroduce = errors.New("relaywire: invalid introduce message")
	ErrRelayRequired    = errors.New("relaywire: relay-only path required")
	ErrDirectForbidden  = errors.New("relaywire: direct inference path forbidden")
	ErrSessionExpired   = errors.New("relaywire: session expired")
	ErrSessionClosed    = errors.New("relaywire: session closed")
	ErrSequence         = errors.New("relaywire: frame sequence violation")
	ErrMalformedFrame   = errors.New("relaywire: malformed frame")
	ErrDecrypt          = errors.New("relaywire: frame authentication failed")
	ErrFrameTooLarge    = errors.New("relaywire: frame too large")
)

var (
	sessionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
)

func safeTicket(s string) bool {
	if len(s) == 0 || len(s) > MaxRelayTicketLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// Path is the selected transport path. Inference traffic requires a relay URL
// and matching per-session relay ticket; Direct=true is always refused.
type Path struct {
	RelayURL    string
	RelayTicket string
	Direct      bool
}

// RequireRelayOnly validates that path is an encrypted relay path and never a
// direct path. It returns ErrDirectForbidden for any direct selection even if
// a relay URL is also present.
func RequireRelayOnly(path Path) error {
	if path.Direct {
		return ErrDirectForbidden
	}
	if path.RelayURL == "" || !safeTicket(path.RelayTicket) {
		return ErrRelayRequired
	}
	u, err := url.Parse(path.RelayURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "wss") || u.Host == "" || u.User != nil {
		return ErrRelayRequired
	}
	return nil
}

// KeyPair is one fresh conversation X25519 key pair.
type KeyPair struct {
	priv *ecdh.PrivateKey
	pub  []byte
}

// GenerateKey creates a fresh ephemeral conversation key pair.
func GenerateKey() (*KeyPair, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &KeyPair{priv: priv, pub: append([]byte(nil), priv.PublicKey().Bytes()...)}, nil
}

// NewRandomKey creates a fresh key pair from a custom random reader.
func NewRandomKey(r io.Reader) (*KeyPair, error) {
	if r == nil {
		r = rand.Reader
	}
	priv, err := ecdh.X25519().GenerateKey(r)
	if err != nil {
		return nil, err
	}
	return &KeyPair{priv: priv, pub: append([]byte(nil), priv.PublicKey().Bytes()...)}, nil
}

// PublicKey returns a copy of the X25519 public key bytes.
func (k *KeyPair) PublicKey() []byte {
	if k == nil {
		return nil
	}
	return append([]byte(nil), k.pub...)
}

// Introduce is the authenticated pre-session handshake metadata. It carries
// no prompt/answer content and is encoded as deterministic CBOR.
type Introduce struct {
	Version     int
	SessionID   string
	RelayTicket string
	PublicKey   []byte
	Nonce       [32]byte
	IssuedMs    uint64
	// Signature is the sender's node key over everything above. Donors sign,
	// so that nobody else on the path can answer in their place; requesters
	// stay anonymous and do not.
	Signature []byte
}

// Validate checks introduce bounds without echoing values.
func (i *Introduce) Validate() error {
	if i == nil || i.Version != Version {
		return ErrInvalidIntroduce
	}
	if !sessionRE.MatchString(i.SessionID) || !safeTicket(i.RelayTicket) {
		return ErrInvalidIntroduce
	}
	if len(i.PublicKey) != 32 {
		return ErrInvalidIntroduce
	}
	if allZero(i.Nonce[:]) || i.IssuedMs == 0 || (len(i.Signature) != 0 && len(i.Signature) != ed25519.SignatureSize) {
		return ErrInvalidIntroduce
	}
	return nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// NewIntroduce builds a fresh introduce with random nonce/IssuedAt.
func NewIntroduce(sessionID, relayTicket string, kp *KeyPair, now time.Time) (*Introduce, error) {
	if kp == nil || kp.priv == nil || len(kp.pub) != 32 {
		return nil, ErrInvalidConfig
	}
	if now.IsZero() {
		now = time.Now()
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	in := &Introduce{
		Version: Version, SessionID: sessionID, RelayTicket: relayTicket,
		PublicKey: kp.PublicKey(), Nonce: nonce, IssuedMs: uint64(now.UTC().UnixMilli()),
	}
	if err := in.Validate(); err != nil {
		return nil, err
	}
	return in, nil
}

// EncodeIntroduce encodes the introduce as canonical deterministic CBOR.
func EncodeIntroduce(in *Introduce) ([]byte, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	fields := map[string]any{
		"v": uint64(in.Version), "session_id": in.SessionID, "relay_ticket": in.RelayTicket,
		"public_key": in.PublicKey, "nonce": append([]byte(nil), in.Nonce[:]...), "issued_ms": in.IssuedMs,
	}
	if len(in.Signature) > 0 {
		fields["signature"] = in.Signature
	}
	raw, err := cbor.Encode(fields)
	if err != nil {
		return nil, ErrInvalidIntroduce
	}
	if len(raw) > maxIntroduceBytes {
		return nil, ErrInvalidIntroduce
	}
	return raw, nil
}

// DecodeIntroduce strict-decodes a canonical CBOR introduce.
func DecodeIntroduce(raw []byte) (*Introduce, error) {
	if len(raw) == 0 || len(raw) > maxIntroduceBytes {
		return nil, ErrInvalidIntroduce
	}
	m, err := cbor.DecodeMap(raw)
	if err != nil {
		return nil, ErrInvalidIntroduce
	}
	allowed := map[string]bool{"v": true, "session_id": true, "relay_ticket": true, "public_key": true, "nonce": true, "issued_ms": true}
	sig, signed := m["signature"].([]byte)
	if signed {
		allowed["signature"] = true
	}
	if len(m) != len(allowed) {
		return nil, ErrInvalidIntroduce
	}
	for k := range m {
		if !allowed[k] {
			return nil, ErrInvalidIntroduce
		}
	}
	v, ok := m["v"].(uint64)
	if !ok || v != Version {
		return nil, ErrInvalidIntroduce
	}
	sid, ok1 := m["session_id"].(string)
	ticket, ok2 := m["relay_ticket"].(string)
	pub, ok3 := m["public_key"].([]byte)
	nonce, ok4 := m["nonce"].([]byte)
	issued, ok5 := m["issued_ms"].(uint64)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || len(nonce) != 32 {
		return nil, ErrInvalidIntroduce
	}
	in := &Introduce{Version: Version, SessionID: sid, RelayTicket: ticket, PublicKey: pub, IssuedMs: issued, Signature: sig}
	copy(in.Nonce[:], nonce)
	if err := in.Validate(); err != nil || (signed && len(sig) == 0) {
		return nil, ErrInvalidIntroduce
	}
	return in, nil
}

const introduceContext = "quiltmesh-donor-introduce-v1\x00"

func (i *Introduce) signingBytes() ([]byte, error) {
	if i == nil {
		return nil, ErrInvalidIntroduce
	}
	unsigned := *i
	unsigned.Signature = nil
	raw, err := EncodeIntroduce(&unsigned)
	if err != nil {
		return nil, err
	}
	return append([]byte(introduceContext), raw...), nil
}

// Sign signs the introduce with a donor's node key.
func (i *Introduce) Sign(key ed25519.PrivateKey) error {
	msg, err := i.signingBytes()
	if err != nil || len(key) != ed25519.PrivateKeySize {
		return ErrInvalidIntroduce
	}
	i.Signature = ed25519.Sign(key, msg)
	return nil
}

// SignedBy reports whether the node named nodeID signed the introduce.
func (i *Introduce) SignedBy(nodeID string) bool {
	msg, err := i.signingBytes()
	if err != nil || len(i.Signature) != ed25519.SignatureSize {
		return false
	}
	pub, err := identity.ParseNodeID(nodeID)
	return err == nil && ed25519.Verify(pub, msg, i.Signature)
}

// EstablishConfig binds both sides' introduce messages and a relay-only path.
type EstablishConfig struct {
	Role          Role
	OwnKey        *KeyPair
	OwnIntroduce  *Introduce
	PeerIntroduce *Introduce
	Path          Path
	Now           func() time.Time
	TTL           time.Duration
}

// Session is an established encrypted conversation channel.
type Session struct {
	mu        sync.Mutex
	role      Role
	sessionID string
	sendAEAD  cipher.AEAD
	recvAEAD  cipher.AEAD
	sendKey   []byte
	recvKey   []byte
	sendSeq   uint64
	recvSeq   uint64
	expires   time.Time
	now       func() time.Time
	closed    bool
}

func hkdfSHA256(secret, salt []byte, info string) []byte {
	extract := hmac.New(sha256.New, salt)
	_, _ = extract.Write(secret)
	prk := extract.Sum(nil)
	expand := hmac.New(sha256.New, prk)
	_, _ = expand.Write([]byte(info))
	expand.Write([]byte{1})
	return expand.Sum(nil)[:32]
}

func orderedPair(a, b []byte) ([]byte, []byte) {
	if bytes.Compare(a, b) <= 0 {
		return a, b
	}
	return b, a
}

func bindingInfo(sessionID, ticket string, pubA, pubB []byte) string {
	var b bytes.Buffer
	writePart := func(p []byte) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(p)))
		b.Write(l[:])
		b.Write(p)
	}
	writePart([]byte(ProtocolLabel))
	writePart([]byte(sessionID))
	writePart([]byte(ticket))
	writePart(pubA)
	writePart(pubB)
	return b.String()
}

// Establish authenticates the introduce handshake, enforces relay-only transport
// and derives directional AES-256-GCM keys bound to both keys, nonces, session
// and relay ticket.
func Establish(cfg EstablishConfig) (*Session, error) {
	if cfg.Role != RoleRequester && cfg.Role != RoleDonor {
		return nil, ErrInvalidConfig
	}
	if cfg.OwnKey == nil || cfg.OwnKey.priv == nil || cfg.OwnIntroduce == nil || cfg.PeerIntroduce == nil {
		return nil, ErrInvalidConfig
	}
	if err := RequireRelayOnly(cfg.Path); err != nil {
		return nil, err
	}
	if err := cfg.OwnIntroduce.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.PeerIntroduce.Validate(); err != nil {
		return nil, err
	}
	if cfg.OwnIntroduce.SessionID != cfg.PeerIntroduce.SessionID ||
		cfg.OwnIntroduce.RelayTicket != cfg.PeerIntroduce.RelayTicket ||
		cfg.Path.RelayTicket != cfg.OwnIntroduce.RelayTicket ||
		!bytes.Equal(cfg.OwnIntroduce.PublicKey, cfg.OwnKey.pub) {
		return nil, ErrInvalidConfig
	}
	// Reject mixed/old/stale handshakes.
	clock := cfg.Now
	if clock == nil {
		clock = time.Now
	}
	now := clock().UTC()
	for _, in := range []*Introduce{cfg.OwnIntroduce, cfg.PeerIntroduce} {
		t := time.UnixMilli(int64(in.IssuedMs)).UTC()
		if t.After(now.Add(MaxClockSkew)) || now.Sub(t) > MaxClockSkew {
			return nil, ErrInvalidIntroduce
		}
	}
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	if ttl > MaxSessionTTL {
		return nil, ErrInvalidConfig
	}
	peerPub, err := ecdh.X25519().NewPublicKey(cfg.PeerIntroduce.PublicKey)
	if err != nil {
		return nil, ErrInvalidIntroduce
	}
	shared, err := cfg.OwnKey.priv.ECDH(peerPub)
	if err != nil {
		return nil, ErrInvalidIntroduce
	}
	pubA, pubB := orderedPair(cfg.OwnIntroduce.PublicKey, cfg.PeerIntroduce.PublicKey)
	nonceA, nonceB := orderedPair(cfg.OwnIntroduce.Nonce[:], cfg.PeerIntroduce.Nonce[:])
	salt := append(append([]byte(nil), nonceA...), nonceB...)
	infoBase := bindingInfo(cfg.OwnIntroduce.SessionID, cfg.OwnIntroduce.RelayTicket, pubA, pubB)
	keyReqToDonor := hkdfSHA256(shared, salt, infoBase+"\x00requester->donor")
	keyDonorToReq := hkdfSHA256(shared, salt, infoBase+"\x00donor->requester")
	makeAEAD := func(key []byte) (cipher.AEAD, error) {
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		return cipher.NewGCM(block)
	}
	reqAEAD, err := makeAEAD(keyReqToDonor)
	if err != nil {
		return nil, ErrInvalidConfig
	}
	donAEAD, err := makeAEAD(keyDonorToReq)
	if err != nil {
		return nil, ErrInvalidConfig
	}
	// Keep copies only for best-effort zeroization on Close; wipe the
	// temporary shared secret and unsaved derived keys now.
	defer privacy.Zero(shared)
	s := &Session{
		role: cfg.Role, sessionID: cfg.OwnIntroduce.SessionID,
		expires: now.Add(ttl), now: clock,
	}
	if cfg.Role == RoleRequester {
		s.sendAEAD, s.recvAEAD = reqAEAD, donAEAD
		s.sendKey, s.recvKey = append([]byte(nil), keyReqToDonor...), append([]byte(nil), keyDonorToReq...)
	} else {
		s.sendAEAD, s.recvAEAD = donAEAD, reqAEAD
		s.sendKey, s.recvKey = append([]byte(nil), keyDonorToReq...), append([]byte(nil), keyReqToDonor...)
	}
	privacy.Zero(keyReqToDonor)
	privacy.Zero(keyDonorToReq)
	return s, nil
}

// SessionID returns the conversation/session identifier metadata.
func (s *Session) SessionID() string {
	if s == nil {
		return ""
	}
	return s.sessionID
}

// ExpiresAt returns the session expiry.
func (s *Session) ExpiresAt() time.Time {
	if s == nil {
		return time.Time{}
	}
	return s.expires
}

// Close wipes session keys and marks the channel unusable.
func (s *Session) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.sendAEAD = nil
	s.recvAEAD = nil
	privacy.Zero(s.sendKey)
	privacy.Zero(s.recvKey)
	s.sendKey = nil
	s.recvKey = nil
}

func (s *Session) checkLocked(now time.Time) error {
	if s.closed || s.sendAEAD == nil || s.recvAEAD == nil {
		return ErrSessionClosed
	}
	if !s.expires.IsZero() && !now.Before(s.expires) {
		return ErrSessionExpired
	}
	return nil
}

func frameNonce(seq uint64) []byte {
	nonce := make([]byte, frameNonceSize)
	binary.BigEndian.PutUint64(nonce[4:], seq)
	return nonce
}

func frameHeader(kind FrameKind, seq uint64) []byte {
	h := make([]byte, frameHeaderSize)
	h[0] = 1 // wire framing version
	h[1] = byte(kind)
	binary.BigEndian.PutUint64(h[2:], seq)
	return h
}

// FrameSeq reads the sequence number from a sealed frame's header without
// authenticating it, so a link with several frames in flight can put them in
// order before Open. It reports false for a frame too short to be one.
func FrameSeq(frame []byte) (uint64, bool) {
	if len(frame) < frameHeaderSize+frameTagSize {
		return 0, false
	}
	return binary.BigEndian.Uint64(frame[2:10]), true
}

// Seal pads, encrypts and authenticates one frame. Ciphertext length reveals
// only the padded bucket, not exact plaintext size.
func (s *Session) Seal(kind FrameKind, plaintext []byte) ([]byte, error) {
	return s.seal(kind, plaintext, 0)
}

func (s *Session) seal(kind FrameKind, plaintext []byte, minPlaintext int) ([]byte, error) {
	if s == nil {
		return nil, ErrInvalidConfig
	}
	if kind != FrameControl && kind != FrameData {
		return nil, ErrMalformedFrame
	}
	limit := MaxControlPayload
	if kind == FrameData {
		limit = MaxDataPayload
	}
	if len(plaintext) > limit || minPlaintext > limit {
		return nil, ErrFrameTooLarge
	}
	size := len(plaintext)
	if minPlaintext > size {
		size = minPlaintext
	}
	paddedLen, err := sharedflow.PadWireBytes(uint64(4 + size))
	if err != nil || int(paddedLen) > limit+4+3 {
		return nil, ErrFrameTooLarge
	}
	if kind == FrameControl && paddedLen > 64<<10 {
		return nil, ErrFrameTooLarge
	}
	if kind == FrameData && paddedLen > 1<<20 {
		return nil, ErrFrameTooLarge
	}
	body := make([]byte, paddedLen)
	binary.BigEndian.PutUint32(body[:4], uint32(len(plaintext)))
	copy(body[4:], plaintext)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(s.now().UTC()); err != nil {
		return nil, err
	}
	seq := s.sendSeq
	header := frameHeader(kind, seq)
	sealed := s.sendAEAD.Seal(nil, frameNonce(seq), body, header)
	frame := make([]byte, 0, len(header)+len(sealed))
	frame = append(frame, header...)
	frame = append(frame, sealed...)
	s.sendSeq++
	return frame, nil
}

// SealPadded is Seal with a floor: the frame is padded to the bucket of
// at least minPlaintext bytes of plaintext.
func (s *Session) SealPadded(kind FrameKind, plaintext []byte, minPlaintext int) ([]byte, error) {
	return s.seal(kind, plaintext, minPlaintext)
}

// Open authenticates/decrypts one frame, rejects reorder/replay and strips
// padding. Sequence numbers must match the next expected value exactly.
func (s *Session) Open(frame []byte) (FrameKind, []byte, error) {
	if s == nil {
		return 0, nil, ErrInvalidConfig
	}
	if len(frame) < frameHeaderSize+frameTagSize || len(frame) > MaxFrameBytes {
		return 0, nil, ErrMalformedFrame
	}
	if frame[0] != 1 {
		return 0, nil, ErrMalformedFrame
	}
	kind := FrameKind(frame[1])
	if kind != FrameControl && kind != FrameData {
		return 0, nil, ErrMalformedFrame
	}
	seq := binary.BigEndian.Uint64(frame[2:10])
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(s.now().UTC()); err != nil {
		return 0, nil, err
	}
	if seq != s.recvSeq {
		return 0, nil, ErrSequence
	}
	limit := MaxControlPayload + 4
	maxBucket := uint64(64 << 10)
	if kind == FrameData {
		limit = MaxDataPayload + 4
		maxBucket = 1 << 20
	}
	if len(frame)-frameHeaderSize-frameTagSize < 4 || uint64(len(frame)-frameHeaderSize-frameTagSize) > maxBucket {
		return 0, nil, ErrFrameTooLarge
	}
	plain, err := s.recvAEAD.Open(nil, frameNonce(seq), frame[10:], frame[:10])
	if err != nil {
		return 0, nil, ErrDecrypt
	}
	if len(plain) < 4 {
		return 0, nil, ErrMalformedFrame
	}
	n := int(binary.BigEndian.Uint32(plain[:4]))
	if n < 0 || n > limit || n > len(plain)-4 {
		return 0, nil, ErrMalformedFrame
	}
	for _, b := range plain[4+n:] {
		if b != 0 {
			return 0, nil, ErrMalformedFrame
		}
	}
	out := append([]byte(nil), plain[4:4+n]...)
	s.recvSeq++
	return kind, out, nil
}
