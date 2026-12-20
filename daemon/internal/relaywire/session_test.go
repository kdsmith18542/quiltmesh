package relaywire

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
)

const testTicket = "relay-ticket-0123456789abcdef"

func establishPair(t *testing.T, now func() time.Time, ttl time.Duration) (*Session, *Session, *KeyPair, *KeyPair) {
	t.Helper()
	rk, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	dk, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	ri, err := NewIntroduce("session-0123456789abcd", testTicket, rk, now())
	if err != nil {
		t.Fatal(err)
	}
	di, err := NewIntroduce("session-0123456789abcd", testTicket, dk, now())
	if err != nil {
		t.Fatal(err)
	}
	// Introduce round-trips canonical CBOR.
	raw, err := EncodeIntroduce(ri)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := DecodeIntroduce(raw)
	if err != nil || dec.SessionID != ri.SessionID || dec.RelayTicket != testTicket || !bytes.Equal(dec.PublicKey, rk.PublicKey()) {
		t.Fatalf("introduce roundtrip = %+v err=%v", dec, err)
	}
	path := Path{RelayURL: "https://relay.example:443", RelayTicket: testTicket}
	rs, err := Establish(EstablishConfig{Role: RoleRequester, OwnKey: rk, OwnIntroduce: ri, PeerIntroduce: di, Path: path, Now: now, TTL: ttl})
	if err != nil {
		t.Fatal(err)
	}
	ds, err := Establish(EstablishConfig{Role: RoleDonor, OwnKey: dk, OwnIntroduce: di, PeerIntroduce: ri, Path: path, Now: now, TTL: ttl})
	if err != nil {
		t.Fatal(err)
	}
	return rs, ds, rk, dk
}

func TestP4P5RelayWireHandshakeFramesPaddingAndReplay(t *testing.T) {
	nowTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return nowTime }
	rs, ds, rk, dk := establishPair(t, now, time.Hour)
	if rk.PublicKey()[0] == dk.PublicKey()[0] && bytes.Equal(rk.PublicKey(), dk.PublicKey()) {
		t.Fatal("fresh ephemeral keys were identical")
	}
	if rs.SessionID() != "session-0123456789abcd" || rs.ExpiresAt() != nowTime.Add(time.Hour) {
		t.Fatalf("session metadata = %q %v", rs.SessionID(), rs.ExpiresAt())
	}
	const canary = "QM-RELAYWIRE-PROMPT-CANARY-1f9a"
	frame, err := rs.Seal(FrameData, []byte(canary))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(frame, []byte("QM-RELAYWIRE")) {
		t.Fatal("wire frame leaked plaintext canary")
	}
	kind, plain, err := ds.Open(frame)
	if err != nil || kind != FrameData || string(plain) != canary {
		t.Fatalf("open = kind=%v plain=%q err=%v", kind, plain, err)
	}
	// Same-bucket plaintext sizes produce identical wire lengths.
	f1, err := rs.Seal(FrameControl, []byte("a"))
	if err != nil {
		t.Fatal(err)
	}
	f2, err := rs.Seal(FrameControl, []byte("bbbb"))
	if err != nil {
		t.Fatal(err)
	}
	if len(f1) != len(f2) {
		t.Fatalf("same bucket lengths differ: %d vs %d", len(f1), len(f2))
	}
	// Wrong-direction open fails authentication/sequence and does not echo content.
	if _, _, err := rs.Open(f1); !errors.Is(err, ErrSequence) {
		t.Fatalf("self-open sequence error = %v", err)
	}
	if _, _, err := ds.Open(f1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ds.Open(f1); !errors.Is(err, ErrSequence) {
		t.Fatalf("replay error = %v", err)
	}
	if _, _, err := ds.Open(f2); err != nil {
		t.Fatal(err)
	}
	// Tampered ciphertext/header fails authentication (fresh pair so seq matches).
	rsT, dsT, _, _ := establishPair(t, now, time.Hour)
	tamperBase, err := rsT.Seal(FrameData, []byte("tamper-me"))
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), tamperBase...)
	tampered[len(tampered)-1] ^= 0xff
	if _, _, err := dsT.Open(tampered); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("tampered open error = %v", err)
	}
	rsH, dsH, _, _ := establishPair(t, now, time.Hour)
	headerBase, err := rsH.Seal(FrameControl, []byte("tamper-header"))
	if err != nil {
		t.Fatal(err)
	}
	headerTampered := append([]byte(nil), headerBase...)
	headerTampered[1] = byte(FrameData) // changes AAD/kind
	if _, _, err := dsH.Open(headerTampered); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("header tamper error = %v", err)
	}
	// Out-of-order frame rejected; expected next frame still accepted.
	next, err := rs.Seal(FrameControl, []byte("next"))
	if err != nil {
		t.Fatal(err)
	}
	after, err := rs.Seal(FrameControl, []byte("after"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ds.Open(after); !errors.Is(err, ErrSequence) {
		t.Fatalf("out-of-order error = %v", err)
	}
	if _, _, err := ds.Open(next); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ds.Open(after); err != nil {
		t.Fatal(err)
	}
	// Oversize rejected; expiry/close fail closed.
	if _, err := rs.Seal(FrameData, make([]byte, MaxDataPayload+1)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize error = %v", err)
	}
	nowTime = nowTime.Add(time.Hour)
	if _, err := rs.Seal(FrameControl, []byte("late")); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("expired seal error = %v", err)
	}
	if _, _, err := ds.Open(frame); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("expired open error = %v", err)
	}
	rs.Close()
	if _, err := rs.Seal(FrameControl, []byte("closed")); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("closed error = %v", err)
	}
	// Keys are best-effort zeroed on close.
	rs2, _, _, _ := establishPair(t, func() time.Time { return nowTime.Add(-time.Hour) }, time.Hour)
	keyBuf := rs2.sendKey
	if len(keyBuf) == 0 {
		t.Fatal("session did not retain key material for wipe test")
	}
	rs2.Close()
	for _, b := range keyBuf {
		if b != 0 {
			t.Fatal("session send key not zeroed on Close")
		}
	}
}

func TestRelayOnlyPolicyAndHandshakeValidation(t *testing.T) {
	nowTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	rk, _ := GenerateKey()
	dk, _ := GenerateKey()
	ri, _ := NewIntroduce("session-0123456789abcd", testTicket, rk, nowTime)
	di, _ := NewIntroduce("session-0123456789abcd", testTicket, dk, nowTime)
	for name, path := range map[string]Path{
		"direct":         {RelayURL: "https://relay.example", RelayTicket: testTicket, Direct: true},
		"missing url":    {RelayTicket: testTicket},
		"missing ticket": {RelayURL: "https://relay.example"},
		"bad scheme":     {RelayURL: "http://relay.example", RelayTicket: testTicket},
		"userinfo":       {RelayURL: "https://user@relay.example", RelayTicket: testTicket},
	} {
		want := ErrRelayRequired
		if path.Direct {
			want = ErrDirectForbidden
		}
		if err := RequireRelayOnly(path); !errors.Is(err, want) {
			t.Fatalf("%s error = %v want %v", name, err, want)
		}
	}
	good := Path{RelayURL: "wss://relay.example/path", RelayTicket: testTicket}
	if err := RequireRelayOnly(good); err != nil {
		t.Fatalf("valid relay path rejected: %v", err)
	}
	cfg := EstablishConfig{Role: RoleRequester, OwnKey: rk, OwnIntroduce: ri, PeerIntroduce: di,
		Path: Path{RelayURL: "https://relay.example", RelayTicket: testTicket, Direct: true}, Now: func() time.Time { return nowTime }}
	if _, err := Establish(cfg); !errors.Is(err, ErrDirectForbidden) {
		t.Fatalf("establish direct error = %v", err)
	}
	// Mismatched session/ticket, stale introduce and tampered CBOR fail closed.
	other, _ := NewIntroduce("session-fedcba9876543210", testTicket, dk, nowTime)
	cfg.Path = good
	cfg.PeerIntroduce = other
	if _, err := Establish(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("mismatched session error = %v", err)
	}
	cfg.PeerIntroduce = di
	stale, _ := NewIntroduce("session-0123456789abcd", testTicket, dk, nowTime.Add(-time.Hour))
	cfg.PeerIntroduce = stale
	if _, err := Establish(cfg); !errors.Is(err, ErrInvalidIntroduce) {
		t.Fatalf("stale introduce error = %v", err)
	}
	raw, _ := EncodeIntroduce(ri)
	m, _ := cbor.DecodeMap(raw)
	m["prompt"] = "QM-RELAYWIRE-CANARY"
	bad, _ := cbor.Encode(m)
	if _, err := DecodeIntroduce(bad); !errors.Is(err, ErrInvalidIntroduce) {
		t.Fatalf("unknown introduce field error = %v", err)
	}
	// Error messages never echo canaries/plaintext.
	_, err := DecodeIntroduce([]byte("QM-RELAYWIRE-CANARY"))
	if err == nil || strings.Contains(err.Error(), "QM-RELAYWIRE") {
		t.Fatalf("decode error echoed content: %v", err)
	}
}
