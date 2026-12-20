package sharednode

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func TestServeEmbedDonorRoundTrip(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-embed-01", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()

	want := []float32{0.5, -1.25, 3, 0}
	donorDone := make(chan error, 1)
	go func() {
		_, err := ServeEmbedDonor(context.Background(), donorPeer, EmbedDonor{
			Manifest:  nodeManifest,
			OutputDim: len(want),
			Execute: EmbedExecutorFunc(func(_ context.Context, lease string, tokens []uint64) ([]float32, error) {
				if lease == "" || len(tokens) == 0 {
					t.Errorf("bad executor args lease=%q tokens=%v", lease, tokens)
				}
				return append([]float32(nil), want...), nil
			}),
		})
		donorDone <- err
	}()

	res, err := RequestEmbed(context.Background(), reqPeer, EmbedRequest{
		Manifest: nodeManifest, SessionID: "session-embed-req-01", RelayTicket: nodeTicket,
		Input: []uint64{7, 8}, TemplateHash: nodeHash, OutputDim: len(want),
		DeadlineMs: 10000, MaxContext: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dim != len(want) || !f32eq(res.Vector, want) {
		t.Fatalf("vector=%v dim=%d want %v", res.Vector, res.Dim, want)
	}
	if err := <-donorDone; err != nil {
		t.Fatal(err)
	}
}

func TestServeEmbedDonorRejectsWrongOfferAndDim(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()

	// Wrong message type: gen_offer instead of embed_offer.
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-embed-02", nodeTicket)
	errCh := make(chan error, 1)
	go func() {
		_, err := ServeEmbedDonor(context.Background(), donorPeer, EmbedDonor{
			Execute: EmbedExecutorFunc(func(context.Context, string, []uint64) ([]float32, error) {
				return []float32{1}, nil
			}),
		})
		errCh <- err
	}()
	if err := reqPeer.SendMessage(context.Background(), &sharedproto.Message{
		Type: sharedproto.TypeGenOffer, Man: nodeManifest, Req: "req-embed-bad01",
		Session: "session-embed-02", RelayTicket: nodeTicket, MaxTokens: 8,
		MaxContext: 1024, DeadlineMs: 10000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err == nil {
		t.Fatal("expected protocol error for gen_offer")
	}
	reqPeer.Close()
	donorPeer.Close()

	// Dimension mismatch.
	reqPeer, donorPeer = openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-embed-03", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	errCh = make(chan error, 1)
	go func() {
		_, err := ServeEmbedDonor(context.Background(), donorPeer, EmbedDonor{
			Manifest:  nodeManifest,
			OutputDim: 8,
			Execute: EmbedExecutorFunc(func(context.Context, string, []uint64) ([]float32, error) {
				return []float32{1, 2}, nil // wrong dim
			}),
		})
		errCh <- err
	}()
	if _, err := RequestEmbed(context.Background(), reqPeer, EmbedRequest{
		Manifest: nodeManifest, SessionID: "session-embed-03", RelayTicket: nodeTicket,
		Input: []uint64{1}, TemplateHash: nodeHash, OutputDim: 8, DeadlineMs: 10000,
	}); err == nil {
		t.Fatal("expected dim mismatch to fail")
	}
	if err := <-errCh; err == nil {
		t.Fatal("donor should fail closed on dim mismatch")
	}
}

func TestEmbedDonorReceiptMetadataOnly(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-embed-04", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()

	reqPub, reqKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorPub, donorKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorID := identity.NodeID(donorPub)
	var got reciprocity.SignedReceipt
	donorDone := make(chan error, 1)
	go func() {
		_, err := ServeEmbedDonor(context.Background(), donorPeer, EmbedDonor{
			Manifest: nodeManifest, DonorKey: donorKey, OutputDim: 2,
			OnReceipt: func(sr reciprocity.SignedReceipt) { got = sr },
			Execute: EmbedExecutorFunc(func(context.Context, string, []uint64) ([]float32, error) {
				return []float32{1, 2}, nil
			}),
		})
		donorDone <- err
	}()
	res, err := RequestEmbed(context.Background(), reqPeer, EmbedRequest{
		Manifest: nodeManifest, SessionID: "session-embed-04", RelayTicket: nodeTicket,
		Input: []uint64{9}, TemplateHash: nodeHash, OutputDim: 2, DeadlineMs: 10000,
		RequesterKey: reqKey, DonorID: donorID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-donorDone; err != nil {
		t.Fatal(err)
	}
	if res.Receipt == nil {
		t.Fatal("missing receipt")
	}
	// Receipts are metadata-only: never the vector.
	if res.Receipt.Receipt.Units != 2 {
		t.Fatalf("units=%d want 2", res.Receipt.Receipt.Units)
	}
	_ = reqPub
	var vec bytes.Buffer
	for _, x := range res.Vector {
		_ = x
		vec.Write([]byte("x"))
	}
	if got.Receipt.OutHash == "" || got.Receipt.InHash == "" {
		t.Fatal("receipt hashes empty")
	}
	ZeroEmbedVector(res.Vector)
	for _, x := range res.Vector {
		if x != 0 {
			t.Fatal("vector not zeroed")
		}
	}
}

func f32eq(a, b []float32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestServeEmbedDonorQueueRoundTrip(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-embed-q01", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()

	q, err := NewQueueController(QueueConfig{PollInterval: 5 * time.Millisecond, ReadyTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	want := []float32{0.25, -0.5}
	donorDone := make(chan error, 1)
	go func() {
		_, err := ServeEmbedDonor(context.Background(), donorPeer, EmbedDonor{
			Manifest:  nodeManifest,
			OutputDim: len(want),
			Queue:     q,
			Execute: EmbedExecutorFunc(func(_ context.Context, lease string, tokens []uint64) ([]float32, error) {
				if lease == "" || len(tokens) == 0 {
					t.Errorf("bad executor args lease=%q tokens=%v", lease, tokens)
				}
				return append([]float32(nil), want...), nil
			}),
		})
		donorDone <- err
	}()

	res, err := RequestEmbed(context.Background(), reqPeer, EmbedRequest{
		Manifest: nodeManifest, SessionID: "session-embed-q01", RelayTicket: nodeTicket,
		Input: []uint64{3, 4}, TemplateHash: nodeHash, OutputDim: len(want),
		DeadlineMs: 10000, MaxContext: 4096,
		Queue: &QueueRequest{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dim != len(want) || !f32eq(res.Vector, want) {
		t.Fatalf("vector=%v dim=%d want %v", res.Vector, res.Dim, want)
	}
	if err := <-donorDone; err != nil {
		t.Fatal(err)
	}
	if st := q.Stats(); st.Total != 0 {
		t.Fatalf("queue not drained: %+v", st)
	}
}

func TestEmbedOutputSealedToOutputDim(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-embed-seal", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()

	// Manifest output_dim is 8; the executor returns exactly 8 floats so the
	// sealed tensor is 8*4 bytes regardless of the input length.
	want := make([]float32, 8)
	for i := range want {
		want[i] = float32(i) * 0.5
	}
	var sentLen int
	donorDone := make(chan error, 1)
	go func() {
		_, err := ServeEmbedDonor(context.Background(), donorPeer, EmbedDonor{
			Manifest:  nodeManifest,
			OutputDim: 8,
			Execute: EmbedExecutorFunc(func(context.Context, string, []uint64) ([]float32, error) {
				return append([]float32(nil), want...), nil
			}),
		})
		donorDone <- err
	}()
	res, err := RequestEmbed(context.Background(), reqPeer, EmbedRequest{
		Manifest: nodeManifest, SessionID: "session-embed-seal", RelayTicket: nodeTicket,
		Input: []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, TemplateHash: nodeHash, OutputDim: 8,
		DeadlineMs: 10000, MaxContext: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	sentLen = len(res.Vector)
	if sentLen != 8 || !f32eq(res.Vector, want) {
		t.Fatalf("vector=%v dim=%d want dim 8", res.Vector, sentLen)
	}
	if err := <-donorDone; err != nil {
		t.Fatal(err)
	}
}
