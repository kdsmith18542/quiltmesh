package infer

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

type relayBodyRecorder struct {
	next http.Handler
	mu   sync.Mutex
	body [][]byte
}

func (h *relayBodyRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		raw, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.body = append(h.body, append([]byte(nil), raw...))
		h.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(raw))
	}
	h.next.ServeHTTP(w, r)
}

func (h *relayBodyRecorder) bodies() [][]byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([][]byte, len(h.body))
	copy(out, h.body)
	return out
}

func openInferNetPeers(t *testing.T, relayURL string, client *http.Client, mode sharedflow.Mode, sessionID, ticket string) (*sharednet.Peer, *sharednet.Peer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type result struct {
		peer *sharednet.Peer
		err  error
	}
	ch := make(chan result, 2)
	for _, role := range []relaywire.Role{relaywire.RoleRequester, relaywire.RoleDonor} {
		go func(role relaywire.Role) {
			p, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
				RelayURL: relayURL, RelayTicket: ticket, SessionID: sessionID,
				Role: role, Mode: mode, HTTP: client, Wait: 50 * time.Millisecond,
				IdentityKey: donorSide(role), PeerID: requesterSide(role),
			})
			ch <- result{peer: p, err: err}
		}(role)
	}
	var peers []*sharednet.Peer
	for i := 0; i < 2; i++ {
		res := <-ch
		if res.err != nil {
			t.Fatalf("OpenPeer: %v", res.err)
		}
		peers = append(peers, res.peer)
	}
	var req, donor *sharednet.Peer
	for _, p := range peers {
		if p.Role() == relaywire.RoleRequester {
			req = p
		} else {
			donor = p
		}
	}
	if req == nil || donor == nil {
		t.Fatalf("missing peers: %+v", peers)
	}
	return req, donor
}

// TestP4P5LoopbackTLSDaemonInferExecutorNetworkSession exercises the real
// llama-server supervisor path through sharednet TLS relay transport and
// sharednode requester/donor drivers in separate goroutines. It is loopback
// network evidence, not separate-host packet capture.
func TestP4P5LoopbackTLSDaemonInferExecutorNetworkSession(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	f := newSharedFixture(t, "1", nil)
	f.spec.Request.MaxOutputTokens = 32
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	rec := &relayBodyRecorder{next: relay.Handler()}
	ts := httptest.NewTLSServer(rec)
	defer ts.Close()
	defer relay.Close()
	const (
		manifest = "man:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		tmplHash = "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
		session  = "session-infer-0001"
		ticket   = "relay-ticket-infer-0001"
	)
	reqPeer, donorPeer := openInferNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, session, ticket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	promptCanary := "QM-NETWORK-TOKEN-PROMPT-77aa"
	inputTokens := encodeFakeTokens(promptCanary)
	donorCh := make(chan error, 1)
	go func() {
		_, err := sharednode.ServeWholeDonor(context.Background(), donorPeer, sharednode.WholeDonor{
			Manifest: manifest,
			Admit: func(offer *sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
				if offer.Man != manifest || offer.MaxTokens < 32 {
					return nil, sharedproto.ErrCodeUnsupportedModel
				}
				return &sharednode.DonorGrant{LeaseID: f.lease.ID, MaxTokens: 32, ContextLen: 1024}, ""
			},
			Execute: sharednode.TokenExecutorFunc(func(ctx context.Context, lease string, tokens []uint64, maxTokens uint64) ([]uint64, error) {
				spec := f.spec
				spec.LeaseID = lease
				spec.Request.MaxOutputTokens = maxTokens
				return f.manager.ChatSharedTokens(ctx, "m", f.modelPath, spec, tokens)
			}),
			MaxBatchTokens: 8,
		})
		donorCh <- err
	}()
	res, err := sharednode.RequestWhole(context.Background(), reqPeer, sharednode.WholeRequest{
		Manifest: manifest, TemplateHash: tmplHash, SessionID: session, RelayTicket: ticket,
		PromptTokens: inputTokens, MaxTokens: 32, MaxContext: 1024,
		Sampling: sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7},
	})
	if err != nil {
		t.Fatalf("RequestWhole over TLS relay: %v", err)
	}
	if derr := <-donorCh; derr != nil {
		t.Fatalf("ServeWholeDonor: %v", derr)
	}
	if reply := decodeFakeTokens(t, res.OutputTokens); reply != "Hello from fake llama" {
		t.Fatalf("network shared reply tokens decoded = %q", reply)
	}
	// 21 tokens take 3 frames of 8 slots after any filler frames sent while
	// the executor ran; the stream ends at a power of two.
	if res.LeaseID != f.lease.ID || res.Batches < 4 || res.Batches&(res.Batches-1) != 0 {
		t.Fatalf("network shared result = %+v", res)
	}
	if snap := f.gov.Snapshot(time.Now()); snap.GPU.WindowSpent <= 0 {
		t.Fatalf("network shared execution did not debit GPU duty: %+v", snap.GPU)
	}
	// Relay-visible bodies are ciphertext/introduces only; no plaintext
	// protocol type or manifest and no state/log content persistence.
	bodies := rec.bodies()
	if len(bodies) < 4 {
		t.Fatalf("relay saw only %d bodies", len(bodies))
	}
	for _, body := range bodies {
		for _, needle := range [][]byte{
			[]byte("gen_offer"), []byte("gen_accept"), []byte("gen_input"), []byte("gen_output"),
			[]byte(manifest), []byte(promptCanary), []byte("Hello from fake llama"),
		} {
			if bytes.Contains(body, needle) {
				t.Fatalf("relay body leaked plaintext %q", needle)
			}
		}
	}
	if err := filepath.Walk(f.stateDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), promptCanary) || strings.Contains(string(raw), "Hello from fake llama") {
			t.Fatalf("network shared canary persisted in %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
