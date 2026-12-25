package attested

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/attest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transparency"
)

type testReportWire struct {
	Nonce       []byte `json:"nonce"`
	ImageDigest string `json:"image_digest"`
	Platform    string `json:"platform"`
	SessionKey  []byte `json:"session_key"`
	IssuedAtMs  int64  `json:"issued_at_ms"`
}

type testReportIssuer struct {
	mu                 sync.Mutex
	now                time.Time
	digest             string
	platform           string
	mutation           string
	sessionKeyOverride []byte
}

func (i *testReportIssuer) IssueReport(_ context.Context, nonce, sessionKey []byte) ([]byte, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	switch i.mutation {
	case "issuer_error":
		return nil, errors.New("vendor issuer unavailable QM-ATTEST-CANARY")
	case "bad_report":
		return []byte("not-a-vendor-report"), nil
	}
	wire := testReportWire{
		Nonce: append([]byte(nil), nonce...), ImageDigest: i.digest, Platform: i.platform,
		SessionKey: append([]byte(nil), sessionKey...), IssuedAtMs: i.now.Add(-time.Second).UnixMilli(),
	}
	switch i.mutation {
	case "wrong_nonce":
		wire.Nonce = []byte("different-nonce-0123456789abcdef")
	case "wrong_key":
		wire.SessionKey = make([]byte, attest.SessionKeySize)
		wire.SessionKey[0] = 0x7f
	case "stale":
		wire.IssuedAtMs = i.now.Add(-attest.MaxAttestationAge - time.Second).UnixMilli()
	case "future":
		wire.IssuedAtMs = i.now.Add(attest.MaxClockSkew + time.Second).UnixMilli()
	case "wrong_image":
		wire.ImageDigest = "sha256:" + strings.Repeat("f", 32*2)
	}
	if len(i.sessionKeyOverride) == attest.SessionKeySize {
		wire.SessionKey = append([]byte(nil), i.sessionKeyOverride...)
	}
	return json.Marshal(wire)
}

type testReportVerifier struct{}

func (testReportVerifier) VerifyReport(_ context.Context, report, _ []byte) (*attest.Report, error) {
	var wire testReportWire
	dec := json.NewDecoder(bytes.NewReader(report))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return nil, errors.New("vendor report decode failed")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("vendor report trailing data")
	}
	return &attest.Report{
		Nonce: wire.Nonce, ImageDigest: wire.ImageDigest, Platform: wire.Platform,
		SessionKey: wire.SessionKey, IssuedAt: time.UnixMilli(wire.IssuedAtMs).UTC(),
	}, nil
}

type attestFixture struct {
	now        time.Time
	updateKeys []*provenance.Signer
	pinned     []provenance.SignerKeys
	logSigner  *provenance.Signer
	logRoots   []transparency.LogRoot
	digest     string
	policy     *attest.Policy
}

func newAttestPolicyFixture(t *testing.T) attestFixture {
	t.Helper()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var signers []*provenance.Signer
	var pinned []provenance.SignerKeys
	for i := 0; i < 3; i++ {
		s, err := provenance.GenerateSigner(nil)
		if err != nil {
			t.Fatal(err)
		}
		signers = append(signers, s)
		pinned = append(pinned, s.Keys())
	}
	logSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	logRoots := []transparency.LogRoot{{
		Name: "project-log", LogID: "project-log", Origin: "project/quiltmesh/transparency/v0", Keys: logSigner.Keys(),
	}}
	digest := "sha256:" + strings.Repeat("a", 64)
	rec := attest.ImageRecord{
		V: attest.SchemaVersion, ImageDigest: digest, Platform: "sev-snp", RollbackEpoch: 1,
		PublishedAt: now.Add(-time.Hour), ExpiresAt: now.Add(24 * time.Hour),
		BuildEvidenceURL: "https://builds.example/quiltmesh-private/2026-12-19",
	}
	env, err := attest.SignImageRecord(signers[:2], &rec)
	if err != nil {
		t.Fatal(err)
	}
	leaf := transparency.LeafHash([]byte(digest))
	cp := transparency.Checkpoint{
		V: transparency.SchemaVersion, LogID: "project-log", Origin: "project/quiltmesh/transparency/v0",
		TreeSize: 1, RootHash: hex.EncodeToString(leaf[:]),
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	cpEnv, err := transparency.SignCheckpoint(logSigner, &cp)
	if err != nil {
		t.Fatal(err)
	}
	proof := &attest.ImageProof{
		Schema: attest.SchemaVersion, LogID: "project-log", ImageDigest: digest,
		LeafIndex: 0, TreeSize: 1, Checkpoint: cpEnv,
	}
	policy, err := attest.NewPolicy(pinned, logRoots, []attest.ImageBundle{{Record: env, Proof: proof}})
	if err != nil {
		t.Fatal(err)
	}
	return attestFixture{
		now: now, updateKeys: signers, pinned: pinned, logSigner: logSigner,
		logRoots: logRoots, digest: digest, policy: policy,
	}
}

func newTestClient(t *testing.T, f attestFixture, url string, httpClient *http.Client, now time.Time) *Client {
	t.Helper()
	client, err := NewClient(ClientConfig{
		AttestURL: url, HTTP: httpClient, Policy: f.policy, Reports: testReportVerifier{},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func postAttestRaw(t *testing.T, client *http.Client, url string, body []byte, contentType string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestAttestationEndpointAndClientPolicyFailClosed(t *testing.T) {
	f := newAttestPolicyFixture(t)
	issuer := &testReportIssuer{now: f.now, digest: f.digest, platform: "sev-snp"}
	server, err := NewServer(issuer, ServerConfig{Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(server.Handler())
	defer ts.Close()
	client := newTestClient(t, f, ts.URL+AttestationPath, ts.Client(), f.now)
	sessionID := "session-attest-0001"
	att, sessionKey, err := client.Attest(context.Background(), sessionID)
	if err != nil || att == nil {
		t.Fatalf("Attest: %+v key=%x err=%v", att, sessionKey, err)
	}
	if att.ImageDigest != f.digest || att.Platform != "sev-snp" || att.RollbackEpoch != 1 ||
		len(att.SessionKey) != attest.SessionKeySize || !att.VerifiedAt.Equal(f.now) {
		t.Fatalf("attestation = %+v", att)
	}
	pending, err := server.Take(sessionID)
	if err != nil || pending.KeyPair == nil || !bytes.Equal(pending.KeyPair.PublicKey(), sessionKey) ||
		len(pending.Nonce) != NonceSize {
		t.Fatalf("pending session = %+v key=%x err=%v", pending, sessionKey, err)
	}
	if _, err := server.Take(sessionID); !errors.Is(err, ErrPendingNotFound) {
		t.Fatalf("second Take error = %v", err)
	}
	if server.pendingCount() != 0 {
		t.Fatal("pending key was not consumed")
	}

	// Replayed request nonces/session ids are rejected; plain HTTP is refused.
	rawReq, _ := json.Marshal(Request{V: Version, SessionID: "session-replay-0001", Nonce: bytes.Repeat([]byte{7}, NonceSize)})
	if code, _ := postAttestRaw(t, ts.Client(), ts.URL+AttestationPath, rawReq, "application/json"); code != http.StatusOK {
		t.Fatalf("first raw attest status=%d", code)
	}
	if code, _ := postAttestRaw(t, ts.Client(), ts.URL+AttestationPath, rawReq, "application/json"); code != http.StatusConflict {
		t.Fatalf("replayed raw attest status=%d", code)
	}
	dupSession, _ := json.Marshal(Request{V: Version, SessionID: "session-replay-0001", Nonce: bytes.Repeat([]byte{8}, NonceSize)})
	if code, _ := postAttestRaw(t, ts.Client(), ts.URL+AttestationPath, dupSession, "application/json"); code != http.StatusConflict {
		t.Fatalf("replayed session status=%d", code)
	}
	plain := httptest.NewServer(server.Handler())
	defer plain.Close()
	if code, _ := postAttestRaw(t, plain.Client(), plain.URL+AttestationPath, rawReq, "application/json"); code != http.StatusUpgradeRequired {
		t.Fatalf("plain HTTP attest status=%d, want 426", code)
	}
	// Malformed/unknown/oversized/wrong-method requests fail closed.
	badBodies := [][]byte{
		[]byte(`{"v":0,"session_id":"session-bad-0001","nonce":"AQID","extra":1}`),
		[]byte(`{"v":1,"session_id":"session-bad-0001","nonce":"AQID"}`),
		[]byte(`{"v":0,"session_id":"x","nonce":"AQID"}`),
		[]byte(`{"v":0,"session_id":"session-bad-0001","nonce":"AQID"}{}`),
		[]byte(strings.Repeat("x", MaxRequestBytes+1)),
	}
	for i, body := range badBodies {
		if code, raw := postAttestRaw(t, ts.Client(), ts.URL+AttestationPath, body, "application/json"); code != http.StatusBadRequest {
			t.Fatalf("bad request %d status=%d body=%s", i, code, raw)
		}
	}
	if code, _ := postAttestRaw(t, ts.Client(), ts.URL+AttestationPath, rawReq, "text/plain"); code != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content-type status=%d", code)
	}
	getResp, err := ts.Client().Get(ts.URL + AttestationPath)
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if getResp.StatusCode == http.StatusOK {
		t.Fatal("GET attestation returned 200")
	}

	// Every report/policy mismatch fails closed with the fixed sentinel.
	for _, tc := range []struct {
		name     string
		mutation string
		want     error
	}{
		{"nonce mismatch", "wrong_nonce", attest.ErrNonceMismatch},
		{"session key mismatch", "wrong_key", attest.ErrSessionMismatch},
		{"stale report", "stale", attest.ErrReportStale},
		{"future report", "future", attest.ErrReportStale},
		{"untrusted image", "wrong_image", attest.ErrImageNotTrusted},
		{"bad vendor report", "bad_report", attest.ErrReportInvalid},
	} {
		iss := &testReportIssuer{now: f.now, digest: f.digest, platform: "sev-snp", mutation: tc.mutation}
		srv, err := NewServer(iss, ServerConfig{Now: func() time.Time { return f.now }})
		if err != nil {
			t.Fatal(err)
		}
		tsCase := httptest.NewTLSServer(srv.Handler())
		clientCase := newTestClient(t, f, tsCase.URL+AttestationPath, tsCase.Client(), f.now)
		_, _, err = clientCase.Attest(context.Background(), "session-failure-0001")
		tsCase.Close()
		if !errors.Is(err, ErrAttestationRejected) || !errors.Is(err, tc.want) {
			t.Fatalf("%s error = %v, want ErrAttestationRejected + %v", tc.name, err, tc.want)
		}
	}
	// Issuer failure returns a content-free 503.
	issErr := &testReportIssuer{now: f.now, digest: f.digest, platform: "sev-snp", mutation: "issuer_error"}
	srvErr, _ := NewServer(issErr, ServerConfig{Now: func() time.Time { return f.now }})
	tsErr := httptest.NewTLSServer(srvErr.Handler())
	clientErr := newTestClient(t, f, tsErr.URL+AttestationPath, tsErr.Client(), f.now)
	_, _, err = clientErr.Attest(context.Background(), "session-issuer-0001")
	tsErr.Close()
	if !errors.Is(err, ErrAttestationRejected) {
		t.Fatalf("issuer error = %v", err)
	}
	// Policy expiry is rechecked at verification time and fails closed.
	expiredNow := f.now.Add(48 * time.Hour)
	expiredIssuer := &testReportIssuer{now: expiredNow, digest: f.digest, platform: "sev-snp"}
	expiredServer, err := NewServer(expiredIssuer, ServerConfig{Now: func() time.Time { return expiredNow }})
	if err != nil {
		t.Fatal(err)
	}
	expiredTS := httptest.NewTLSServer(expiredServer.Handler())
	expiredClient := newTestClient(t, f, expiredTS.URL+AttestationPath, expiredTS.Client(), expiredNow)
	_, _, err = expiredClient.Attest(context.Background(), "session-expired-0001")
	expiredTS.Close()
	if !errors.Is(err, attest.ErrImageExpired) {
		t.Fatalf("expired policy error = %v", err)
	}
	// Missing wiring/URLs fail closed at construction.
	for name, cfg := range map[string]ClientConfig{
		"missing verifier": {AttestURL: "https://attest.example/v1/attest", Policy: f.policy},
		"missing policy":   {AttestURL: "https://attest.example/v1/attest", Reports: testReportVerifier{}},
		"plain http":       {AttestURL: "http://attest.example/v1/attest", Policy: f.policy, Reports: testReportVerifier{}},
		"bad timeout":      {AttestURL: "https://attest.example/v1/attest", Policy: f.policy, Reports: testReportVerifier{}, Timeout: time.Nanosecond},
	} {
		if _, err := NewClient(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("%s NewClient error = %v", name, err)
		}
	}
	// Redirects are not followed (prevents downgrade/substitution).
	var redirectHits atomic.Int64
	redirectSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		http.Redirect(w, r, httpsURL(ts.URL+AttestationPath), http.StatusTemporaryRedirect)
	}))
	defer redirectSrv.Close()
	redirectClient := newTestClient(t, f, redirectSrv.URL+AttestationPath, redirectSrv.Client(), f.now)
	if _, _, err := redirectClient.Attest(context.Background(), "session-redirect-0001"); !errors.Is(err, ErrAttestationRejected) {
		t.Fatalf("redirect error = %v", err)
	}
	if redirectHits.Load() != 1 {
		t.Fatalf("redirect client followed redirect: hits=%d", redirectHits.Load())
	}
}

func httpsURL(u string) string { return u }

func TestAttestationServerBoundsExpiryAndWait(t *testing.T) {
	f := newAttestPolicyFixture(t)
	now := f.now
	issuer := &testReportIssuer{now: now, digest: f.digest, platform: "sev-snp"}
	server, err := NewServer(issuer, ServerConfig{
		Now: func() time.Time { return now }, SessionTTL: 2 * time.Second, MaxPending: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(server.Handler())
	defer ts.Close()
	body := func(session string, nonce byte) []byte {
		raw, _ := json.Marshal(Request{V: Version, SessionID: session, Nonce: bytes.Repeat([]byte{nonce}, NonceSize)})
		return raw
	}
	if code, _ := postAttestRaw(t, ts.Client(), ts.URL+AttestationPath, body("session-pending-01", 1), "application/json"); code != http.StatusOK {
		t.Fatalf("first pending status=%d", code)
	}
	if code, _ := postAttestRaw(t, ts.Client(), ts.URL+AttestationPath, body("session-pending-02", 2), "application/json"); code != http.StatusServiceUnavailable {
		t.Fatalf("full pending status=%d", code)
	}
	// Wait returns the pending session, and context cancellation works.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	pending, err := server.Wait(ctx)
	cancel()
	if err != nil || pending == nil || pending.SessionID != "session-pending-01" {
		t.Fatalf("Wait = %+v err=%v", pending, err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	if _, err := server.Wait(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait cancel error = %v", err)
	}
	waitCancel()
	// Expiry frees a pending slot and permits a fresh nonce/session.
	now = now.Add(3 * time.Second)
	if code, _ := postAttestRaw(t, ts.Client(), ts.URL+AttestationPath, body("session-pending-03", 3), "application/json"); code != http.StatusOK {
		t.Fatalf("post-expiry status=%d", code)
	}
	if p, err := server.Take("session-pending-03"); err != nil || p == nil {
		t.Fatalf("Take after expiry = %+v err=%v", p, err)
	}
	// Invalid server config fails closed.
	if _, err := NewServer(nil, ServerConfig{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("missing issuer error = %v", err)
	}
	if _, err := NewServer(issuer, ServerConfig{MaxPending: MaxPending + 1}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("bad max pending error = %v", err)
	}
}

func TestDialRunsWholeAndStageMessagesInsideAttestedSession(t *testing.T) {
	f := newAttestPolicyFixture(t)
	issuer := &testReportIssuer{now: f.now, digest: f.digest, platform: "sev-snp"}
	server, err := NewServer(issuer, ServerConfig{Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	defer relay.Close()
	var relayHits atomic.Int64
	mux := http.NewServeMux()
	mux.Handle(AttestationPath, server.Handler())
	mux.Handle(sharednet.RelayPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayHits.Add(1)
		relay.Handler().ServeHTTP(w, r)
	}))
	ts := httptest.NewTLSServer(mux)
	defer ts.Close()
	const ticket = "relay-ticket-attested-01"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Whole-model gen_* session inside the attested channel.
	const wholeSession = "session-attested-whole-01"
	attestedKeyCh := make(chan []byte, 1)
	donorErr := make(chan error, 1)
	go func() {
		pending, err := server.Wait(ctx)
		if err != nil {
			donorErr <- err
			return
		}
		attestedKeyCh <- pending.KeyPair.PublicKey()
		peer, err := pending.OpenDonorPeer(ctx, sharednet.PeerConfig{
			RelayURL: ts.URL, RelayTicket: ticket, Mode: sharedflow.ModeWhole,
			HTTP: ts.Client(), Wait: 50 * time.Millisecond, Now: func() time.Time { return f.now },
		})
		if err != nil {
			donorErr <- err
			return
		}
		defer peer.Close()
		_, err = sharednode.ServeWholeDonor(ctx, peer, sharednode.WholeDonor{
			Manifest: "man:" + strings.Repeat("c", 64),
			Admit: func(*sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
				return &sharednode.DonorGrant{LeaseID: "lease-attested-0001", MaxTokens: 8, ContextLen: 128}, ""
			},
			Execute: sharednode.TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return []uint64{9, 8, 7}, nil
			}),
			MaxBatchTokens: 2,
		})
		donorErr <- err
	}()
	client := newTestClient(t, f, ts.URL+AttestationPath, ts.Client(), f.now)
	dialed, err := client.Dial(ctx, DialConfig{
		RelayURL: ts.URL, RelayTicket: ticket, SessionID: wholeSession,
		Mode: sharedflow.ModeWhole, RelayHTTP: ts.Client(), Now: func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("Dial whole: %v", err)
	}
	attestedKey := <-attestedKeyCh
	if dialed.Attestation == nil || !bytes.Equal(dialed.Attestation.SessionKey, attestedKey) ||
		dialed.Attestation.ImageDigest != f.digest {
		t.Fatalf("dialed attestation = %+v key=%x", dialed.Attestation, attestedKey)
	}
	res, err := sharednode.RequestWhole(ctx, dialed.Peer, sharednode.WholeRequest{
		Manifest: "man:" + strings.Repeat("c", 64), TemplateHash: "sha256:" + strings.Repeat("d", 64),
		SessionID: wholeSession, RelayTicket: ticket, PromptTokens: []uint64{1, 2},
		MaxTokens: 8, MaxContext: 128, DeadlineMs: 10000, Now: func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("RequestWhole over attested peer: %v", err)
	}
	if len(res.OutputTokens) != 3 || res.OutputTokens[0] != 9 {
		t.Fatalf("whole output = %+v", res)
	}
	dialed.Close()
	if err := <-donorErr; err != nil {
		t.Fatalf("whole donor: %v", err)
	}
	if relayHits.Load() == 0 {
		t.Fatal("attested whole session did not use the relay transport")
	}

	// Pipeline-stage stage_* session inside a second attested channel.
	const stageSession = "session-attested-stage-01"
	stageErr := make(chan error, 1)
	go func() {
		pending, err := server.Wait(ctx)
		if err != nil {
			stageErr <- err
			return
		}
		peer, err := pending.OpenDonorPeer(ctx, sharednet.PeerConfig{
			RelayURL: ts.URL, RelayTicket: ticket, Mode: sharedflow.ModePipeline,
			HTTP: ts.Client(), Wait: 50 * time.Millisecond, Now: func() time.Time { return f.now },
		})
		if err != nil {
			stageErr <- err
			return
		}
		defer peer.Close()
		tensor := sharedproto.TensorSpec{Name: "x", DType: "i64", Shape: []uint64{2}}
		_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
			Manifest: "man:" + strings.Repeat("c", 64), Stage: "embed", Tensor: tensor,
			Transform: func(in []byte) ([]byte, error) { return append([]byte(nil), in...), nil },
			MaxBatch:  1,
		})
		stageErr <- err
	}()
	dialedStage, err := client.Dial(ctx, DialConfig{
		RelayURL: ts.URL, RelayTicket: ticket, SessionID: stageSession,
		Mode: sharedflow.ModePipeline, RelayHTTP: ts.Client(), Now: func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("Dial stage: %v", err)
	}
	data := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	digest := sharedproto.HashBytes([]byte("attested-stage-spec"))
	stageRes, err := sharednode.RequestStage(ctx, dialedStage.Peer, sharednode.StageRequest{
		Manifest: "man:" + strings.Repeat("c", 64), Stage: "embed",
		SessionID: stageSession, RelayTicket: ticket,
		Input:           sharedproto.TensorSpec{Name: "x", DType: "i64", Shape: []uint64{2}},
		InputData:       data,
		InputSpecDigest: digest, OutputSpecDigest: digest,
		MaxSteps: 1, DeadlineMs: 5000, ContextLen: 64, Batch: 1, Now: func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("RequestStage over attested peer: %v", err)
	}
	if !bytes.Equal(stageRes.OutputData, data) {
		t.Fatalf("stage output = %x", stageRes.OutputData)
	}
	dialedStage.Close()
	if err := <-stageErr; err != nil {
		t.Fatalf("stage donor: %v", err)
	}

	// Failed attestation fails closed before any relay handshake or message.
	badIssuer := &testReportIssuer{now: f.now, digest: f.digest, platform: "sev-snp", mutation: "wrong_image"}
	badServer, _ := NewServer(badIssuer, ServerConfig{Now: func() time.Time { return f.now }})
	var badRelayHits atomic.Int64
	badMux := http.NewServeMux()
	badMux.Handle(AttestationPath, badServer.Handler())
	badMux.Handle(sharednet.RelayPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badRelayHits.Add(1)
		relay.Handler().ServeHTTP(w, r)
	}))
	badTS := httptest.NewTLSServer(badMux)
	defer badTS.Close()
	badClient := newTestClient(t, f, badTS.URL+AttestationPath, badTS.Client(), f.now)
	if _, err := badClient.Dial(ctx, DialConfig{
		RelayURL: badTS.URL, RelayTicket: ticket, SessionID: "session-attested-bad-01",
		Mode: sharedflow.ModeWhole, RelayHTTP: badTS.Client(),
	}); !errors.Is(err, ErrAttestationRejected) || !errors.Is(err, attest.ErrImageNotTrusted) {
		t.Fatalf("bad attestation Dial error = %v", err)
	}
	if badRelayHits.Load() != 0 {
		t.Fatalf("failed attestation contacted relay %d times", badRelayHits.Load())
	}
}

func TestSharedNetExpectedPeerKeyPinning(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	donorKey, err := relaywire.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	wrongKey := make([]byte, 32)
	if _, err := rand.Read(wrongKey); err != nil {
		t.Fatal(err)
	}
	const ticket = "relay-ticket-pin-0001"
	const session = "session-pin-00001"
	type result struct {
		peer *sharednet.Peer
		err  error
	}
	reqCh := make(chan result, 1)
	donCh := make(chan result, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		p, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
			RelayURL: ts.URL, RelayTicket: ticket, SessionID: session,
			Role: "requester", Mode: sharedflow.ModeWhole, HTTP: ts.Client(),
			Wait: 30 * time.Millisecond, ExpectedPeerKey: wrongKey,
		})
		reqCh <- result{p, err}
	}()
	go func() {
		p, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
			RelayURL: ts.URL, RelayTicket: ticket, SessionID: session,
			Role: "donor", Mode: sharedflow.ModeWhole, HTTP: ts.Client(),
			Wait: 30 * time.Millisecond, OwnKey: donorKey,
		})
		donCh <- result{p, err}
	}()
	req := <-reqCh
	don := <-donCh
	if don.peer != nil {
		don.peer.Close()
	}
	if req.peer != nil {
		req.peer.Close()
	}
	if !errors.Is(req.err, sharednet.ErrPeerRejected) {
		t.Fatalf("pinned mismatch error = %v", req.err)
	}
}
