package tracker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
)

const (
	testRelayURL    = "https://relay.example:443"
	testRelayTicket = "relay-ticket-0123456789"
	// halfMemory holds a little over half of the test model.
	halfMemory = 10 * assignMemoryStep
)

// testChainModel has 36 layers of 100 MiB, so runs are 5 layers or more.
func testChainModel() chainplan.Model {
	m := chainplan.Model{ID: "test", Manifest: testMan(), Layers: 36, EmbedBytes: 50 << 20, HeadBytes: 60 << 20}
	for range m.Layers {
		m.LayerBytes = append(m.LayerBytes, 100<<20)
	}
	return m
}

type chainTest struct {
	t   *testing.T
	now time.Time
	tr  *Tracker
	srv *httptest.Server
	cli *Client
	ts  int64 // of the last signed announcement or withdrawal
}

func newChainTest(t *testing.T) *chainTest {
	t.Helper()
	c := &chainTest{t: t, now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	c.restart()
	return c
}

// restart replaces the tracker with one that remembers nothing.
func (c *chainTest) restart() {
	c.tr = New(time.Hour, 1800)
	c.tr.now = func() time.Time { return c.now }
	c.tr.SetChainModels([]chainplan.Model{testChainModel()})
	c.srv = httptest.NewServer(c.tr.Handler())
	c.t.Cleanup(c.srv.Close)
	c.cli = NewClient(c.srv.URL, c.srv.Client())
}

func (c *chainTest) hint(start, end uint32) RouteHint {
	return RouteHint{
		Manifest: testMan(), Stage: ChainStageID, LayerStart: start, LayerEnd: end,
		RelayURL: testRelayURL, RelayTicket: testRelayTicket, SessionID: "session-donor-0001",
		MemoryBytes: 4096, ContextMax: 4096, MaxBatch: 1,
		LeaseExpiresMs: c.now.Add(time.Hour).UnixMilli(), ExpiresAtMs: c.now.Add(time.Hour).UnixMilli(),
	}
}

// signingTime is now, or a second after the last one when that is later.
func (c *chainTest) signingTime() time.Time {
	c.ts = max(c.ts+1, c.now.Unix())
	return time.Unix(c.ts, 0)
}

func (c *chainTest) signAnnounce(key ed25519.PrivateKey, h RouteHint) RouteAnnounceRequest {
	c.t.Helper()
	req, err := SignRouteAnnounce(h, key, c.signingTime())
	if err != nil {
		c.t.Fatal(err)
	}
	return req
}

func (c *chainTest) announce(key ed25519.PrivateKey, h RouteHint) error {
	c.t.Helper()
	req := c.signAnnounce(key, h)
	_, err := c.cli.AnnounceRoute(context.Background(), req)
	return err
}

func (c *chainTest) list(key ed25519.PrivateKey, start, end uint32) {
	c.t.Helper()
	if err := c.announce(key, c.hint(start, end)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *chainTest) signWithdraw(key ed25519.PrivateKey, serving bool) RouteWithdrawRequest {
	c.t.Helper()
	sign := SignRouteWithdraw
	if serving {
		sign = SignRouteWithdrawServing
	}
	req, err := sign(testMan(), ChainStageID, key, c.signingTime())
	if err != nil {
		c.t.Fatal(err)
	}
	return req
}

func (c *chainTest) withdraw(key ed25519.PrivateKey, serving bool) {
	c.t.Helper()
	req := c.signWithdraw(key, serving)
	if _, err := c.cli.WithdrawRoute(context.Background(), req); err != nil {
		c.t.Fatal(err)
	}
}

func testAssignRequest() AssignRequest {
	return AssignRequest{MemoryBytes: halfMemory, Resource: "cpu", Runtime: "v1.2.3"}
}

func (c *chainTest) assign(key ed25519.PrivateKey, req AssignRequest) AssignResponse {
	c.t.Helper()
	signed, err := SignAssign(req, key, c.now)
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := c.cli.Assign(context.Background(), signed)
	if err != nil {
		c.t.Fatal(err)
	}
	if resp.RetrySeconds != 1800 || (resp.Run == nil) == (resp.Reason == "") {
		c.t.Fatalf("assign response = %+v", resp)
	}
	return resp
}

func (c *chainTest) assignRun(key ed25519.PrivateKey, req AssignRequest) AssignRun {
	c.t.Helper()
	resp := c.assign(key, req)
	if resp.Run == nil {
		c.t.Fatalf("no run: %q", resp.Reason)
	}
	return *resp.Run
}

// post sends v and returns the status and body.
func (c *chainTest) post(path string, v any) (int, string) {
	c.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := c.srv.Client().Post(c.srv.URL+path, "application/json", bytes.NewReader(raw))
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func (c *chainTest) wantStatus(path string, v any, want int) {
	c.t.Helper()
	if got, body := c.post(path, v); got != want {
		c.t.Fatalf("%s: status %d %s, want %d", path, got, body, want)
	}
}

// signAnnounceUnchecked signs a hint SignRouteAnnounce would refuse.
func signAnnounceUnchecked(t *testing.T, h RouteHint, key ed25519.PrivateKey, now time.Time) RouteAnnounceRequest {
	t.Helper()
	h.DonorID = identity.NodeID(key.Public().(ed25519.PublicKey))
	req := RouteAnnounceRequest{Hint: h, TS: now.Unix()}
	raw, err := routeAnnounceSigningBytes(req)
	if err != nil {
		t.Fatal(err)
	}
	req.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, raw))
	return req
}

// signAssignUnchecked signs a request SignAssign would refuse.
func signAssignUnchecked(t *testing.T, req AssignRequest, key ed25519.PrivateKey, now time.Time) AssignRequest {
	t.Helper()
	req.DonorID, req.TS = identity.NodeID(key.Public().(ed25519.PublicKey)), now.Unix()
	raw, err := assignSigningBytes(req)
	if err != nil {
		t.Fatal(err)
	}
	req.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, raw))
	return req
}

func TestOldAnnouncementsKeepTheirSignature(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	h := testRouteHint(now)
	raw, err := routeAnnounceSigningBytes(RouteAnnounceRequest{Hint: h, TS: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "layer_") || strings.Contains(string(RoutePossessionContext(h)), "layer_") {
		t.Fatalf("signed bytes name layers: %s", raw)
	}
	withdraw, err := SignRouteWithdraw(testMan(), "stage-0", testKey(t), now)
	if err != nil {
		t.Fatal(err)
	}
	if raw, err = routeWithdrawSigningBytes(withdraw); err != nil || strings.Contains(string(raw), "serving") {
		t.Fatalf("withdrawal bytes = %s err=%v", raw, err)
	}

	h.Stage, h.LayerStart, h.LayerEnd = ChainStageID, 0, 18
	if ctx := string(RoutePossessionContext(h)); !strings.Contains(ctx, `"layer_end":18`) {
		t.Fatalf("possession context lacks the run: %s", ctx)
	}
	raw, err = routeAnnounceSigningBytes(RouteAnnounceRequest{Hint: h, TS: now.Unix()})
	if err != nil || !strings.Contains(string(raw), `"layer_end":18`) {
		t.Fatalf("signed bytes = %s err=%v", raw, err)
	}
}

func TestServingIsSigned(t *testing.T) {
	now := time.Now()
	req, err := SignRouteWithdrawServing(testMan(), ChainStageID, testKey(t), now)
	if err != nil || !req.Serving || VerifyRouteWithdraw(req, now) != nil {
		t.Fatalf("serving withdrawal = %+v err=%v", req, err)
	}
	req.Serving = false
	if VerifyRouteWithdraw(req, now) == nil {
		t.Fatal("accepted a changed serving field")
	}
}

func TestChainHintNeedsAValidRun(t *testing.T) {
	c := newChainTest(t)
	other := c.hint(0, 18)
	other.Manifest = "man:" + strings.Repeat("b", 64)
	onOtherStage := c.hint(0, 18)
	onOtherStage.Stage = "stage-0"
	for name, h := range map[string]RouteHint{
		"no run":            c.hint(0, 0),
		"empty run":         c.hint(5, 5),
		"reversed run":      c.hint(9, 5),
		"past the end":      c.hint(30, 37),
		"far past the end":  c.hint(1, 1<<32-1),
		"whole model":       c.hint(0, 36),
		"unknown manifest":  other,
		"layers, not chain": onOtherStage,
	} {
		t.Run(name, func(t *testing.T) {
			c.wantStatus("/v0/routes/announce", signAnnounceUnchecked(t, h, testKey(t), c.now), http.StatusBadRequest)
		})
	}
	c.list(testKey(t), 0, 35)
}

// Requests from donors that do not send their disk space stay valid.
func TestAssignTakesTheDiskIntoAccountWhenSent(t *testing.T) {
	c := newChainTest(t)
	m := testChainModel()
	m.Table, m.TableBytes = &chainplan.Table{Layer: 1}, 20<<30
	c.tr.SetChainModels([]chainplan.Model{m})
	if raw, err := assignSigningBytes(testAssignRequest()); err != nil || strings.Contains(string(raw), "disk") {
		t.Fatalf("signed %s, %v", raw, err)
	}
	req := testAssignRequest()
	req.DiskBytes = 10 * AssignDiskStep
	for range 3 {
		if got := c.assign(testKey(t), req); got.Run == nil || got.Run.LayerStart < 2 {
			t.Fatalf("with 10 GiB of disk: %+v", got.Run)
		}
	}
	// The gap that leaves goes to a donor that is not short of disk.
	if got := c.assign(testKey(t), testAssignRequest()); got.Run == nil || got.Run.LayerStart != 0 {
		t.Fatalf("without a disk size: %+v", got.Run)
	}
	forged := signAssignUnchecked(t, req, testKey(t), c.now)
	forged.DiskBytes += AssignDiskStep
	c.wantStatus("/v0/assign", forged, http.StatusBadRequest)
}

func TestAssignRefusesBadSignatureAndOddMemory(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	forged := signAssignUnchecked(t, testAssignRequest(), key, c.now)
	forged.MemoryBytes += assignMemoryStep
	c.wantStatus("/v0/assign", forged, http.StatusBadRequest)
	c.wantStatus("/v0/assign", signAssignUnchecked(t, testAssignRequest(), key, c.now.Add(-16*time.Minute)), http.StatusBadRequest)

	for name, change := range map[string]func(*AssignRequest){
		"odd memory":           func(r *AssignRequest) { r.MemoryBytes++ },
		"no memory":            func(r *AssignRequest) { r.MemoryBytes = 0 },
		"too much memory":      func(r *AssignRequest) { r.MemoryBytes = maxAssignMemory + assignMemoryStep },
		"odd disk":             func(r *AssignRequest) { r.DiskBytes = AssignDiskStep + 1 },
		"too much disk":        func(r *AssignRequest) { r.DiskBytes = maxAssignDisk + AssignDiskStep },
		"unknown resource":     func(r *AssignRequest) { r.Resource = "tpu" },
		"long runtime":         func(r *AssignRequest) { r.Runtime = strings.Repeat("a", 65) },
		"runtime characters":   func(r *AssignRequest) { r.Runtime = "v1\n" },
		"held manifest":        func(r *AssignRequest) { r.Held = &AssignRun{Manifest: "x", LayerEnd: 5} },
		"empty held run":       func(r *AssignRequest) { r.Held = &AssignRun{testMan(), 5, 5} },
		"held run past end":    func(r *AssignRequest) { r.Held = &AssignRun{testMan(), 30, 37} },
		"held run far too big": func(r *AssignRequest) { r.Held = &AssignRun{testMan(), 1, 1<<32 - 1} },
	} {
		t.Run(name, func(t *testing.T) {
			req := testAssignRequest()
			change(&req)
			c.wantStatus("/v0/assign", signAssignUnchecked(t, req, testKey(t), c.now), http.StatusBadRequest)
		})
	}
	if len(c.tr.donors) != 0 {
		t.Fatalf("refused requests left %d records", len(c.tr.donors))
	}
}

func TestAssignReasons(t *testing.T) {
	c := newChainTest(t)
	req := testAssignRequest()
	req.MemoryBytes = assignMemoryStep
	if got := c.assign(testKey(t), req); got.Reason != string(chainplan.TooSmall) {
		t.Fatalf("small donor = %+v", got)
	}
	c.tr.SetChainModels(nil)
	if got := c.assign(testKey(t), testAssignRequest()); got.Reason != string(chainplan.NoNeed) {
		t.Fatalf("without models = %+v", got)
	}
}

func TestAssignIgnoresAHeldRunOfAnotherModel(t *testing.T) {
	c := newChainTest(t)
	req := testAssignRequest()
	req.Held = &AssignRun{"man:" + strings.Repeat("b", 64), 0, 90}
	if got := c.assignRun(testKey(t), req); got.Manifest != testMan() {
		t.Fatalf("run = %+v", got)
	}
}

func TestTwoJoinersGetDifferentRuns(t *testing.T) {
	c := newChainTest(t)
	a, b := c.assignRun(testKey(t), testAssignRequest()), c.assignRun(testKey(t), testAssignRequest())
	if a == b {
		t.Fatalf("both got %+v", a)
	}
}

func TestSimultaneousJoinersFillEveryLayerTwice(t *testing.T) {
	c := newChainTest(t)
	const n = 4
	type result struct {
		resp AssignResponse
		err  error
	}
	results := make(chan result, n)
	for range n {
		req, err := SignAssign(testAssignRequest(), testKey(t), c.now)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			resp, err := c.cli.Assign(context.Background(), req)
			results <- result{resp, err}
		}()
	}
	var got []result
	for range n {
		got = append(got, <-results)
	}
	depth := make([]int, testChainModel().Layers)
	for _, r := range got {
		if r.err != nil || r.resp.Run == nil {
			t.Fatalf("assign = %+v err=%v", r.resp, r.err)
		}
		for i := r.resp.Run.LayerStart; i < r.resp.Run.LayerEnd; i++ {
			depth[i]++
		}
	}
	if slices.Min(depth) != 2 {
		t.Fatalf("donors per layer: %v", depth)
	}
}

func TestPromiseExpiresAfterAnHour(t *testing.T) {
	c := newChainTest(t)
	first := c.assignRun(testKey(t), testAssignRequest())
	c.now = c.now.Add(time.Hour - time.Second)
	if got := c.capacity().Donors; got.Fetching != 1 {
		t.Fatalf("within the hour: %+v", got)
	}
	c.now = c.now.Add(time.Second)
	if got := c.capacity().Donors; got != (CapacityDonors{}) {
		t.Fatalf("after the hour: %+v", got)
	}
	if again := c.assignRun(testKey(t), testAssignRequest()); again != first {
		t.Fatalf("expired promise still counts: got %+v, want %+v", again, first)
	}
}

func TestRestartedTrackerKeepsAHeldRun(t *testing.T) {
	c := newChainTest(t)
	c.assignRun(testKey(t), testAssignRequest())
	key := testKey(t)
	held := c.assignRun(key, testAssignRequest())
	c.restart()
	req := testAssignRequest()
	req.Held = &held
	if got := c.assignRun(key, req); got != held {
		t.Fatalf("got %+v, want %+v", got, held)
	}
}

func TestListedDonorAskingAgainStaysHelping(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	run := c.assignRun(key, testAssignRequest())
	c.list(key, run.LayerStart, run.LayerEnd)
	for name, held := range map[string]*AssignRun{"held": &run, "nothing held": nil} {
		req := testAssignRequest()
		req.Held = held
		if got := c.assignRun(key, req); got != run {
			t.Fatalf("%s: got %+v, want %+v", name, got, run)
		}
		if got := c.capacity().Donors; got != (CapacityDonors{Helping: 1}) {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	// No promise was kept, so nothing remains but the request itself.
	c.now = c.now.Add(chainTTL + time.Second)
	if got := c.capacity().Donors; got != (CapacityDonors{Waiting: 1}) {
		t.Fatalf("after expiry: %+v", got)
	}
}

func TestBusyDonorAskingAgainStaysBusy(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	c.list(key, 0, 18)
	c.withdraw(key, true)
	if got := c.assignRun(key, testAssignRequest()); got != (AssignRun{testMan(), 0, 18}) {
		t.Fatalf("run = %+v", got)
	}
	if got := c.capacity().Donors; got != (CapacityDonors{Busy: 1}) {
		t.Fatalf("donors = %+v", got)
	}
	c.now = c.now.Add(busyTTL)
	if got := c.capacity().Donors; got != (CapacityDonors{Waiting: 1}) {
		t.Fatalf("after 15 minutes: %+v", got)
	}
}

func TestFetchingDonorKeepsItsPromise(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	run := c.assignRun(key, testAssignRequest())
	c.list(testKey(t), run.LayerStart, run.LayerEnd)
	if got := c.assignRun(key, testAssignRequest()); got != run {
		t.Fatalf("got %+v, want %+v", got, run)
	}
	// A smaller share replaces it.
	req := testAssignRequest()
	req.MemoryBytes = halfMemory / 2
	smaller := c.assignRun(key, req)
	if smaller == run {
		t.Fatal("kept a run that no longer fits")
	}
	if got := c.tr.donors[identity.NodeID(key.Public().(ed25519.PublicKey))].promise.run; got != (chainplan.Run{
		Manifest: smaller.Manifest, Start: int(smaller.LayerStart), End: int(smaller.LayerEnd),
	}) {
		t.Fatalf("promise = %+v, want %+v", got, smaller)
	}
	// None at all ends it.
	req.MemoryBytes = assignMemoryStep
	c.assign(key, req)
	if got := c.capacity().Donors; got != (CapacityDonors{Helping: 1, Waiting: 1}) {
		t.Fatalf("donors = %+v", got)
	}
}

// Three donors share a run and nobody holds the last layers: one moves, and
// its promise keeps the next from moving too, also while it renews its old run.
func TestOnlyOneListedDonorMovesToAGap(t *testing.T) {
	c := newChainTest(t)
	keys := []ed25519.PrivateKey{testKey(t), testKey(t), testKey(t)}
	for _, k := range keys {
		c.list(k, 0, 19)
	}
	held := AssignRun{testMan(), 0, 19}
	req := testAssignRequest()
	req.Held = &held
	moved := c.assignRun(keys[0], req)
	if moved == held {
		t.Fatal("no donor moved to the gap")
	}
	if got := c.capacity(); got.Donors != (CapacityDonors{Helping: 3}) || got.Models[0].Covered != 19 {
		t.Fatalf("capacity = %+v", got)
	}
	c.list(keys[0], 0, 19)
	// The rest of the gap is filled by a donor nobody lists yet.
	c.assignRun(testKey(t), testAssignRequest())
	if got := c.assignRun(keys[1], req); got != held {
		t.Fatalf("second donor moved to %+v", got)
	}
	// Announcing the promised run ends the promise.
	c.list(keys[0], moved.LayerStart, moved.LayerEnd)
	if got := c.tr.donors[identity.NodeID(keys[0].Public().(ed25519.PublicKey))].promise; got != (donorRun{}) {
		t.Fatalf("promise = %+v", got)
	}
}

func TestDonorRecordsAreCapped(t *testing.T) {
	c := newChainTest(t)
	c.tr.maxDonors, c.tr.reservedDonors = 2, 0
	known := testKey(t)
	c.assignRun(known, testAssignRequest())
	c.assignRun(testKey(t), testAssignRequest())
	fresh, err := SignAssign(testAssignRequest(), testKey(t), c.now)
	if err != nil {
		t.Fatal(err)
	}
	c.wantStatus("/v0/assign", fresh, http.StatusTooManyRequests)
	c.assignRun(known, testAssignRequest())

	// Announcements and withdrawals that cannot be remembered are refused.
	unknown := testKey(t)
	c.wantStatus("/v0/routes/announce", c.signAnnounce(unknown, c.hint(0, 18)), http.StatusTooManyRequests)
	c.wantStatus("/v0/routes/withdraw", c.signWithdraw(unknown, true), http.StatusTooManyRequests)
	c.list(known, 0, 18)
	c.withdraw(known, true)
	if len(c.tr.donors) != 2 {
		t.Fatalf("%d records", len(c.tr.donors))
	}

	// Dead records make room.
	c.now = c.now.Add(time.Hour)
	c.assignRun(testKey(t), testAssignRequest())
	if len(c.tr.donors) != 1 {
		t.Fatalf("%d records after pruning", len(c.tr.donors))
	}
}

func TestAssignIsRateLimited(t *testing.T) {
	c := newChainTest(t)
	c.tr.announceBurst = 1
	key := testKey(t)
	c.assignRun(key, testAssignRequest())
	again, err := SignAssign(testAssignRequest(), key, c.now)
	if err != nil {
		t.Fatal(err)
	}
	c.wantStatus("/v0/assign", again, http.StatusTooManyRequests)
}

// maintainerHint certifies key with signer and proves possession.
func (c *chainTest) maintainerHint(signer *provenance.Signer, key ed25519.PrivateKey, start, end uint32) RouteHint {
	c.t.Helper()
	pub := key.Public().(ed25519.PublicKey)
	h := c.hint(start, end)
	h.DonorID = identity.NodeID(pub)
	_, _, h.OperatorCert = testOperatorCert(c.t, signer, pub, c.now, fmt.Sprintf("chain-%d-%d", start, end), c.now.Add(-time.Minute), c.now.Add(time.Hour))
	proof, err := rolecert.SignPossession(key, RoutePossessionContext(h))
	if err != nil {
		c.t.Fatal(err)
	}
	h.OperatorPossession = base64.StdEncoding.EncodeToString(proof)
	return h
}

func TestOnlyAVerifiedMaintainerIsOne(t *testing.T) {
	c := newChainTest(t)
	signer, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := rolecert.NewRouteVerifier([]rolecert.Root{{Name: "project", Project: true, Keys: signer.Keys()}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, trusted := range []bool{false, true} {
		c.restart()
		if trusted {
			c.tr.SetOperatorVerifier(verifier)
		}
		key := testKey(t)
		if err := c.announce(key, c.maintainerHint(signer, key, 0, 18)); err != nil {
			t.Fatal(err)
		}
		// The flag outlives the listing while the donor serves.
		for _, serving := range []bool{false, true} {
			if serving {
				c.withdraw(key, true)
			}
			c.tr.mu.Lock()
			donors := c.tr.chainDonorsLocked(c.now)
			c.tr.mu.Unlock()
			if len(donors) != 1 || donors[0].maintainer != trusted {
				t.Fatalf("trusted=%v serving=%v: donors = %+v", trusted, serving, donors)
			}
		}
		if got := c.capacity().Models[0].Covered; got != 18 {
			t.Fatalf("trusted=%v: covered = %d", trusted, got)
		}
		whole := testKey(t)
		if err := c.announce(whole, c.maintainerHint(signer, whole, 0, 36)); err == nil {
			t.Fatal("a maintainer listed the whole model")
		}
	}
}

func TestAskingAgainDoesNotRenewAPromise(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	first := c.assignRun(key, testAssignRequest())
	for asked := 30 * time.Minute; asked <= 3*time.Hour; asked += 30 * time.Minute {
		c.now = c.now.Add(30 * time.Minute)
		if got := c.assignRun(key, testAssignRequest()); got != first {
			t.Fatalf("after %v: got %+v, want %+v", asked, got, first)
		}
		want := CapacityDonors{Waiting: 1}
		if asked < time.Hour {
			want = CapacityDonors{Fetching: 1}
		}
		if got := c.capacity().Donors; got != want {
			t.Fatalf("after %v: %+v, want %+v", asked, got, want)
		}
	}
	if got := c.assignRun(testKey(t), testAssignRequest()); got != first {
		t.Fatalf("second donor got %+v, want the gap %+v", got, first)
	}
}

func TestNoRunInBetweenDoesNotRenewAPromise(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	first := c.assignRun(key, testAssignRequest())
	small := testAssignRequest()
	small.MemoryBytes = assignMemoryStep
	for range 2 {
		c.now = c.now.Add(30 * time.Minute)
		c.assign(key, small)
		if got := c.capacity().Donors; got != (CapacityDonors{Waiting: 1}) {
			t.Fatalf("without a run: %+v", got)
		}
		if got := c.assignRun(key, testAssignRequest()); got != first {
			t.Fatalf("got %+v, want %+v", got, first)
		}
	}
	if got := c.capacity().Donors; got != (CapacityDonors{Waiting: 1}) {
		t.Fatalf("after the hour: %+v", got)
	}
}

func TestDonorBackAfterAPauseGetsANewPromise(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	c.assignRun(key, testAssignRequest())
	c.now = c.now.Add(50 * time.Minute)
	c.list(key, 0, 5) // keeps the record
	c.now = c.now.Add(11 * time.Minute)
	req := testAssignRequest()
	c.assignRun(key, req)
	if got := c.capacity().Donors; got != (CapacityDonors{Fetching: 1}) {
		t.Fatalf("donors = %+v", got)
	}
}

func TestRefusedMoveStopsHidingTheGap(t *testing.T) {
	c := newChainTest(t)
	keys := []ed25519.PrivateKey{testKey(t), testKey(t), testKey(t)}
	held := AssignRun{testMan(), 0, 19}
	req := testAssignRequest()
	req.Held = &held
	var gap AssignRun
	for asked := time.Duration(0); asked <= 3*time.Hour; asked += 30 * time.Minute {
		for _, k := range keys {
			c.list(k, 0, 19)
		}
		got := c.assignRun(keys[0], req)
		if asked == 0 {
			gap = got
		}
		if got == held || got != gap {
			t.Fatalf("after %v: got %+v, want %+v", asked, got, gap)
		}
		if asked < time.Hour {
			if got := c.assignRun(keys[1], req); got != held {
				t.Fatalf("after %v: second donor moved to %+v", asked, got)
			}
		}
		c.now = c.now.Add(30 * time.Minute)
	}
	for _, k := range keys {
		c.list(k, 0, 19)
	}
	if got := c.assignRun(keys[1], req); got != gap {
		t.Fatalf("second donor got %+v, want the gap %+v", got, gap)
	}
}

func TestLateRenewalLeavesTheDonorBusy(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	c.list(key, 0, 18)
	late := c.signAnnounce(key, c.hint(0, 18))
	withdrawal := c.signWithdraw(key, true)
	c.wantStatus("/v0/routes/withdraw", withdrawal, http.StatusOK)
	c.wantStatus("/v0/routes/announce", late, http.StatusConflict)
	c.wantStatus("/v0/routes/withdraw", withdrawal, http.StatusOK)
	if got := c.capacity().Donors; got != (CapacityDonors{Busy: 1}) {
		t.Fatalf("donors = %+v", got)
	}
	// The same second is not newer.
	same, err := SignRouteAnnounce(c.hint(0, 18), key, time.Unix(withdrawal.TS, 0))
	if err != nil {
		t.Fatal(err)
	}
	c.wantStatus("/v0/routes/announce", same, http.StatusConflict)
	// A late withdrawal does not end a newer listing.
	old := c.signWithdraw(key, false)
	c.list(key, 0, 18)
	c.wantStatus("/v0/routes/withdraw", old, http.StatusConflict)
	if got := c.capacity().Donors; got != (CapacityDonors{Helping: 1}) {
		t.Fatalf("donors = %+v", got)
	}
}

func TestReplayAfterExpiryDoesNotRelist(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	h := c.hint(0, 18)
	older := c.signAnnounce(key, h)
	c.wantStatus("/v0/routes/announce", older, http.StatusOK)
	// Signed by a clock 10 minutes fast, so it stays acceptable for 25.
	start := c.now
	last, err := SignRouteAnnounce(h, key, start.Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	c.wantStatus("/v0/routes/announce", last, http.StatusOK)
	for _, step := range []struct {
		after       time.Duration
		older, last int
	}{
		{46 * time.Second, http.StatusConflict, http.StatusOK},
		{25 * time.Minute, http.StatusBadRequest, http.StatusOK},
		{25*time.Minute + time.Second, http.StatusBadRequest, http.StatusBadRequest},
	} {
		c.now = start.Add(step.after)
		c.capacity() // prunes
		c.wantStatus("/v0/routes/announce", older, step.older)
		c.wantStatus("/v0/routes/announce", last, step.last)
		if got := c.capacity(); got.Donors != (CapacityDonors{}) || got.Models[0].Covered != 0 {
			t.Fatalf("after %v: %+v", step.after, got)
		}
	}
	if len(c.tr.donors) != 0 {
		t.Fatalf("%d records left", len(c.tr.donors))
	}
}

func TestReplaysDoNotUseTheDonorsRateLimit(t *testing.T) {
	c := newChainTest(t)
	c.tr.announceBurst = 3
	key := testKey(t)
	older, last := c.signAnnounce(key, c.hint(0, 18)), c.signAnnounce(key, c.hint(0, 18))
	c.wantStatus("/v0/routes/announce", older, http.StatusOK)
	c.wantStatus("/v0/routes/announce", last, http.StatusOK)
	for range 10 {
		c.wantStatus("/v0/routes/announce", older, http.StatusConflict)
		c.wantStatus("/v0/routes/announce", last, http.StatusOK)
	}
	c.list(key, 0, 18)
}

func TestRefusedAnnouncementIsNotRemembered(t *testing.T) {
	c := newChainTest(t)
	c.tr.announceBurst = 1
	key := testKey(t)
	c.list(key, 0, 18)
	next := c.signAnnounce(key, c.hint(0, 18))
	c.wantStatus("/v0/routes/announce", next, http.StatusTooManyRequests)
	c.now = c.now.Add(10 * time.Second)
	c.wantStatus("/v0/routes/announce", next, http.StatusOK)
	c.now = c.now.Add(chainTTL)
	if got := c.capacity().Donors; got.Helping != 1 {
		t.Fatalf("the retry was not accepted: %+v", got)
	}
}

func TestExactRepeatDoesNotExtendAListing(t *testing.T) {
	c := newChainTest(t)
	req := c.signAnnounce(testKey(t), c.hint(0, 18))
	c.wantStatus("/v0/routes/announce", req, http.StatusOK)
	c.now = c.now.Add(30 * time.Second)
	c.wantStatus("/v0/routes/announce", req, http.StatusOK)
	c.now = c.now.Add(16 * time.Second)
	if got := c.capacity().Donors; got != (CapacityDonors{}) {
		t.Fatalf("donors = %+v", got)
	}
}

// slowBody moves the clock when the handler starts to read it.
type slowBody struct {
	io.Reader
	read func()
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.read != nil {
		b.read()
		b.read = nil
	}
	return b.Reader.Read(p)
}

func TestTimestampsAreCheckedAfterTheBodyArrives(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	for _, path := range []string{"/v0/assign", "/v0/routes/announce", "/v0/routes/withdraw"} {
		var v any
		switch path {
		case "/v0/assign":
			v = signAssignUnchecked(t, testAssignRequest(), key, c.now)
		case "/v0/routes/announce":
			v = c.signAnnounce(key, c.hint(0, 18))
		default:
			v = c.signWithdraw(key, false)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		body := &slowBody{bytes.NewReader(raw), func() { c.now = c.now.Add(16 * time.Minute) }}
		w := httptest.NewRecorder()
		c.tr.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, body))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d", path, w.Code)
		}
	}
}
