package blindtoken

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

type tokenFixture struct {
	now        time.Time
	key        Key
	priv       *rsa.PrivateKey
	keys       *KeySet
	issuer     *Issuer
	server     *httptest.Server
	devicePriv ed25519.PrivateKey
	devicePub  ed25519.PublicKey
	client     *IssueClient
}

func newTokenFixture(t *testing.T) tokenFixture {
	t.Helper()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key := Key{
		ID: "issuer-a:epoch-1", Epoch: 1, Denomination: 2,
		NotBeforeMs: now.Add(-time.Hour).UnixMilli(), ExpiresMs: now.Add(2 * time.Hour).UnixMilli(),
		PublicKey: &priv.PublicKey,
	}
	keys, err := NewKeySet([]Key{key})
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := NewIssuer(IssuerConfig{
		Keys: []IssuerKey{{Key: key, PrivateKey: priv}}, MaxPerDevice: 2, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(issuer.Handler())
	devicePub, devicePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewIssueClient(IssueClientConfig{
		URL: server.URL + IssueHandlerPath, HTTP: server.Client(), Keys: keys,
		DeviceKey: devicePriv, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return tokenFixture{
		now: now, key: key, priv: priv, keys: keys, issuer: issuer, server: server,
		devicePriv: devicePriv, devicePub: devicePub, client: client,
	}
}

func TestBlindTokenIssueRedeemCapsAndUnlinkability(t *testing.T) {
	f := newTokenFixture(t)
	defer f.server.Close()
	ctx := context.Background()
	tok1, proof1, err := f.client.Issue(ctx, f.key.ID)
	if err != nil {
		t.Fatalf("issue token 1: %v", err)
	}
	if tok1.KeyID != f.key.ID || tok1.Epoch != 1 || tok1.Denomination != 2 || tok1.ExpiresMs != f.key.ExpiresMs ||
		len(proof1) == 0 || len(proof1) > MaxTokenBytes {
		t.Fatalf("token 1 = %+v proof-len=%d", tok1, len(proof1))
	}
	if bytes.Contains(proof1, f.devicePub) || bytes.Contains(proof1, f.devicePriv) {
		t.Fatal("token proof contains device key material")
	}
	// The token's nonce/prefix/signature are distinct per issuance and the
	// issuer request cannot contain the final unblinded proof.
	tok2, proof2, err := f.client.Issue(ctx, f.key.ID)
	if err != nil {
		t.Fatalf("issue token 2: %v", err)
	}
	if bytes.Equal(proof1, proof2) || tok1.Nonce == tok2.Nonce || bytes.Equal(tok1.Signature, tok2.Signature) {
		t.Fatal("issued tokens are not randomized/distinct")
	}
	// Per-device cap is enforced; another device still has its own quota.
	if _, _, err := f.client.Issue(ctx, f.key.ID); !errors.Is(err, ErrIssuanceCap) {
		t.Fatalf("third issue error = %v, want ErrIssuanceCap", err)
	}
	otherPub, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherClient, err := NewIssueClient(IssueClientConfig{
		URL: f.server.URL + IssueHandlerPath, HTTP: f.server.Client(), Keys: f.keys,
		DeviceKey: otherPriv, Now: func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, proof3, err := otherClient.Issue(ctx, f.key.ID)
	if err != nil {
		t.Fatalf("other device issue: %v", err)
	}
	_ = otherPub
	if bytes.Contains(proof3, otherPub) {
		t.Fatal("other token contains device key")
	}
	// Verifier accepts once, rejects replay and expired/not-yet-valid cases.
	verifier, err := NewVerifier(VerifierConfig{Keys: f.keys, Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	got, rank, err := verifier.Redeem(proof1)
	if err != nil || rank != 2 || got.KeyID != tok1.KeyID || got.Denomination != 2 {
		t.Fatalf("redeem token 1 = %+v rank=%d err=%v", got, rank, err)
	}
	if _, _, err := verifier.Redeem(proof1); !errors.Is(err, ErrTokenSpent) {
		t.Fatalf("replay error = %v", err)
	}
	if verifier.SpentCount() != 1 {
		t.Fatalf("spent count = %d", verifier.SpentCount())
	}
	if _, _, err := verifier.Redeem(proof2); err != nil {
		t.Fatalf("redeem token 2: %v", err)
	}
	if rank, ok := verifier.VerifyProof(proof3); !ok || rank != 2 {
		t.Fatalf("VerifyProof = %d %v", rank, ok)
	}
	if _, ok := verifier.VerifyProof(proof3); ok {
		t.Fatal("VerifyProof accepted spent token")
	}
	if verifier.SpentCount() != 3 {
		t.Fatalf("spent count after 3 = %d", verifier.SpentCount())
	}
	// Tampered signature/proof, expiry, not-yet-valid and unknown key fail closed.
	bad := append([]byte(nil), proof1...)
	bad[len(bad)-1] ^= 0xff
	if _, _, err := verifier.Redeem(bad); !errors.Is(err, ErrInvalidSignature) && !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("tampered token error = %v", err)
	}
	early, _ := NewVerifier(VerifierConfig{Keys: f.keys, Now: func() time.Time { return f.now.Add(-2 * time.Hour) }})
	if _, _, err := early.Redeem(proof2); !errors.Is(err, ErrTokenNotYetValid) {
		t.Fatalf("not-yet-valid error = %v", err)
	}
	late, _ := NewVerifier(VerifierConfig{Keys: f.keys, Now: func() time.Time { return f.now.Add(3 * time.Hour) }})
	if _, _, err := late.Redeem(proof2); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expired error = %v", err)
	}
	otherKey, err := NewKeySet([]Key{{
		ID: "issuer-b:epoch-1", Epoch: 1, Denomination: 1,
		NotBeforeMs: f.key.NotBeforeMs, ExpiresMs: f.key.ExpiresMs, PublicKey: &f.priv.PublicKey,
	}})
	if err != nil {
		t.Fatal(err)
	}
	unknownVerifier, _ := NewVerifier(VerifierConfig{Keys: otherKey, Now: func() time.Time { return f.now }})
	if _, _, err := unknownVerifier.Redeem(proof2); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("unknown key error = %v", err)
	}
	// Queue integration: valid unspent token raises priority, bad/reused proof
	// fails closed, and token-free joins remain allowed.
	queueVerifier, _ := NewVerifier(VerifierConfig{Keys: f.keys, Now: func() time.Time { return f.now }})
	clockNow := f.now
	q, err := sharednode.NewQueueController(sharednode.QueueConfig{
		MaxEntries: 8, MaxPerSession: 4, MaxActive: 1, MaxWait: 10 * time.Second,
		ReadyTimeout: time.Second, PollInterval: 5 * time.Millisecond,
		Now: func() time.Time { return clockNow }, PriorityVerifier: queueVerifier.VerifyProof,
	})
	if err != nil {
		t.Fatal(err)
	}
	man := "man:" + strings.Repeat("a", 64)
	join := func(req, session string, proof []byte) (*sharednode.QueueTicket, sharednode.QueueStatus, error) {
		msg := &sharedproto.Message{
			Type: sharedproto.TypeQueueJoin, Man: man, Req: req, DeadlineMs: 5000, MaxTokens: 10,
			Session: session, PriorityProof: proof,
		}
		return q.Join(msg)
	}
	holder, _, err := join("req-hold-0001", "session-hold-0001", nil)
	if err != nil || !q.Acquire(holder) {
		t.Fatalf("holder join/acquire: %v", err)
	}
	low, _, err := join("req-low-0001", "session-low-00001", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Acquire a fresh token for the high-priority join.
	client2, _ := NewIssueClient(IssueClientConfig{
		URL: f.server.URL + IssueHandlerPath, HTTP: f.server.Client(), Keys: f.keys,
		DeviceKey: otherPriv, Now: func() time.Time { return f.now },
	})
	_, queueProof, err := client2.Issue(ctx, f.key.ID)
	if err != nil {
		t.Fatal(err)
	}
	high, highStatus, err := join("req-high-0001", "session-high-0001", queueProof)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := join("req-bad-00002", "session-bad-00001", append([]byte(nil), queueProof...)); !errors.Is(err, sharednode.ErrQueuePriority) {
		// The proof was already spent by the high join; verifier returns false.
		t.Fatalf("reused token queue error = %v", err)
	}
	q.Release(holder)
	if st, err := q.Status(high); err != nil || !st.Ready {
		t.Fatalf("high token not promoted first: status=%+v err=%v highStatus=%+v", st, err, highStatus)
	}
	if st, err := q.Status(low); err != nil || st.Ready || st.Position != 1 {
		t.Fatalf("low free entry status=%+v err=%v", st, err)
	}
}

func TestBlindTokenKeySetJSONIssuerValidationAndHTTPFailClosed(t *testing.T) {
	f := newTokenFixture(t)
	defer f.server.Close()
	raw, err := EncodeKeySetJSON([]Key{f.key})
	if err != nil {
		t.Fatal(err)
	}
	ks, err := DecodeKeySetJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	k, ok := ks.Key(f.key.ID)
	if !ok || k.Epoch != f.key.Epoch || k.Denomination != f.key.Denomination || k.ExpiresMs != f.key.ExpiresMs ||
		k.PublicKey.N.Cmp(f.key.PublicKey.N) != 0 {
		t.Fatalf("decoded keyset key = %+v ok=%v", k, ok)
	}
	for name, bad := range map[string][]byte{
		"unknown field": []byte(`{"schema":0,"keys":[],"extra":1}`),
		"trailing":      append(append([]byte(nil), raw...), []byte(` {}`)...),
		"bad schema":    []byte(`{"schema":1,"keys":[]}`),
		"empty":         []byte(`{"schema":0,"keys":[]}`),
		"bad pem":       []byte(`{"schema":0,"keys":[{"key_id":"x","epoch":1,"denomination":1,"not_before_ms":1,"expires_ms":2,"public_key_pem":"bad"}]}`),
	} {
		if _, err := DecodeKeySetJSON(bad); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("%s decode error = %v", name, err)
		}
	}
	// Invalid key/issuer configs fail closed.
	smallPriv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	small := f.key
	small.PublicKey = &smallPriv.PublicKey
	if _, err := NewKeySet([]Key{small}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("small key accepted: %v", err)
	}
	badTTL := f.key
	badTTL.ExpiresMs = badTTL.NotBeforeMs + int64((MaxKeyTTL+time.Hour)/time.Millisecond)
	if _, err := NewKeySet([]Key{badTTL}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("long TTL key accepted: %v", err)
	}
	if _, err := NewKeySet([]Key{f.key, f.key}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("duplicate key id accepted: %v", err)
	}
	otherPriv, _ := rsa.GenerateKey(rand.Reader, 2048)
	mismatch := f.key
	mismatch.PublicKey = &otherPriv.PublicKey
	if _, err := NewIssuer(IssuerConfig{Keys: []IssuerKey{{Key: mismatch, PrivateKey: f.priv}}}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("private/public key mismatch accepted: %v", err)
	}
	if _, err := NewIssuer(IssuerConfig{Keys: []IssuerKey{{Key: f.key}}}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("issuer without private key accepted: %v", err)
	}
	if _, err := NewVerifier(VerifierConfig{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("verifier without keys accepted: %v", err)
	}
	// HTTP fail-closed checks: TLS/content-type/strict JSON/replay/modified body.
	validReq, err := json.Marshal(IssueRequest{V: Version, KeyID: f.key.ID})
	if err != nil {
		t.Fatal(err)
	}
	plain := httptest.NewServer(f.issuer.Handler())
	defer plain.Close()
	req, _ := http.NewRequest(http.MethodPost, plain.URL+IssueHandlerPath, bytes.NewReader(validReq))
	req.Header.Set("Content-Type", "application/json")
	resp, err := plain.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("plain issuance status=%d", resp.StatusCode)
	}
	for _, body := range [][]byte{
		[]byte(`{"v":0,"key_id":"issuer-a:epoch-1","blinded_message":"AQ==","device_key":"AQ==","issued_at_ms":1,"signature":"AQ==","extra":1}`),
		[]byte(`{"v":0,"key_id":"issuer-a:epoch-1"}{}`),
		bytes.Repeat([]byte("x"), MaxIssueRequestBytes+1),
	} {
		req, _ = http.NewRequest(http.MethodPost, f.server.URL+IssueHandlerPath, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := f.server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad issuance status=%d for %q", resp.StatusCode, body[:min(len(body), 40)])
		}
	}
	req, _ = http.NewRequest(http.MethodPost, f.server.URL+IssueHandlerPath, bytes.NewReader(validReq))
	req.Header.Set("Content-Type", "text/plain")
	resp, err = f.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content-type status=%d", resp.StatusCode)
	}
	// Direct request validation: bad signature, stale timestamp, bad length.
	blinded := make([]byte, f.priv.Size())
	req2 := IssueRequest{
		V: Version, KeyID: f.key.ID, BlindedMessage: blinded,
		DeviceKey: append([]byte(nil), f.devicePub...), IssuedAtMs: f.now.UnixMilli(),
	}
	req2.Signature = ed25519.Sign(f.devicePriv, issueSignatureMessage(req2))
	if _, err := f.issuer.Issue(context.Background(), req2); err != nil {
		// A zero blinded message may be rejected by the blind-signer; accept
		// either valid signature result or a fixed rejection, never a crash.
		t.Logf("direct issue zero blinded: %v", err)
	}
	bad := req2
	bad.Signature = append([]byte(nil), req2.Signature...)
	bad.Signature[0] ^= 0xff
	if _, err := f.issuer.Issue(context.Background(), bad); !errors.Is(err, ErrDeviceSignature) {
		t.Fatalf("bad device signature error = %v", err)
	}
	bad = req2
	bad.IssuedAtMs = f.now.Add(-time.Hour).UnixMilli()
	if _, err := f.issuer.Issue(context.Background(), bad); !errors.Is(err, ErrInvalidRequest) && !errors.Is(err, ErrRequestTime) && !errors.Is(err, ErrDeviceSignature) {
		t.Fatalf("bad timestamp error = %v", err)
	}
	// Optional issuance authorizer gates earned-credit/policy approval and
	// fails closed without consuming per-device quota.
	authorizedCalled := false
	deniedIssuer, err := NewIssuer(IssuerConfig{
		Keys: []IssuerKey{{Key: f.key, PrivateKey: f.priv}}, Now: func() time.Time { return f.now },
		Authorize: IssueAuthorizerFunc(func(_ context.Context, deviceKey []byte) error {
			authorizedCalled = true
			if !bytes.Equal(deviceKey, f.devicePub) {
				return errors.New("unexpected device key")
			}
			return errors.New("no earned credit")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deniedIssuer.Issue(context.Background(), req2); !errors.Is(err, ErrNotAuthorized) || !authorizedCalled {
		t.Fatalf("denied issuance error = %v called=%v", err, authorizedCalled)
	}
	// Issuer key unavailable outside its window.
	afterNow := f.now.Add(3 * time.Hour)
	after, _ := NewIssuer(IssuerConfig{
		Keys: []IssuerKey{{Key: f.key, PrivateKey: f.priv}}, Now: func() time.Time { return afterNow },
	})
	reqExpired := IssueRequest{
		V: Version, KeyID: f.key.ID, BlindedMessage: blinded,
		DeviceKey: append([]byte(nil), f.devicePub...), IssuedAtMs: afterNow.UnixMilli(),
	}
	reqExpired.Signature = ed25519.Sign(f.devicePriv, issueSignatureMessage(reqExpired))
	if _, err := after.Issue(context.Background(), reqExpired); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("expired issuer key error = %v", err)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
