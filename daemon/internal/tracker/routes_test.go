package tracker

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
)

func testRouteHint(now time.Time) RouteHint {
	return RouteHint{
		Manifest: testMan(), Stage: "stage-0",
		RelayURL: "https://relay.example:443", RelayTicket: "relay-ticket-0123456789",
		SessionID: "session-donor-0001", CapsClass: "cpu-small", Loaded: true,
		MemoryBytes: 4096, ContextMax: 4096, MaxBatch: 8, RTTMs: 15, BandwidthMbps: 25,
		LeaseExpiresMs: now.Add(time.Minute).UnixMilli(),
		ExpiresAtMs:    now.Add(2 * time.Minute).UnixMilli(),
	}
}

func TestRouteAnnounceQueryVerifyAndWithdraw(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tr := New(time.Hour, 1800)
	tr.now = func() time.Time { return now }
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	ctx := context.Background()
	key := testKey(t)
	donorID := identity.NodeID(key.Public().(ed25519.PublicKey))

	signed, err := SignRouteAnnounce(testRouteHint(now), key, now)
	if err != nil {
		t.Fatal(err)
	}
	if signed.Hint.DonorID != donorID || len(signed.Sig) == 0 {
		t.Fatalf("signed route = %+v", signed)
	}
	if err := VerifyRouteAnnounce(signed, now); err != nil {
		t.Fatalf("verify signed route: %v", err)
	}
	tampered := signed
	tampered.Hint.RelayTicket = "relay-ticket-evil-0001"
	if err := VerifyRouteAnnounce(tampered, now); err == nil {
		t.Fatal("accepted tampered route ticket")
	}
	stale, err := SignRouteAnnounce(testRouteHint(now), key, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyRouteAnnounce(stale, now); err == nil {
		t.Fatal("accepted stale route announce")
	}
	expired := testRouteHint(now)
	expired.LeaseExpiresMs = now.Add(-time.Second).UnixMilli()
	if _, err := SignRouteAnnounce(expired, key, now); err == nil {
		t.Fatal("signed expired route hint")
	}
	far := testRouteHint(now)
	far.ExpiresAtMs = now.Add(48 * time.Hour).UnixMilli()
	if _, err := SignRouteAnnounce(far, key, now); err == nil {
		t.Fatal("signed route hint beyond max horizon")
	}
	badSession := testRouteHint(now)
	badSession.SessionID = "bad session"
	if _, err := SignRouteAnnounce(badSession, key, now); err == nil {
		t.Fatal("signed route hint with bad session id")
	}

	// Whole-model routes are maintainer-only: without an operator
	// certificate the tracker refuses them.
	whole := testRouteHint(now)
	whole.Stage = WholeModelStage
	wholeSigned, err := SignRouteAnnounce(whole, key, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.AnnounceRoute(ctx, wholeSigned); err == nil || !strings.Contains(err.Error(), "maintainer-only") {
		t.Fatalf("uncertified whole-model route announce err = %v", err)
	}

	ann, err := cli.AnnounceRoute(ctx, signed)
	if err != nil || ann.Interval != 1800 {
		t.Fatalf("announce route = %+v err=%v", ann, err)
	}
	got, err := cli.Routes(ctx, testMan(), "stage-0")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Routes) != 1 || got.Routes[0].Hint.DonorID != donorID ||
		got.Routes[0].Hint.SessionID != "session-donor-0001" || got.Routes[0].Hint.CapsClass != "cpu-small" {
		t.Fatalf("routes = %+v", got.Routes)
	}
	statsResp, err := srv.Client().Get(srv.URL + "/v0/stats")
	if err != nil {
		t.Fatal(err)
	}
	var stats Stats
	if err := json.NewDecoder(statsResp.Body).Decode(&stats); err != nil {
		t.Fatal(err)
	}
	statsResp.Body.Close()
	if stats.RouteManifests != 1 || stats.RouteHints != 1 || stats.MaxRouteHints != maxRouteHintsPerMan {
		t.Fatalf("route stats = %+v", stats)
	}
	entry := got.Routes[0].Hint.WarmRouteEntry()
	if entry.Manifest != testMan() || entry.SessionID != "session-donor-0001" || entry.CapsClass != "cpu-small" ||
		!entry.LeaseExpires.Equal(time.UnixMilli(signed.Hint.LeaseExpiresMs)) {
		t.Fatalf("warm route entry = %+v", entry)
	}
	if other, err := cli.Routes(ctx, testMan(), "layer-0"); err != nil || len(other.Routes) != 0 {
		t.Fatalf("stage filter routes = %+v err=%v", other.Routes, err)
	}
	if _, err := cli.Routes(ctx, "bad", ""); err == nil {
		t.Fatal("accepted bad route manifest lookup")
	}
	if _, err := cli.AnnounceRoute(ctx, tampered); err == nil {
		t.Fatal("accepted tampered route announce")
	}

	withdraw, err := SignRouteWithdraw(testMan(), "stage-0", key, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyRouteWithdraw(withdraw, now); err != nil {
		t.Fatalf("verify withdraw: %v", err)
	}
	badWithdraw := withdraw
	badWithdraw.DonorID = identity.NodeID(testKey(t).Public().(ed25519.PublicKey))
	if _, err := cli.WithdrawRoute(ctx, badWithdraw); err == nil {
		t.Fatal("accepted withdraw with wrong donor id")
	}
	wr, err := cli.WithdrawRoute(ctx, withdraw)
	if err != nil || !wr.Withdrawn {
		t.Fatalf("withdraw = %+v err=%v", wr, err)
	}
	if wr2, err := cli.WithdrawRoute(ctx, withdraw); err != nil || wr2.Withdrawn {
		t.Fatalf("second withdraw = %+v err=%v", wr2, err)
	}
	after, err := cli.Routes(ctx, testMan(), "")
	if err != nil || len(after.Routes) != 0 {
		t.Fatalf("routes after withdraw = %+v err=%v", after.Routes, err)
	}
}

func TestRouteHintExpiryAndCapacity(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tr := New(time.Hour, 1800)
	tr.now = func() time.Time { return now }
	tr.maxRouteHintsPerManifest = 1
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	ctx := context.Background()

	keyA, keyB := testKey(t), testKey(t)
	signedA, err := SignRouteAnnounce(testRouteHint(now), keyA, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.AnnounceRoute(ctx, signedA); err != nil {
		t.Fatal(err)
	}
	signedB, err := SignRouteAnnounce(testRouteHint(now), keyB, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.AnnounceRoute(ctx, signedB); err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("overflow route error = %v, want capacity", err)
	}
	// Updating the same donor/stage replaces the hint without counting as new.
	updated := testRouteHint(now)
	updated.MemoryBytes = 8192
	signedUpdate, err := SignRouteAnnounce(updated, keyA, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.AnnounceRoute(ctx, signedUpdate); err != nil {
		t.Fatalf("existing route update rejected: %v", err)
	}
	// Expired hints are pruned on read and verification fails closed.
	now = now.Add(3 * time.Minute)
	got, err := cli.Routes(ctx, testMan(), "stage-0")
	if err != nil || len(got.Routes) != 0 {
		t.Fatalf("expired routes = %+v err=%v", got.Routes, err)
	}
	if err := VerifyRouteAnnounce(signedUpdate, now); err == nil {
		t.Fatal("verified expired route hint")
	}
}

func TestRouteOperatorCertificatePossessionAndBounds(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	nodeKey := testKey(t)
	nodePub := nodeKey.Public().(ed25519.PublicKey)
	donorID := identity.NodeID(nodePub)
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleBoost, NodeKey: rolecert.FormatNodeKey(nodePub),
		PrivacyClass: rolecert.PrivacyOperatorReadable, Capabilities: []string{"inference"},
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Serial: "route-boost-1", RevocationRef: "https://example.invalid/revocations",
	}
	certEnv, err := rolecert.SignCertificate(rootSigner, &cert)
	if err != nil {
		t.Fatal(err)
	}
	certRaw, err := json.Marshal(certEnv)
	if err != nil {
		t.Fatal(err)
	}
	hint := testRouteHint(now)
	hint.DonorID = donorID
	possession, err := rolecert.SignPossession(nodeKey, RoutePossessionContext(hint))
	if err != nil {
		t.Fatal(err)
	}
	hint.OperatorCert = base64.StdEncoding.EncodeToString(certRaw)
	hint.OperatorPossession = base64.StdEncoding.EncodeToString(possession)
	signed, err := SignRouteAnnounce(hint, nodeKey, now)
	if err != nil {
		t.Fatalf("sign operator route: %v", err)
	}
	if err := VerifyRouteAnnounce(signed, now); err != nil {
		t.Fatalf("verify operator route: %v", err)
	}
	entry := signed.Hint.WarmRouteEntry()
	if entry.OperatorCert != hint.OperatorCert || entry.OperatorPossession != hint.OperatorPossession {
		t.Fatalf("warm route entry lost operator credentials: %+v", entry)
	}
	// Tracker query preserves credentials for independent client verification.
	tr := New(time.Hour, 1800)
	tr.now = func() time.Time { return now }
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	if _, err := cli.AnnounceRoute(context.Background(), signed); err != nil {
		t.Fatalf("announce operator route: %v", err)
	}
	listed, err := cli.Routes(context.Background(), testMan(), "stage-0")
	if err != nil || len(listed.Routes) != 1 || listed.Routes[0].Hint.OperatorCert != hint.OperatorCert {
		t.Fatalf("listed operator route = %+v err=%v", listed.Routes, err)
	}
	if _, err := rolecert.VerifyRouteOperator(certEnv, []rolecert.Root{root}, nil, RoutePossessionContext(signed.Hint), possession, now); err != nil {
		t.Fatalf("client operator/possession verification: %v", err)
	}
	// Tampered possession proof, unpaired credential and malformed cert fail
	// closed at route validation.
	badProof := append([]byte(nil), possession...)
	badProof[0] ^= 0xff
	badHint := hint
	badHint.OperatorPossession = base64.StdEncoding.EncodeToString(badProof)
	if _, err := SignRouteAnnounce(badHint, nodeKey, now); err == nil {
		t.Fatal("signed route with tampered possession proof")
	}
	unpaired := hint
	unpaired.OperatorPossession = ""
	if _, err := SignRouteAnnounce(unpaired, nodeKey, now); err == nil {
		t.Fatal("signed route with unpaired operator cert")
	}
	badCert := hint
	badCert.OperatorCert = base64.StdEncoding.EncodeToString([]byte("not-an-envelope"))
	if _, err := SignRouteAnnounce(badCert, nodeKey, now); err == nil {
		t.Fatal("signed route with malformed operator cert")
	}
	// Possession proof is bound to the session/route context.
	otherSession := hint
	otherSession.SessionID = "session-donor-0002"
	if _, err := SignRouteAnnounce(otherSession, nodeKey, now); err == nil {
		t.Fatal("accepted possession proof replayed onto another session")
	}
}

func TestRouteAnnounceTrackerVerifiesPinnedOperatorCredentials(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	otherRootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	verifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := New(time.Hour, 1800)
	tr.now = func() time.Time { return now }
	tr.SetOperatorVerifier(verifier)
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := NewClient(srv.URL, srv.Client())
	ctx := context.Background()

	key := testKey(t)
	pub := key.Public().(ed25519.PublicKey)
	_, _, certB64 := testOperatorCert(t, rootSigner, pub, now, "route-verified-1", now.Add(-time.Minute), now.Add(time.Hour))
	hint := testRouteHint(now)
	hint.DonorID = identity.NodeID(pub)
	hint.OperatorCert = certB64
	possession, err := rolecert.SignPossession(key, RoutePossessionContext(hint))
	if err != nil {
		t.Fatal(err)
	}
	hint.OperatorPossession = base64.StdEncoding.EncodeToString(possession)
	signed, err := SignRouteAnnounce(hint, key, now)
	if err != nil {
		t.Fatalf("sign route with pinned operator cert: %v", err)
	}
	if _, err := cli.AnnounceRoute(ctx, signed); err != nil {
		t.Fatalf("announce route with pinned operator cert: %v", err)
	}
	// Only a certified whole-model route is free of the announce limit.
	listed := func(stage string, times int) error {
		h := hint
		h.Stage = stage
		proof, err := rolecert.SignPossession(key, RoutePossessionContext(h))
		if err != nil {
			t.Fatal(err)
		}
		h.OperatorPossession = base64.StdEncoding.EncodeToString(proof)
		req, err := SignRouteAnnounce(h, key, now)
		if err != nil {
			t.Fatal(err)
		}
		for range times {
			if _, err := cli.AnnounceRoute(ctx, req); err != nil {
				return err
			}
		}
		return nil
	}
	if err := listed(WholeModelStage, 30); err != nil {
		t.Fatalf("certified whole-model route was limited: %v", err)
	}
	if err := listed("stage-0", 30); err == nil {
		t.Fatal("other routes of a certified node are not limited")
	}

	otherKey := testKey(t)
	otherPub := otherKey.Public().(ed25519.PublicKey)
	_, _, untrustedCert := testOperatorCert(t, otherRootSigner, otherPub, now, "route-untrusted-1", now.Add(-time.Minute), now.Add(time.Hour))
	untrustedHint := testRouteHint(now)
	untrustedHint.DonorID = identity.NodeID(otherPub)
	untrustedHint.OperatorCert = untrustedCert
	untrustedPossession, err := rolecert.SignPossession(otherKey, RoutePossessionContext(untrustedHint))
	if err != nil {
		t.Fatal(err)
	}
	untrustedHint.OperatorPossession = base64.StdEncoding.EncodeToString(untrustedPossession)
	untrusted, err := SignRouteAnnounce(untrustedHint, otherKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.AnnounceRoute(ctx, untrusted); err == nil || !strings.Contains(err.Error(), "invalid route operator credentials") {
		t.Fatalf("untrusted route operator announce error = %v", err)
	}
}
