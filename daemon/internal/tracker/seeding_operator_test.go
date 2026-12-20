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

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
)

func testOperatorCert(t *testing.T, signer *provenance.Signer, nodePub ed25519.PublicKey, now time.Time, serial string, issuedAt, expiresAt time.Time) (*rolecert.Certificate, *provenance.Envelope, string) {
	t.Helper()
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleBoost,
		NodeKey: rolecert.FormatNodeKey(nodePub), PrivacyClass: rolecert.PrivacyOperatorReadable,
		Capabilities: []string{"seeding"}, IssuedAt: issuedAt, ExpiresAt: expiresAt,
		Serial: serial, RevocationRef: "https://example.invalid/revocations",
	}
	env, err := rolecert.SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return &cert, env, base64.StdEncoding.EncodeToString(raw)
}

func resignForTest(t *testing.T, req AnnounceRequest, priv ed25519.PrivateKey) AnnounceRequest {
	t.Helper()
	raw, err := announceSigningBytes(req)
	if err != nil {
		t.Fatal(err)
	}
	req.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
	return req
}

func TestSeedingAnnounceOperatorCertificatePossession(t *testing.T) {
	now := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	nodeKey := testKey(t)
	nodePub := nodeKey.Public().(ed25519.PublicKey)
	_, certEnv, certB64 := testOperatorCert(t, rootSigner, nodePub, now, "seed-boost-1", now.Add(-time.Minute), now.Add(time.Hour))
	secondCert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RolePremium,
		NodeKey: rolecert.FormatNodeKey(nodePub), PrivacyClass: rolecert.PrivacyOperatorReadable,
		Capabilities: []string{"seeding"}, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Serial: "seed-premium-2", RevocationRef: "https://example.invalid/revocations",
	}
	secondEnv, err := rolecert.SignCertificate(rootSigner, &secondCert)
	if err != nil {
		t.Fatal(err)
	}
	secondRaw, _ := json.Marshal(secondEnv)
	secondCertB64 := base64.StdEncoding.EncodeToString(secondRaw)

	req := AnnounceRequest{
		Man: testMan(), RelayURL: "https://relay.example:443", Have: "all",
		Ticket: ticket("seed-a"), OperatorCert: certB64,
	}
	signed, err := SignAnnounce(req, nodeKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if signed.OperatorPossession == "" || signed.OperatorCert != certB64 {
		t.Fatalf("signed announce missing operator credential: %+v", signed)
	}
	if err := VerifyAnnounce(signed, now); err != nil {
		t.Fatalf("verify signed operator announce: %v", err)
	}
	// The outer signature commits to the certificate and possession proof.
	tampered := signed
	tampered.RelayURL = "https://relay.evil.example:443"
	if err := VerifyAnnounce(tampered, now); err == nil {
		t.Fatal("accepted tampered relay URL")
	}
	// Possession proof is bound to the ticket, certificate and timestamp, not
	// just the node key.
	replayedTicket := signed
	replayedTicket.Ticket = ticket("seed-b")
	replayedTicket = resignForTest(t, replayedTicket, nodeKey)
	if err := VerifyAnnounce(replayedTicket, now); err == nil || !strings.Contains(err.Error(), "possession") {
		t.Fatalf("ticket replay error = %v, want possession rejection", err)
	}
	replayedCert := signed
	replayedCert.OperatorCert = secondCertB64
	replayedCert = resignForTest(t, replayedCert, nodeKey)
	if err := VerifyAnnounce(replayedCert, now); err == nil || !strings.Contains(err.Error(), "possession") {
		t.Fatalf("certificate replay error = %v, want possession rejection", err)
	}
	replayedManifest := signed
	replayedManifest.Man = "man:" + strings.Repeat("b", 64)
	replayedManifest = resignForTest(t, replayedManifest, nodeKey)
	if err := VerifyAnnounce(replayedManifest, now); err == nil || !strings.Contains(err.Error(), "possession") {
		t.Fatalf("manifest replay error = %v, want possession rejection", err)
	}
	unpaired := signed
	unpaired.OperatorPossession = ""
	unpaired = resignForTest(t, unpaired, nodeKey)
	if err := VerifyAnnounce(unpaired, now); err == nil {
		t.Fatal("accepted unpaired operator certificate")
	}
	badProof := signed
	rawProof := []byte(signed.OperatorPossession)
	rawProof[0] ^= 0x7f
	badProof.OperatorPossession = string(rawProof)
	badProof = resignForTest(t, badProof, nodeKey)
	if err := VerifyAnnounce(badProof, now); err == nil {
		t.Fatal("accepted malformed operator possession proof")
	}
	// A ticket larger than the 4 KiB possession-context limit still verifies
	// because the context binds its digest instead of the raw JSON.
	bigTicket := json.RawMessage(`{"id":"seed-big","addrs":["` + strings.Repeat("a", 8192) + `"]}`)
	bigReq := req
	bigReq.Ticket = bigTicket
	bigSigned, err := SignAnnounce(bigReq, nodeKey, now)
	if err != nil {
		t.Fatalf("sign announce with large ticket: %v", err)
	}
	if err := VerifyAnnounce(bigSigned, now); err != nil {
		t.Fatalf("verify announce with large ticket: %v", err)
	}
	if _, err := rolecert.VerifyRouteOperator(certEnv, []rolecert.Root{root}, nil, mustPossessionContext(t, signed), mustDecodeB64(t, signed.OperatorPossession), now); err != nil {
		t.Fatalf("independent operator/possession verification: %v", err)
	}
}

func mustPossessionContext(t *testing.T, req AnnounceRequest) []byte {
	t.Helper()
	ctx, err := AnnouncePossessionContext(req)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func mustDecodeB64(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestSeedingTrackerVerifiesPinnedOperatorCredentials(t *testing.T) {
	now := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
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
	man := testMan()

	// A certified seeder's announce is accepted and its signed record is
	// echoed to peers so clients can independently verify trust and possession.
	nodeKey := testKey(t)
	nodePub := nodeKey.Public().(ed25519.PublicKey)
	_, certEnv, certB64 := testOperatorCert(t, rootSigner, nodePub, now, "seed-boost-1", now.Add(-time.Minute), now.Add(time.Hour))
	signed, err := SignAnnounce(AnnounceRequest{
		Man: man, RelayURL: "https://relay.example:443", Have: "all",
		Ticket: ticket("seed-a"), OperatorCert: certB64,
	}, nodeKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Announce(ctx, signed); err != nil {
		t.Fatalf("announce with valid operator credential: %v", err)
	}
	peers, err := cli.Peers(ctx, man)
	if err != nil || len(peers.Peers) != 1 {
		t.Fatalf("peers = %+v err=%v", peers.Peers, err)
	}
	peer := peers.Peers[0]
	if peer.Have != "all" || peer.TS != signed.TS || peer.Sig == "" ||
		peer.OperatorCert != certB64 || peer.OperatorPossession != signed.OperatorPossession {
		t.Fatalf("peer record did not echo signed announce: %+v", peer)
	}
	reconstructed := peer.Announcement(man)
	if err := VerifyAnnounce(reconstructed, now); err != nil {
		t.Fatalf("verify peer reconstruct: %v", err)
	}
	if _, err := rolecert.VerifyRouteOperator(certEnv, []rolecert.Root{root}, nil, mustPossessionContext(t, reconstructed), mustDecodeB64(t, reconstructed.OperatorPossession), now); err != nil {
		t.Fatalf("verify peer operator credential: %v", err)
	}

	// Plain ordinary-donor announces remain accepted without a certificate.
	plainKey := testKey(t)
	plain, err := SignAnnounce(AnnounceRequest{Man: man, Have: "partial", Ticket: ticket("plain")}, plainKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Announce(ctx, plain); err != nil {
		t.Fatalf("plain announce rejected with operator verifier: %v", err)
	}

	// Untrusted root certificates are rejected by pinned trackers.
	untrustedKey := testKey(t)
	untrustedPub := untrustedKey.Public().(ed25519.PublicKey)
	_, _, untrustedCert := testOperatorCert(t, otherRootSigner, untrustedPub, now, "untrusted-boost-1", now.Add(-time.Minute), now.Add(time.Hour))
	untrusted, err := SignAnnounce(AnnounceRequest{Man: man, Ticket: ticket("untrusted"), OperatorCert: untrustedCert}, untrustedKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Announce(ctx, untrusted); err == nil || !strings.Contains(err.Error(), "invalid operator credentials") {
		t.Fatalf("untrusted operator announce error = %v", err)
	}

	// Expired and node-key-mismatched certificates are rejected as well.
	expiredKey := testKey(t)
	expiredPub := expiredKey.Public().(ed25519.PublicKey)
	_, _, expiredCert := testOperatorCert(t, rootSigner, expiredPub, now, "expired-boost-1", now.Add(-2*time.Hour), now.Add(-time.Minute))
	expired, err := SignAnnounce(AnnounceRequest{Man: man, Ticket: ticket("expired"), OperatorCert: expiredCert}, expiredKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Announce(ctx, expired); err == nil || !strings.Contains(err.Error(), "invalid operator credentials") {
		t.Fatalf("expired operator announce error = %v", err)
	}
	mismatchKey := testKey(t)
	_, _, wrongNodeCert := testOperatorCert(t, rootSigner, nodePub, now, "mismatch-boost-1", now.Add(-time.Minute), now.Add(time.Hour))
	mismatch, err := SignAnnounce(AnnounceRequest{Man: man, Ticket: ticket("mismatch"), OperatorCert: wrongNodeCert}, mismatchKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Announce(ctx, mismatch); err == nil || !strings.Contains(err.Error(), "invalid operator credentials") {
		t.Fatalf("mismatched-key operator announce error = %v", err)
	}

	// A revoked certificate is rejected when the tracker is configured with a
	// signed revocation list from a pinned root.
	revKey := testKey(t)
	revPub := revKey.Public().(ed25519.PublicKey)
	_, _, revCert := testOperatorCert(t, rootSigner, revPub, now, "revoked-boost-1", now.Add(-time.Minute), now.Add(time.Hour))
	revList, err := rolecert.SignRevocationList(rootSigner, &rolecert.RevocationList{
		V: rolecert.SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Revoked: []string{"revoked-boost-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	revVerifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, nil, []*provenance.Envelope{revList})
	if err != nil {
		t.Fatal(err)
	}
	revTracker := New(time.Hour, 1800)
	revTracker.now = func() time.Time { return now }
	revTracker.SetOperatorVerifier(revVerifier)
	revSrv := httptest.NewServer(revTracker.Handler())
	defer revSrv.Close()
	revCli := NewClient(revSrv.URL, revSrv.Client())
	revoked, err := SignAnnounce(AnnounceRequest{Man: man, Ticket: ticket("revoked"), OperatorCert: revCert}, revKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revCli.Announce(ctx, revoked); err == nil || !strings.Contains(err.Error(), "invalid operator credentials") {
		t.Fatalf("revoked operator announce error = %v", err)
	}

	// Malformed certificate envelopes fail even on a tracker without pinned
	// roots because structural validation and possession still apply.
	plainTrackerSrv := httptest.NewServer(New(time.Hour, 1800).Handler())
	defer plainTrackerSrv.Close()
	badKey := testKey(t)
	badCert, err := SignAnnounce(AnnounceRequest{Man: man, Ticket: ticket("bad-cert"), OperatorCert: base64.StdEncoding.EncodeToString([]byte("not-an-envelope"))}, badKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewClient(plainTrackerSrv.URL, plainTrackerSrv.Client()).Announce(ctx, badCert); err == nil {
		t.Fatal("accepted malformed operator certificate envelope")
	}
}
