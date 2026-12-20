// Package blindtoken implements RFC 9474 RSA blind-signature priority tokens
// with short-lived, epoch/denomination-scoped issuer keys and local bounded
// double-spend rejection. Issuance authenticates a device key to the issuer
// over a separate link; token redemption reveals only the asserted key
// metadata and unlinkable blind signature, never device or account identity.
// Tokens are optional queue priority hints with no monetary value or transfer
// API; token-free Shared mode remains fully available.
package blindtoken

import (
	"bytes"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cloudflare/circl/blindsign/blindrsa"
)

const (
	Version            = 0
	MaxKeyIDLen        = 64
	MaxTokenBytes      = 512 // fits sharedproto priority_proof bound
	MaxBlindedMessage  = 512
	MaxDevices         = 4096
	MaxIssuePerDevice  = 256
	DefaultIssueCap    = 16
	DefaultMaxSpent    = 65536
	DefaultIssueWindow = 5 * time.Minute
	MaxKeyTTL          = 30 * 24 * time.Hour
	MinRSAKeyBits      = 2048
	MaxRSAKeyBits      = 4096
	TokenDomain        = "quiltmesh/blindtoken/v0\x00"
	IssueDomain        = "quiltmesh/blindtoken/issue/v0\x00"
)

var (
	ErrInvalidToken      = errors.New("blindtoken: invalid token")
	ErrInvalidKey        = errors.New("blindtoken: invalid issuer key")
	ErrUnknownKey        = errors.New("blindtoken: unknown issuer key")
	ErrKeyUnavailable    = errors.New("blindtoken: issuer key unavailable")
	ErrTokenExpired      = errors.New("blindtoken: token expired")
	ErrTokenNotYetValid  = errors.New("blindtoken: token not yet valid")
	ErrInvalidSignature  = errors.New("blindtoken: invalid blind signature")
	ErrTokenSpent        = errors.New("blindtoken: token already spent")
	ErrSpentSetFull      = errors.New("blindtoken: verifier spent set full")
	ErrInvalidRequest    = errors.New("blindtoken: invalid issuance request")
	ErrRequestTime       = errors.New("blindtoken: issuance request time outside skew")
	ErrDeviceSignature   = errors.New("blindtoken: invalid device signature")
	ErrIssuanceCap       = errors.New("blindtoken: per-device issuance cap reached")
	ErrIssuerBusy        = errors.New("blindtoken: issuer device table full")
	ErrIssuerUnavailable = errors.New("blindtoken: issuer unavailable")
	ErrNotAuthorized     = errors.New("blindtoken: device issuance not authorized")
	ErrInvalidConfig     = errors.New("blindtoken: invalid config")
	ErrIssuerState       = errors.New("blindtoken: issuer state unavailable")
	ErrVerifierState     = errors.New("blindtoken: verifier state unavailable")
)

var keyIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// Key is one published issuer key plus its epoch, fixed denomination and
// validity window. Tokens signed by this key are accepted only for these
// exact metadata values.
type Key struct {
	ID           string
	Epoch        uint64
	Denomination uint64
	NotBeforeMs  int64
	ExpiresMs    int64
	PublicKey    *rsa.PublicKey
}

func validateKey(k Key) error {
	if !keyIDRE.MatchString(k.ID) || k.Denomination == 0 || k.Denomination > MaxTokenBytes ||
		k.NotBeforeMs <= 0 || k.ExpiresMs <= k.NotBeforeMs ||
		time.Duration(k.ExpiresMs-k.NotBeforeMs)*time.Millisecond > MaxKeyTTL {
		return ErrInvalidKey
	}
	if k.PublicKey == nil || k.PublicKey.N == nil || k.PublicKey.N.Sign() <= 0 ||
		k.PublicKey.N.BitLen() < MinRSAKeyBits || k.PublicKey.N.BitLen() > MaxRSAKeyBits ||
		k.PublicKey.E < 3 || k.PublicKey.E&1 == 0 || uint64(k.PublicKey.E) >= 1<<31 {
		return ErrInvalidKey
	}
	return nil
}

func cloneKey(k Key) Key {
	if k.PublicKey != nil {
		pk := *k.PublicKey
		k.PublicKey = &pk
	}
	return k
}

// KeySet is the verified, immutable set of trusted issuer public keys.
type KeySet struct {
	keys map[string]Key
}

func NewKeySet(keys []Key) (*KeySet, error) {
	if len(keys) == 0 || len(keys) > 64 {
		return nil, ErrInvalidKey
	}
	out := &KeySet{keys: make(map[string]Key, len(keys))}
	for _, k := range keys {
		if err := validateKey(k); err != nil {
			return nil, err
		}
		if _, dup := out.keys[k.ID]; dup {
			return nil, ErrInvalidKey
		}
		out.keys[k.ID] = cloneKey(k)
	}
	return out, nil
}

// Key returns a copy of one issuer key by id.
func (ks *KeySet) Key(id string) (Key, bool) {
	if ks == nil {
		return Key{}, false
	}
	k, ok := ks.keys[id]
	if !ok {
		return Key{}, false
	}
	return cloneKey(k), true
}

// Keys returns all keys sorted by id for metadata/config tooling.
func (ks *KeySet) Keys() []Key {
	if ks == nil {
		return nil
	}
	out := make([]Key, 0, len(ks.keys))
	for _, k := range ks.keys {
		out = append(out, cloneKey(k))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

type keyJSON struct {
	KeyID        string `json:"key_id"`
	Epoch        uint64 `json:"epoch"`
	Denomination uint64 `json:"denomination"`
	NotBeforeMs  int64  `json:"not_before_ms"`
	ExpiresMs    int64  `json:"expires_ms"`
	PublicKeyPEM string `json:"public_key_pem"`
}

type keySetJSON struct {
	Schema int       `json:"schema"`
	Keys   []keyJSON `json:"keys"`
}

func publicKeyPEM(pk *rsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pk)
	if err != nil {
		return "", ErrInvalidKey
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}

// EncodeKeySetJSON encodes issuer public keys into strict metadata JSON (for
// `-shared-priority-issuers` configuration and tests).
func EncodeKeySetJSON(keys []Key) ([]byte, error) {
	ks, err := NewKeySet(keys)
	if err != nil {
		return nil, err
	}
	rows := make([]keyJSON, 0, len(keys))
	for _, k := range ks.Keys() {
		encoded, err := publicKeyPEM(k.PublicKey)
		if err != nil {
			return nil, err
		}
		rows = append(rows, keyJSON{
			KeyID: k.ID, Epoch: k.Epoch, Denomination: k.Denomination,
			NotBeforeMs: k.NotBeforeMs, ExpiresMs: k.ExpiresMs, PublicKeyPEM: encoded,
		})
	}
	return json.MarshalIndent(keySetJSON{Schema: Version, Keys: rows}, "", "  ")
}

// DecodeKeySetJSON strict-decodes the issuer key configuration document
// (unknown fields, duplicate keys, trailing data and oversize input fail
// closed).
func DecodeKeySetJSON(raw []byte) (*KeySet, error) {
	if len(raw) == 0 || len(raw) > 1<<20 {
		return nil, ErrInvalidKey
	}
	var doc keySetJSON
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, ErrInvalidKey
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, ErrInvalidKey
	}
	if doc.Schema != Version || len(doc.Keys) == 0 || len(doc.Keys) > 64 {
		return nil, ErrInvalidKey
	}
	keys := make([]Key, 0, len(doc.Keys))
	for _, row := range doc.Keys {
		block, _ := pem.Decode([]byte(row.PublicKeyPEM))
		if block == nil || block.Type != "PUBLIC KEY" {
			return nil, ErrInvalidKey
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, ErrInvalidKey
		}
		pk, ok := parsed.(*rsa.PublicKey)
		if !ok {
			return nil, ErrInvalidKey
		}
		keys = append(keys, Key{
			ID: row.KeyID, Epoch: row.Epoch, Denomination: row.Denomination,
			NotBeforeMs: row.NotBeforeMs, ExpiresMs: row.ExpiresMs, PublicKey: pk,
		})
	}
	return NewKeySet(keys)
}

// LoadKeySetFile loads a bounded strict issuer public-key JSON file.
func LoadKeySetFile(path string) (*KeySet, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidKey
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 1<<20 {
		return nil, ErrInvalidKey
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, ErrInvalidKey
	}
	return DecodeKeySetJSON(raw)
}

// Token is one unblinded priority token. Prefix is the randomized-message
// prefix produced by RFC 9474 RSABSSA-SHA384-PSS-Randomized; Signature is the
// unblinded RSA blind signature over Prefix || token message.
type Token struct {
	Version      int
	KeyID        string
	Epoch        uint64
	Denomination uint64
	ExpiresMs    int64
	Prefix       [32]byte
	Nonce        [32]byte
	Signature    []byte
}

func appendU64(b []byte, v uint64) []byte {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], v)
	return append(b, raw[:]...)
}

func tokenMessage(t Token) []byte {
	b := make([]byte, 0, len(TokenDomain)+2+len(t.KeyID)+24+32)
	b = append(b, TokenDomain...)
	b = append(b, byte(Version), byte(len(t.KeyID)))
	b = append(b, t.KeyID...)
	b = appendU64(b, t.Epoch)
	b = appendU64(b, t.Denomination)
	b = appendU64(b, uint64(t.ExpiresMs))
	b = append(b, t.Nonce[:]...)
	return b
}

func tokenPreparedMessage(t Token) []byte {
	msg := tokenMessage(t)
	out := make([]byte, 0, len(t.Prefix)+len(msg))
	out = append(out, t.Prefix[:]...)
	return append(out, msg...)
}

// Encode serializes one token as its bounded canonical wire proof (<=512
// bytes, ready for queue_join priority_proof).
func (t Token) Encode() ([]byte, error) {
	if t.Version != Version || !keyIDRE.MatchString(t.KeyID) || len(t.KeyID) > MaxKeyIDLen ||
		t.Denomination == 0 || t.ExpiresMs <= 0 || len(t.Signature) == 0 || len(t.Signature) > MaxBlindedMessage {
		return nil, ErrInvalidToken
	}
	total := 2 + len(t.KeyID) + 24 + 32 + 32 + len(t.Signature)
	if total > MaxTokenBytes {
		return nil, ErrInvalidToken
	}
	out := make([]byte, 0, total)
	out = append(out, byte(t.Version), byte(len(t.KeyID)))
	out = append(out, t.KeyID...)
	out = appendU64(out, t.Epoch)
	out = appendU64(out, t.Denomination)
	out = appendU64(out, uint64(t.ExpiresMs))
	out = append(out, t.Prefix[:]...)
	out = append(out, t.Nonce[:]...)
	out = append(out, t.Signature...)
	return out, nil
}

func parseToken(raw []byte, ks *KeySet) (Token, Key, error) {
	if ks == nil || len(raw) < 2+1+24+64 || len(raw) > MaxTokenBytes {
		return Token{}, Key{}, ErrInvalidToken
	}
	if raw[0] != Version {
		return Token{}, Key{}, ErrInvalidToken
	}
	idLen := int(raw[1])
	if idLen < 1 || idLen > MaxKeyIDLen || len(raw) < 1+idLen+24+64 {
		return Token{}, Key{}, ErrInvalidToken
	}
	keyID := string(raw[2 : 2+idLen])
	key, ok := ks.Key(keyID)
	if !ok {
		return Token{}, Key{}, ErrUnknownKey
	}
	off := 2 + idLen
	if len(raw) < off+24+32+32+key.PublicKey.Size() {
		return Token{}, Key{}, ErrInvalidToken
	}
	if len(raw) != off+24+32+32+key.PublicKey.Size() {
		return Token{}, Key{}, ErrInvalidToken
	}
	epoch := binary.BigEndian.Uint64(raw[off : off+8])
	off += 8
	denom := binary.BigEndian.Uint64(raw[off : off+8])
	off += 8
	expiresRaw := binary.BigEndian.Uint64(raw[off : off+8])
	off += 8
	if expiresRaw == 0 || expiresRaw > uint64(^uint64(0)>>1) {
		return Token{}, Key{}, ErrInvalidToken
	}
	expires := int64(expiresRaw)
	if epoch != key.Epoch || denom != key.Denomination || expires != key.ExpiresMs {
		return Token{}, Key{}, ErrInvalidToken
	}
	var tok Token
	tok.Version = Version
	tok.KeyID = keyID
	tok.Epoch = epoch
	tok.Denomination = denom
	tok.ExpiresMs = expires
	copy(tok.Prefix[:], raw[off:off+32])
	off += 32
	copy(tok.Nonce[:], raw[off:off+32])
	off += 32
	tok.Signature = append([]byte(nil), raw[off:]...)
	return tok, key, nil
}

// VerifierConfig configures one donor/route-side token verifier. Keys is the
// pinned set of trusted issuer public keys; MaxSpent bounds the local spent
// set; Now defaults to time.Now.
type VerifierConfig struct {
	Keys     *KeySet
	MaxSpent int
	// StatePath optionally persists only spent token digests/expiry metadata
	// in a strict private 0600 JSON file across restarts.
	StatePath string
	Now       func() time.Time
}

// Verifier validates unblinded token proofs and rejects local double spends
// until the token/key expiry. It stores only token digests (in bounded memory,
// optionally persisted as metadata-only 0600 JSON via StatePath) and never
// logs token bytes or a stable spender identity.
type Verifier struct {
	keys      *KeySet
	now       func() time.Time
	maxSpent  int
	statePath string
	mu        sync.Mutex
	spent     map[[32]byte]int64
	nextPrune int64
}

func NewVerifier(cfg VerifierConfig) (*Verifier, error) {
	if cfg.Keys == nil {
		return nil, ErrInvalidConfig
	}
	maxSpent := cfg.MaxSpent
	if maxSpent == 0 {
		maxSpent = DefaultMaxSpent
	}
	if maxSpent < 1 || maxSpent > 1<<20 {
		return nil, ErrInvalidConfig
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	v := &Verifier{
		keys: cfg.Keys, now: now, maxSpent: maxSpent,
		spent: make(map[[32]byte]int64),
	}
	if cfg.StatePath != "" {
		if err := ensureStateDir(cfg.StatePath); err != nil {
			return nil, ErrVerifierState
		}
		v.statePath = cfg.StatePath
		if err := v.loadStateLocked(); err != nil {
			return nil, err
		}
	}
	return v, nil
}

type verifierSpentState struct {
	Digest    string `json:"digest"`
	ExpiresMs int64  `json:"expires_ms"`
}

type verifierStateFile struct {
	V     int                  `json:"v"`
	Spent []verifierSpentState `json:"spent"`
}

func (v *Verifier) loadStateLocked() error {
	raw, exists, err := readPrivateState(v.statePath)
	if err != nil || !exists {
		if err != nil {
			return ErrVerifierState
		}
		return nil
	}
	var f verifierStateFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return ErrVerifierState
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ErrVerifierState
	}
	if f.V != stateVersion || len(f.Spent) > 1<<20 {
		return ErrVerifierState
	}
	nowMs := v.now().UTC().UnixMilli()
	loaded := make(map[[32]byte]int64, len(f.Spent))
	for _, row := range f.Spent {
		digest, derr := decodeStateDigest(row.Digest)
		if derr != nil || row.ExpiresMs <= 0 {
			return ErrVerifierState
		}
		if _, dup := loaded[digest]; dup {
			return ErrVerifierState
		}
		if row.ExpiresMs <= nowMs {
			continue
		}
		loaded[digest] = row.ExpiresMs
	}
	if len(loaded) > v.maxSpent {
		return ErrVerifierState
	}
	v.spent = loaded
	v.nextPrune = nowMs + 60_000
	return nil
}

func (v *Verifier) saveStateLocked() error {
	if v.statePath == "" {
		return nil
	}
	rows := make([]verifierSpentState, 0, len(v.spent))
	for digest, exp := range v.spent {
		rows = append(rows, verifierSpentState{Digest: encodeStateDigest(digest), ExpiresMs: exp})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Digest < rows[j].Digest })
	return writePrivateState(v.statePath, verifierStateFile{V: stateVersion, Spent: rows})
}

func (v *Verifier) pruneLocked(nowMs int64) {
	if nowMs < v.nextPrune && len(v.spent) < v.maxSpent {
		return
	}
	for id, exp := range v.spent {
		if exp <= nowMs {
			delete(v.spent, id)
		}
	}
	v.nextPrune = nowMs + 60_000
}

// Redeem verifies one token proof and records it as spent on success. It
// returns metadata-only token fields and the token denomination as the queue
// priority rank.
func (v *Verifier) Redeem(proof []byte) (Token, uint64, error) {
	if v == nil || v.keys == nil {
		return Token{}, 0, ErrInvalidConfig
	}
	if len(proof) == 0 || len(proof) > MaxTokenBytes {
		return Token{}, 0, ErrInvalidToken
	}
	tok, key, err := parseToken(proof, v.keys)
	if err != nil {
		return Token{}, 0, err
	}
	nowMs := v.now().UTC().UnixMilli()
	if nowMs < key.NotBeforeMs {
		return Token{}, 0, ErrTokenNotYetValid
	}
	if nowMs >= key.ExpiresMs || nowMs >= tok.ExpiresMs {
		return Token{}, 0, ErrTokenExpired
	}
	verifier, err := blindrsa.NewVerifier(blindrsa.SHA384PSSRandomized, key.PublicKey)
	if err != nil {
		return Token{}, 0, ErrInvalidKey
	}
	prepared := tokenPreparedMessage(tok)
	if err := verifier.Verify(prepared, tok.Signature); err != nil {
		return Token{}, 0, ErrInvalidSignature
	}
	id := sha256.Sum256(proof)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pruneLocked(nowMs)
	if _, used := v.spent[id]; used {
		return Token{}, 0, ErrTokenSpent
	}
	if len(v.spent) >= v.maxSpent {
		return Token{}, 0, ErrSpentSetFull
	}
	v.spent[id] = key.ExpiresMs
	if err := v.saveStateLocked(); err != nil {
		delete(v.spent, id)
		return Token{}, 0, ErrVerifierState
	}
	return tok, tok.Denomination, nil
}

// VerifyProof implements the queue priority-verifier shape: it returns the
// token denomination rank for a valid first-seen token, or ok=false for any
// malformed/expired/spent/unknown token.
func (v *Verifier) VerifyProof(proof []byte) (uint64, bool) {
	tok, rank, err := v.Redeem(proof)
	if err != nil || tok.Denomination != rank || rank == 0 {
		return 0, false
	}
	return rank, true
}

// SpentCount returns the number of locally recorded token digests (metadata
// only).
func (v *Verifier) SpentCount() int {
	if v == nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pruneLocked(v.now().UTC().UnixMilli())
	return len(v.spent)
}
