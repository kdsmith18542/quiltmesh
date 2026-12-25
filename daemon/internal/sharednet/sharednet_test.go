package sharednet

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	netManifest = "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	netReq      = "req-0123456789abcdef"
	netSession  = "session-0123456789abcd"
	netTicket   = "relay-ticket-0123456789"
	netLease    = "lease-0123456789abcdef"
	netHash     = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type recordedRequest struct {
	method string
	path   string
	role   string
	body   []byte
}

type recordingHandler struct {
	next     http.Handler
	mu       sync.Mutex
	requests []recordedRequest
	tamper   atomic.Bool
}

func (h *recordingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body []byte
	if r.Method == http.MethodPost {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if h.tamper.Load() && len(body) > 300 && len(body) >= 26 && body[0] == 1 {
			body = append([]byte(nil), body...)
			body[len(body)-1] ^= 0xff
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
	}
	h.mu.Lock()
	h.requests = append(h.requests, recordedRequest{
		method: r.Method, path: r.URL.Path, role: r.Header.Get(HeaderRole), body: append([]byte(nil), body...),
	})
	h.mu.Unlock()
	h.next.ServeHTTP(w, r)
}

func (h *recordingHandler) snapshot() []recordedRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]recordedRequest, len(h.requests))
	copy(out, h.requests)
	return out
}

func openPeerPair(t *testing.T, relayURL string, client *http.Client, mode sharedflow.Mode) (*Peer, *Peer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type result struct {
		peer *Peer
		err  error
	}
	ch := make(chan result, 2)
	for _, role := range []relaywire.Role{relaywire.RoleRequester, relaywire.RoleDonor} {
		go func(role relaywire.Role) {
			p, err := OpenPeer(ctx, PeerConfig{
				RelayURL: relayURL, RelayTicket: netTicket, SessionID: netSession,
				Role: role, Mode: mode, HTTP: client, Wait: 50 * time.Millisecond,
				IdentityKey: donorSide(role), PeerID: requesterSide(role),
			})
			ch <- result{peer: p, err: err}
		}(role)
	}
	var peers []*Peer
	for i := 0; i < 2; i++ {
		res := <-ch
		if res.err != nil {
			t.Fatalf("OpenPeer: %v", res.err)
		}
		peers = append(peers, res.peer)
	}
	var req, donor *Peer
	for _, p := range peers {
		if p.Role() == relaywire.RoleRequester {
			req = p
		} else {
			donor = p
		}
	}
	if req == nil || donor == nil {
		t.Fatalf("peers = %+v", peers)
	}
	return req, donor
}

func TestP4P5LoopbackTLSRelayOnlyEncryptedPeersAndCanary(t *testing.T) {
	relay := NewRelay(RelayConfig{MaxWait: 100 * time.Millisecond})
	wrap := &recordingHandler{next: relay.Handler()}
	ts := httptest.NewTLSServer(wrap)
	defer ts.Close()
	defer relay.Close()
	req, donor := openPeerPair(t, ts.URL, ts.Client(), sharedflow.ModeWhole)
	defer req.Close()
	defer donor.Close()

	offer := &sharedproto.Message{
		Type: sharedproto.TypeGenOffer, Man: netManifest, Req: netReq, MaxTokens: 32, MaxContext: 1024,
		DeadlineMs: 1000, Session: netSession, RelayTicket: netTicket,
		Sampling: sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7},
	}
	if err := req.SendMessage(context.Background(), offer); err != nil {
		t.Fatal(err)
	}
	got, err := donor.RecvMessage(context.Background())
	if err != nil || got.Type != sharedproto.TypeGenOffer || got.Man != netManifest {
		t.Fatalf("offer recv = %+v err=%v", got, err)
	}
	accept := &sharedproto.Message{
		Type: sharedproto.TypeGenAccept, Lease: netLease, MaxTokens: 32, ContextLen: 1024,
		Budget: sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}, DonorCapsClass: "cpu-small",
		ExpiresMs: 2000, SamplingEcho: offer.Sampling,
	}
	if err := donor.SendMessage(context.Background(), accept); err != nil {
		t.Fatal(err)
	}
	if got, err := req.RecvMessage(context.Background()); err != nil || got.Lease != netLease {
		t.Fatalf("accept recv = %+v err=%v", got, err)
	}
	canaryToken := uint64(0xC0FFEE11)
	input := &sharedproto.Message{Type: sharedproto.TypeGenInput, Lease: netLease, Tokens: []uint64{1, canaryToken}, TemplateHash: netHash}
	if err := req.SendMessage(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if _, err := donor.RecvMessage(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := &sharedproto.Message{
		Type: sharedproto.TypeGenOutput, Lease: netLease,
		StepRange: sharedproto.StepRange{From: 0, To: 2}, Tokens: []uint64{10, 11}, Done: true, OutLen: 2,
	}
	if err := donor.SendMessage(context.Background(), out); err != nil {
		t.Fatal(err)
	}
	gotOut, err := req.RecvMessage(context.Background())
	if err != nil || !gotOut.Done || len(gotOut.Tokens) != 2 {
		t.Fatalf("output recv = %+v err=%v", gotOut, err)
	}
	if req.State().Phase != sharedflow.PhaseCompleted || donor.State().Phase != sharedflow.PhaseCompleted {
		t.Fatalf("states = %+v / %+v", req.State(), donor.State())
	}
	// Relay logs/observations are metadata only to the relay handler; it only
	// sees opaque bodies over the real loopback TLS socket. No plaintext
	// protocol type, manifest digest or token bytes appear in any relayed body.
	reqs := wrap.snapshot()
	if len(reqs) < 8 {
		t.Fatalf("expected relay request round trips, got %d", len(reqs))
	}
	sawRequester, sawDonor := false, false
	encryptedFrames := 0
	for _, rec := range reqs {
		if rec.path != RelayPath {
			t.Fatalf("unexpected path %q", rec.path)
		}
		if rec.role == string(relaywire.RoleRequester) {
			sawRequester = true
		}
		if rec.role == string(relaywire.RoleDonor) {
			sawDonor = true
		}
		if rec.method == http.MethodPost && len(rec.body) >= 282 && rec.body[0] == 1 {
			encryptedFrames++
			bucket := uint64(len(rec.body) - 26)
			valid := false
			for _, b := range sharedflow.WireBuckets {
				if bucket == b {
					valid = true
					break
				}
			}
			if !valid {
				t.Fatalf("encrypted relay frame length %d is not bucket+26", len(rec.body))
			}
		}
		for _, needle := range [][]byte{
			[]byte("gen_offer"), []byte("gen_accept"), []byte("gen_input"), []byte("gen_output"),
			[]byte(netManifest), []byte("c0ffee11"), []byte{0xc0, 0xff, 0xee, 0x11},
		} {
			if bytes.Contains(rec.body, needle) {
				t.Fatalf("relay-visible body leaked plaintext %q", needle)
			}
		}
	}
	if !sawRequester || !sawDonor || encryptedFrames < 3 {
		t.Fatalf("relay saw requester=%v donor=%v encrypted_frames=%d", sawRequester, sawDonor, encryptedFrames)
	}
}

func TestP4RelayTamperFailsClosedOverTLS(t *testing.T) {
	relay := NewRelay(RelayConfig{MaxWait: 100 * time.Millisecond})
	wrap := &recordingHandler{next: relay.Handler()}
	ts := httptest.NewTLSServer(wrap)
	defer ts.Close()
	defer relay.Close()
	req, donor := openPeerPair(t, ts.URL, ts.Client(), sharedflow.ModeWhole)
	defer req.Close()
	defer donor.Close()
	wrap.tamper.Store(true)
	offer := &sharedproto.Message{
		Type: sharedproto.TypeGenOffer, Man: netManifest, Req: netReq, MaxTokens: 32, MaxContext: 1024,
		DeadlineMs: 1000, Session: netSession, RelayTicket: netTicket,
		Sampling: sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7},
	}
	if err := req.SendMessage(context.Background(), offer); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := donor.RecvMessage(ctx); err == nil {
		t.Fatal("tampered relay frame was accepted")
	}
}

func TestRelayRejectsPlainHTTPBadHeadersAndOversize(t *testing.T) {
	// Plain HTTP and non-relay schemes are refused before any network use.
	if _, err := NewEndpoint(EndpointConfig{
		RelayURL: "http://127.0.0.1:1", RelayTicket: netTicket, SessionID: netSession, Role: relaywire.RoleRequester,
	}); !errors.Is(err, ErrNotRelayOnly) {
		t.Fatalf("plain http endpoint error = %v", err)
	}
	if _, err := NewEndpoint(EndpointConfig{
		RelayURL: "wss://relay.example:443", RelayTicket: netTicket, SessionID: netSession, Role: relaywire.RoleRequester,
	}); !errors.Is(err, ErrNotRelayOnly) {
		t.Fatalf("wss endpoint error = %v", err)
	}
	for _, cfg := range []EndpointConfig{
		{RelayURL: "https://relay.example", RelayTicket: "", SessionID: netSession, Role: relaywire.RoleRequester},
		{RelayURL: "https://relay.example", RelayTicket: netTicket, SessionID: "bad", Role: relaywire.RoleRequester},
		{RelayURL: "https://relay.example", RelayTicket: netTicket, SessionID: netSession, Role: "other"},
	} {
		if _, err := NewEndpoint(cfg); err == nil {
			t.Fatalf("accepted invalid endpoint config %+v", cfg)
		}
	}
	relay := NewRelay(RelayConfig{MaxWait: 50 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	// Missing/incorrect headers and content types.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+RelayPath, strings.NewReader("frame"))
	resp, err := ts.Client().Do(req)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing headers = %v err=%v", resp, err)
	}
	resp.Body.Close()
	req, _ = http.NewRequest(http.MethodPost, ts.URL+RelayPath, strings.NewReader("frame"))
	req.Header.Set(HeaderTicket, netTicket)
	req.Header.Set(HeaderSession, netSession)
	req.Header.Set(HeaderRole, string(relaywire.RoleRequester))
	req.Header.Set("Content-Type", "text/plain")
	resp, err = ts.Client().Do(req)
	if err != nil || resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("bad content type = %v err=%v", resp, err)
	}
	resp.Body.Close()
	// Oversized frame.
	big := bytes.Repeat([]byte{1}, relaywire.MaxFrameBytes+1)
	req, _ = http.NewRequest(http.MethodPost, ts.URL+RelayPath, bytes.NewReader(big))
	req.Header.Set(HeaderTicket, netTicket)
	req.Header.Set(HeaderSession, netSession)
	req.Header.Set(HeaderRole, string(relaywire.RoleRequester))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err = ts.Client().Do(req)
	if err != nil || resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize frame = %v err=%v", resp, err)
	}
	resp.Body.Close()
	// Queue bounds reject excess frames with 429 without persisting content.
	small := NewRelay(RelayConfig{MaxFrames: 1, MaxWait: 50 * time.Millisecond})
	sts := httptest.NewTLSServer(small.Handler())
	defer sts.Close()
	defer small.Close()
	post := func(frame []byte) *http.Response {
		r, _ := http.NewRequest(http.MethodPost, sts.URL+RelayPath, bytes.NewReader(frame))
		r.Header.Set(HeaderTicket, netTicket)
		r.Header.Set(HeaderSession, netSession)
		r.Header.Set(HeaderRole, string(relaywire.RoleRequester))
		r.Header.Set("Content-Type", "application/octet-stream")
		resp, err := sts.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := post([]byte{1, 2, 3}); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first post = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	if resp := post([]byte{4, 5, 6}); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("queue full post = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	if small.Sessions() != 1 {
		t.Fatalf("sessions = %d", small.Sessions())
	}
}
