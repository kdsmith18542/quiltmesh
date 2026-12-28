package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

func testKey(seed byte) ed25519.PrivateKey {
	var raw [ed25519.SeedSize]byte
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return ed25519.NewKeyFromSeed(raw[:])
}

func testNodeID(key ed25519.PrivateKey) string {
	return identity.NodeID(key.Public().(ed25519.PublicKey))
}

func testService(t *testing.T) *Service {
	t.Helper()
	localKey := testKey(1)
	localID := testNodeID(localKey)
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "ledger.json"), localID, reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 4,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Whole-model routes are maintainer-only; most tests here exercise the
	// request flow, so they accept test routes without certificates.
	// TestWholeModelRoutesRequireVerifiedMaintainer covers the real check.
	return &Service{Ledger: ledger, wholeRouteAllowed: func(warmroute.RouteEntry, time.Time) bool { return true }}
}

func testRoute(donorID, manifest string, now time.Time) warmroute.RouteEntry {
	return warmroute.RouteEntry{
		Manifest: manifest, DonorID: donorID,
		RelayURL: "https://relay.example:8443", RelayTicket: "relay-ticket-0123456789",
		Stage: "model", Loaded: true, MemoryBytes: 2048, ContextMax: 4096, MaxBatch: 8,
		RTTMs: 20, BandwidthMbps: 50,
		LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(2 * time.Minute),
	}
}

func TestRequestSharedValidationAndNoEligibleRoute(t *testing.T) {
	svc := testService(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	donorID := testNodeID(testKey(2))
	base := Request{
		Manifest: manifest, TemplateHash: templateHash,
		PromptTokens: []uint64{1, 2, 3}, MaxTokens: 32, MaxContext: 1024, DeadlineMs: 10000,
		Routes: []warmroute.RouteEntry{testRoute(donorID, manifest, now)},
	}

	var nilSvc *Service
	if _, err := nilSvc.RequestShared(context.Background(), base); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil service error = %v", err)
	}
	if _, err := (&Service{}).RequestShared(context.Background(), base); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil ledger error = %v", err)
	}
	badCases := map[string]func(*Request){
		"empty manifest":        func(r *Request) { r.Manifest = "" },
		"empty template":        func(r *Request) { r.TemplateHash = "" },
		"malformed template":    func(r *Request) { r.TemplateHash = "sha256:not-hex" },
		"no prompt tokens":      func(r *Request) { r.PromptTokens = nil },
		"too many tokens":       func(r *Request) { r.PromptTokens = make([]uint64, sharedproto.MaxTokensPerFrame+1) },
		"token id out of range": func(r *Request) { r.PromptTokens = []uint64{1 << 33} },
		"no routes":             func(r *Request) { r.Routes = nil },
		"malformed manifest":    func(r *Request) { r.Manifest = "bad" },
		"malformed session id":  func(r *Request) { r.SessionID = "bad session" },
		"malformed stage":       func(r *Request) { r.Stage = "bad stage" },
		"bad sampling":          func(r *Request) { r.Sampling.TemperatureMilli = 10001 },
		"too many max tokens":   func(r *Request) { r.MaxTokens = sharedproto.MaxTokensPerFrame + 1 },
		"bad max context": func(r *Request) {
			r.RequiredContextLen = 1024
			r.MaxContext = (1 << 24) + 1
		},
		"deadline too large": func(r *Request) { r.DeadlineMs = sharedproto.MaxDeadlineMs + 1 },
		// 5 s leaves no time to stream output (Fmax below the minimum).
		"deadline too short to stream": func(r *Request) { r.DeadlineMs = 5000 },
	}
	for name, mutate := range badCases {
		req := base
		mutate(&req)
		if _, err := svc.RequestShared(context.Background(), req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s error = %v, want ErrInvalidRequest", name, err)
		}
	}

	// Denied donors are excluded before selection; no network attempt is made.
	var seen []string
	svc.Denied = func(donorID string) bool {
		seen = append(seen, donorID)
		return donorID == testNodeID(testKey(2))
	}
	if _, err := svc.RequestShared(nil, base); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("denied route error = %v, want ErrNoRoute", err)
	}
	if len(seen) == 0 || seen[0] != donorID {
		t.Fatalf("denial callback saw %v, want donor %s", seen, donorID)
	}

	for name, mutate := range map[string]func(*Request){
		"direct route":      func(r *Request) { r.Routes[0].Direct = true },
		"missing relay url": func(r *Request) { r.Routes[0].RelayURL = "" },
		"expired lease":     func(r *Request) { r.Routes[0].LeaseExpires = now.Add(-time.Second) },
		"wrong stage":       func(r *Request) { r.Stage = "layer-0" },
		"insufficient ram":  func(r *Request) { r.RequiredMemoryBytes = 1 << 40 },
	} {
		req := base
		req.Routes = append([]warmroute.RouteEntry(nil), base.Routes...)
		mutate(&req)
		if _, err := svc.RequestShared(context.Background(), req); !errors.Is(err, ErrNoRoute) {
			t.Fatalf("%s error = %v, want ErrNoRoute", name, err)
		}
	}
}

func TestSelectRouteSkipsDeniedAndRequiresRelayOnly(t *testing.T) {
	svc := testService(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	manifest := "man:" + strings.Repeat("c", 64)
	deniedID := testNodeID(testKey(3))
	allowedID := testNodeID(testKey(4))
	deniedRoute := testRoute(deniedID, manifest, now)
	deniedRoute.Loaded = true
	deniedRoute.RTTMs = 1
	allowedRoute := testRoute(allowedID, manifest, now)
	allowedRoute.Loaded = false
	allowedRoute.RTTMs = 50
	req := Request{Manifest: manifest, Routes: []warmroute.RouteEntry{deniedRoute, allowedRoute}}
	svc.Denied = func(donorID string) bool { return donorID == deniedID }

	chosen, err := svc.selectRoute(req, "model", 1024, 1, now)
	if err != nil {
		t.Fatalf("select route: %v", err)
	}
	if chosen.DonorID != allowedID {
		t.Fatalf("chosen donor = %s, want %s", chosen.DonorID, allowedID)
	}
	// A warm route tied to a donor session id must match an explicit request
	// session id; missing route session ids remain compatible for legacy hints.
	withSession := req
	withSession.Routes = []warmroute.RouteEntry{allowedRoute}
	withSession.Routes[0].SessionID = "session-warm-0001"
	withSession.SessionID = "session-request-0001"
	if _, err := svc.selectRoute(withSession, "model", 1024, 1, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("mismatched route session error = %v, want ErrNoRoute", err)
	}
	withSession.SessionID = ""
	chosen, err = svc.selectRoute(withSession, "model", 1024, 1, now)
	if err != nil || chosen.SessionID != "session-warm-0001" {
		t.Fatalf("matching route session chosen=%+v err=%v", chosen, err)
	}

	direct := testRoute(allowedID, manifest, now)
	direct.Direct = true
	if _, err := svc.selectRoute(Request{Manifest: manifest, Routes: []warmroute.RouteEntry{direct}}, "model", 1024, 1, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("direct route error = %v, want ErrNoRoute", err)
	}
	if _, err := svc.selectRoute(Request{Manifest: "bad", Routes: []warmroute.RouteEntry{allowedRoute}}, "model", 1024, 1, now); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad manifest select error = %v, want ErrInvalidRequest", err)
	}
}

func TestRequestSharedEnforcesDeadline(t *testing.T) {
	svc := testService(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	svc.HTTP = srv.Client()
	manifest := "man:" + strings.Repeat("f", 64)
	donorID := testNodeID(testKey(5))
	route := testRoute(donorID, manifest, now)
	route.RelayURL = srv.URL
	req := Request{
		Manifest: manifest, TemplateHash: "sha256:" + strings.Repeat("a", 64),
		// The shortest deadline that leaves room to stream (8.2 s).
		PromptTokens: []uint64{1, 2}, MaxTokens: 8, MaxContext: 1024, DeadlineMs: 8200,
		Routes: []warmroute.RouteEntry{route},
	}
	start := time.Now()
	_, err := svc.RequestShared(context.Background(), req)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("request error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("request took %v, deadline not enforced", elapsed)
	}
}

func TestDiscoverRoutesVerifiesHintsAndFiltersDenied(t *testing.T) {
	now := time.Now().UTC()
	svc := testService(t)
	manifest := "man:" + strings.Repeat("a", 64)
	key := testKey(7)
	donorID := testNodeID(key)
	hint := tracker.RouteHint{
		Manifest: manifest, Stage: "layers-0",
		RelayURL: "https://relay.example:443", RelayTicket: "relay-ticket-0123456789",
		SessionID: "session-warm-0001", CapsClass: "cpu-small", Loaded: true,
		MemoryBytes: 4096, ContextMax: 4096, MaxBatch: 8, RTTMs: 10, BandwidthMbps: 50,
		LeaseExpiresMs: now.Add(time.Minute).UnixMilli(),
		ExpiresAtMs:    now.Add(2 * time.Minute).UnixMilli(),
	}
	signed, err := tracker.SignRouteAnnounce(hint, key, now)
	if err != nil {
		t.Fatal(err)
	}
	trackerSrv := httptest.NewServer(tracker.New(time.Hour, 1800).Handler())
	defer trackerSrv.Close()
	trackerClient := tracker.NewClient(trackerSrv.URL, trackerSrv.Client())
	if _, err := trackerClient.AnnounceRoute(context.Background(), signed); err != nil {
		t.Fatal(err)
	}
	svc.TrackerURLs = []string{trackerSrv.URL}
	svc.HTTP = trackerSrv.Client()
	routes, err := svc.discoverRoutes(context.Background(), manifest, "layers-0", now)
	if err != nil {
		t.Fatalf("discover routes: %v", err)
	}
	if len(routes) != 1 || routes[0].DonorID != donorID || routes[0].SessionID != "session-warm-0001" ||
		routes[0].CapsClass != "cpu-small" || routes[0].MemoryBytes != 4096 {
		t.Fatalf("discovered routes = %+v", routes)
	}
	// Denied donors are filtered during discovery and never reach selection.
	svc.Denied = func(id string) bool { return id == donorID }
	if _, err := svc.discoverRoutes(context.Background(), manifest, "layers-0", now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("denied discovery error = %v, want ErrNoRoute", err)
	}
	svc.Denied = nil

	// A tracker response with a tampered hint signature fails closed.
	tampered := signed
	tampered.Hint.RelayTicket = "relay-ticket-evil-0001"
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/routes" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tracker.RouteResponse{Routes: []tracker.RouteAnnounceRequest{tampered}, Interval: 1800})
	}))
	defer badSrv.Close()
	svc.TrackerURLs = []string{badSrv.URL}
	svc.HTTP = badSrv.Client()
	if _, err := svc.discoverRoutes(context.Background(), manifest, "layers-0", now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("tampered discovery error = %v, want ErrNoRoute", err)
	}

	// Unreachable trackers fail closed with a discovery-unavailable error.
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	svc.TrackerURLs = []string{closedURL}
	svc.HTTP = &http.Client{Timeout: 500 * time.Millisecond}
	if _, err := svc.discoverRoutes(context.Background(), manifest, "layers-0", now); !errors.Is(err, ErrDiscoveryUnavailable) {
		t.Fatalf("unreachable discovery error = %v, want ErrDiscoveryUnavailable", err)
	}
}

func TestRequestSharedRecordsMetadataOnlyActivity(t *testing.T) {
	svc := testService(t)
	log, err := activity.Open(filepath.Join(t.TempDir(), "activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc.Activity = log
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	manifest := "man:" + strings.Repeat("a", 64)

	// Invalid request records a fixed denied/invalid_request event with the
	// manifest digest and no prompt/token values (the prompt canary is absent
	// from the persisted event).
	_, err = svc.RequestShared(context.Background(), Request{
		Manifest: manifest, TemplateHash: "sha256:bad", PromptTokens: []uint64{0xCAFEBABE},
		Routes: []warmroute.RouteEntry{testRoute(testNodeID(testKey(2)), manifest, now)},
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid request error = %v", err)
	}
	events := log.List(10)
	if len(events) != 1 {
		t.Fatalf("activity events = %+v", events)
	}
	ev := events[0]
	if ev.Kind != "shared_request" || ev.Outcome != "denied" || ev.Reason != "invalid_request" || ev.Manifest != manifest {
		t.Fatalf("denied activity event = %+v", ev)
	}
	if ev.Tokens != 0 || ev.Lease != "" || ev.DurationMs < 0 {
		t.Fatalf("denied activity metadata = %+v", ev)
	}
	raw, err := os.ReadFile(log.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "CAFEBABE") || strings.Contains(string(raw), "cafebabe") || strings.Contains(string(raw), "3405691582") {
		t.Fatalf("activity persisted token content: %s", raw)
	}
	// Valid request with only denied routes yields denied/no_route metadata.
	svc.Denied = func(string) bool { return true }
	_, err = svc.RequestShared(context.Background(), Request{
		Manifest: manifest, TemplateHash: "sha256:" + strings.Repeat("b", 64),
		PromptTokens: []uint64{1}, Routes: []warmroute.RouteEntry{testRoute(testNodeID(testKey(2)), manifest, now)},
	})
	if !errors.Is(err, ErrNoRoute) {
		t.Fatalf("no route request error = %v", err)
	}
	events = log.List(10)
	if len(events) != 2 || events[0].Outcome != "denied" || events[0].Reason != "no_route" {
		t.Fatalf("no-route activity events = %+v", events)
	}
}

func TestRouteLabelsVerifyOperatorCertificateAndPossession(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	manifestDigest := "man:" + strings.Repeat("a", 64)
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	donorKey := testKey(9)
	donorID := testNodeID(donorKey)
	baseHint := tracker.RouteHint{
		Manifest: manifestDigest, Stage: "model", DonorID: donorID,
		RelayURL: "https://relay.example:443", RelayTicket: "relay-ticket-0123456789",
		SessionID: "session-warm-0001",
	}
	entry := warmroute.RouteEntry{
		Manifest: manifestDigest, DonorID: donorID, Stage: "model",
		RelayURL: "https://relay.example:443", RelayTicket: "relay-ticket-0123456789",
		SessionID: "session-warm-0001", MemoryBytes: 4096, ContextMax: 4096, MaxBatch: 8,
		LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(2 * time.Minute),
	}
	signOperator := func(role rolecert.Role, privacy rolecert.PrivacyClass, serial string) (string, string) {
		t.Helper()
		cert := rolecert.Certificate{
			V: rolecert.SchemaVersion, Role: role, NodeKey: rolecert.FormatNodeKey(donorKey.Public().(ed25519.PublicKey)),
			PrivacyClass: privacy, Capabilities: []string{"inference"},
			IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
			Serial: serial, RevocationRef: "https://example.invalid/revocations",
		}
		certEnv, err := rolecert.SignCertificate(rootSigner, &cert)
		if err != nil {
			t.Fatal(err)
		}
		rawCert, err := json.Marshal(certEnv)
		if err != nil {
			t.Fatal(err)
		}
		possession, err := rolecert.SignPossession(donorKey, tracker.RoutePossessionContext(baseHint))
		if err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(rawCert), base64.StdEncoding.EncodeToString(possession)
	}
	verifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := testService(t)
	svc.OperatorTrust = verifier
	jointEntry := entry
	jointEntry.OperatorCert, jointEntry.OperatorPossession = signOperator(rolecert.RoleBoost, rolecert.PrivacyOperatorReadable, "op-boost-1")
	labels := svc.routeLabelsFor(Request{Manifest: manifestDigest, ManifestSigned: true}, jointEntry, now)
	if labels == nil || labels.OperatorProvenance != rolecert.OperatorProjectBoost ||
		labels.ContentReadability != rolecert.ReadabilityOperatorReadable ||
		!labels.Verification.OperatorRole || labels.Verification.Manifest != rolecert.ManifestSigned {
		t.Fatalf("verified operator labels = %+v", labels)
	}
	previewLabels := svc.routeLabelsFor(Request{Manifest: manifestDigest}, jointEntry, now)
	if previewLabels == nil || previewLabels.Verification.Manifest != rolecert.ManifestPreview || !previewLabels.Verification.OperatorRole {
		t.Fatalf("preview manifest operator labels = %+v", previewLabels)
	}

	// Invalid possession proof falls back to ordinary donor labels.
	tampered := jointEntry
	sigRaw, _ := base64.StdEncoding.DecodeString(jointEntry.OperatorPossession)
	sigRaw[0] ^= 0xff
	tampered.OperatorPossession = base64.StdEncoding.EncodeToString(sigRaw)
	if got := svc.routeLabelsFor(Request{Manifest: manifestDigest, ManifestSigned: true}, tampered, now); got == nil ||
		got.OperatorProvenance != rolecert.OperatorOrdinaryDonor || got.Verification.OperatorRole {
		t.Fatalf("tampered possession labels = %+v", got)
	}
	// A possession proof from another session cannot be replayed.
	replayed := jointEntry
	replayed.SessionID = "session-warm-0002"
	if got := svc.routeLabelsFor(Request{Manifest: manifestDigest}, replayed, now); got == nil ||
		got.OperatorProvenance != rolecert.OperatorOrdinaryDonor || got.Verification.OperatorRole {
		t.Fatalf("replayed possession labels = %+v", got)
	}
	// Relay-only role certificates cannot label compute routes.
	relayCert, relaySig := signOperator(rolecert.RoleRelay, rolecert.PrivacyRelayOnly, "op-relay-1")
	relayEntry := entry
	relayEntry.OperatorCert, relayEntry.OperatorPossession = relayCert, relaySig
	if got := svc.routeLabelsFor(Request{Manifest: manifestDigest}, relayEntry, now); got == nil ||
		got.OperatorProvenance != rolecert.OperatorOrdinaryDonor || got.Verification.OperatorRole {
		t.Fatalf("relay role on compute route labels = %+v", got)
	}
	// Revoked operator certificates fall back to ordinary donor labels.
	revList := rolecert.RevocationList{
		V: rolecert.SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Revoked: []string{"op-boost-1"},
	}
	revEnv, err := rolecert.SignRevocationList(rootSigner, &revList)
	if err != nil {
		t.Fatal(err)
	}
	revVerifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, nil, []*provenance.Envelope{revEnv})
	if err != nil {
		t.Fatal(err)
	}
	svc.OperatorTrust = revVerifier
	if got := svc.routeLabelsFor(Request{Manifest: manifestDigest}, jointEntry, now); got == nil ||
		got.OperatorProvenance != rolecert.OperatorOrdinaryDonor || got.Verification.OperatorRole {
		t.Fatalf("revoked operator labels = %+v", got)
	}
	// Without pinned trust roots an operator certificate is never trusted.
	svc.OperatorTrust = nil
	if got := svc.routeLabelsFor(Request{Manifest: manifestDigest}, jointEntry, now); got == nil ||
		got.OperatorProvenance != rolecert.OperatorOrdinaryDonor || got.Verification.OperatorRole {
		t.Fatalf("untrusted operator labels = %+v", got)
	}
}

// A volunteer route serving a whole model is never selected: only a route
// whose maintainer (boost/premium) certificate verifies against the pinned
// roots is eligible.
func TestWholeModelRoutesRequireVerifiedMaintainer(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	manifestDigest := "man:" + strings.Repeat("a", 64)
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	verifier, err := rolecert.NewRouteVerifier([]rolecert.Root{root}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	maintainerKey := testKey(9)
	volunteer := testRoute(testNodeID(testKey(8)), manifestDigest, now)
	maintainer := testRoute(testNodeID(maintainerKey), manifestDigest, now)
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleBoost, NodeKey: rolecert.FormatNodeKey(maintainerKey.Public().(ed25519.PublicKey)),
		PrivacyClass: rolecert.PrivacyOperatorReadable, Capabilities: []string{"inference"},
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Serial: "maint-1", RevocationRef: "https://example.invalid/revocations",
	}
	certEnv, err := rolecert.SignCertificate(rootSigner, &cert)
	if err != nil {
		t.Fatal(err)
	}
	rawCert, err := json.Marshal(certEnv)
	if err != nil {
		t.Fatal(err)
	}
	possession, err := rolecert.SignPossession(maintainerKey, tracker.RoutePossessionContext(tracker.RouteHint{
		Manifest: maintainer.Manifest, Stage: maintainer.Stage, DonorID: maintainer.DonorID,
		RelayURL: maintainer.RelayURL, RelayTicket: maintainer.RelayTicket, SessionID: maintainer.SessionID,
	}))
	if err != nil {
		t.Fatal(err)
	}
	maintainer.OperatorCert = base64.StdEncoding.EncodeToString(rawCert)
	maintainer.OperatorPossession = base64.StdEncoding.EncodeToString(possession)

	svc := testService(t)
	svc.wholeRouteAllowed = nil
	svc.OperatorTrust = verifier
	req := Request{Manifest: manifestDigest, Routes: []warmroute.RouteEntry{volunteer}}
	if _, err := svc.selectRoute(req, "model", 1024, 1, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("volunteer whole-model route selected: err=%v", err)
	}
	req.Routes = []warmroute.RouteEntry{volunteer, maintainer}
	got, err := svc.selectRoute(req, "model", 1024, 1, now)
	if err != nil || got.DonorID != maintainer.DonorID {
		t.Fatalf("maintainer route not selected: %+v err=%v", got, err)
	}
	// Without pinned roots no whole-model route is trusted.
	svc.OperatorTrust = nil
	if _, err := svc.selectRoute(req, "model", 1024, 1, now); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("whole-model route selected without operator roots: err=%v", err)
	}
}

func TestRequestSharedRelayPolicyFiltersRoutes(t *testing.T) {
	svc := testService(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	deniedRelay := testRoute(testNodeID(testKey(2)), manifest, now)
	allowedRelay := testRoute(testNodeID(testKey(3)), manifest, now)
	allowedRelay.RelayURL = "https://relay-allowed.example:8443"
	allowedRelay.RelayTicket = "relay-ticket-allowed-01"
	var checked []string
	svc.RelayAllowed = func(relayURL string, at time.Time) bool {
		checked = append(checked, relayURL)
		return relayURL == allowedRelay.RelayURL && at.Equal(now)
	}
	req := Request{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{1},
		Routes: []warmroute.RouteEntry{deniedRelay, allowedRelay},
	}
	chosen, err := svc.selectRoute(req, "model", 1024, 1, now)
	if err != nil || chosen.RelayURL != allowedRelay.RelayURL || chosen.DonorID != allowedRelay.DonorID {
		t.Fatalf("relay policy chosen = %+v err=%v checked=%v", chosen, err, checked)
	}
	if len(checked) < 1 {
		t.Fatalf("relay policy not consulted: %v", checked)
	}
	// No route may connect when the only candidate relay is not pinned/valid.
	onlyDenied := req
	onlyDenied.Routes = []warmroute.RouteEntry{deniedRelay}
	if _, err := svc.RequestShared(context.Background(), onlyDenied); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("unapproved relay request error = %v, want ErrNoRoute", err)
	}
}

func TestRequestSharedCanceledContextFailsClosed(t *testing.T) {
	svc := testService(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	manifest := "man:" + strings.Repeat("a", 64)
	donorID := testNodeID(testKey(2))
	req := Request{
		Manifest: manifest, TemplateHash: "sha256:" + strings.Repeat("b", 64),
		PromptTokens: []uint64{1}, MaxTokens: 32, MaxContext: 1024, DeadlineMs: 10000,
		Routes: []warmroute.RouteEntry{testRoute(donorID, manifest, now)},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.RequestShared(ctx, req); err == nil {
		t.Fatal("cancelled request succeeded")
	}
}
