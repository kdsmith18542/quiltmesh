package sharednode

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	nodeManifest = "man:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	nodeHash     = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	nodeTicket   = "relay-ticket-node-0123456789"
)

func openNetPeers(t *testing.T, relayURL string, client *http.Client, mode sharedflow.Mode, sessionID, ticket string) (*sharednet.Peer, *sharednet.Peer) {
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

func TestP4P5LoopbackTLSProductionWholeSessionWithInferStyleExecutor(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-0001", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()

	inputTokens := []uint64{101, 202, 303}
	outputTokens := []uint64{11, 22, 33, 44, 55}
	reqPub, reqKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, donorKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorID := identity.NodeID(donorKey.Public().(ed25519.PublicKey))
	reqID := identity.NodeID(reqPub)
	var donorReceipt *reciprocity.SignedReceipt
	var executedLease string
	executor := TokenExecutorFunc(func(ctx context.Context, lease string, input []uint64, maxTokens uint64) ([]uint64, error) {
		executedLease = lease
		if !idRE.MatchString(lease) || len(input) != len(inputTokens) || maxTokens != 32 {
			return nil, errors.New("unexpected executor input")
		}
		return append([]uint64(nil), outputTokens...), nil
	})
	donorCh := make(chan struct {
		res *WholeDonorResult
		err error
	}, 1)
	go func() {
		res, err := ServeWholeDonor(context.Background(), donorPeer, WholeDonor{
			Manifest: nodeManifest,
			Admit: func(offer *sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode) {
				return &DonorGrant{LeaseID: "lease-node-0001", MaxTokens: 32, ContextLen: 1024}, ""
			},
			Execute:        executor,
			MaxBatchTokens: 2,
			DonorKey:       donorKey,
			OnReceipt: func(sr reciprocity.SignedReceipt) {
				donorReceipt = &sr
			},
		})
		donorCh <- struct {
			res *WholeDonorResult
			err error
		}{res, err}
	}()
	res, err := RequestWhole(context.Background(), reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-0001", RelayTicket: nodeTicket,
		PromptTokens: inputTokens, MaxTokens: 32, MaxContext: 1024,
		Sampling:     sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7},
		RequesterKey: reqKey, DonorID: donorID,
	})
	if err != nil {
		t.Fatalf("RequestWhole: %v", err)
	}
	dres := <-donorCh
	if dres.err != nil {
		t.Fatalf("ServeWholeDonor: %v", dres.err)
	}
	// 5 tokens in 8-slot frames: one real frame, plus a filler frame first
	// when the executor had not finished by the first beat.
	if len(res.OutputTokens) != len(outputTokens) || (res.Batches != 1 && res.Batches != 2) ||
		dres.res.Batches != res.Batches || res.LeaseID != "lease-node-0001" ||
		dres.res.LeaseID != "lease-node-0001" || dres.res.RequestID != res.RequestID || executedLease != res.LeaseID {
		t.Fatalf("requester=%+v donor=%+v", res, dres.res)
	}
	if res.Receipt == nil || dres.res.Receipt == nil || donorReceipt == nil {
		t.Fatalf("missing receipt requester=%v donor=%v callback=%v", res.Receipt, dres.res.Receipt, donorReceipt)
	}
	rc, _ := res.Receipt.Receipt.CanonicalCBOR()
	dc, _ := dres.res.Receipt.Receipt.CanonicalCBOR()
	if !bytes.Equal(rc, dc) || res.Receipt.Receipt.Requester != reqID || res.Receipt.Receipt.Donor != donorID {
		t.Fatalf("receipt mismatch requester=%+v donor=%+v", res.Receipt.Receipt, dres.res.Receipt.Receipt)
	}
	if _, id, err := res.Receipt.Verify(); err != nil || id == "" {
		t.Fatalf("verify receipt id=%q err=%v", id, err)
	}
	// Requester ledger records inbound credit using the ephemeral conversation
	// key; donor ledger records outbound visibility.
	_, localReqKey, _ := ed25519.GenerateKey(nil)
	reqLedger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "req.json"), identity.NodeID(localReqKey.Public().(ed25519.PublicKey)), reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	applied, err := reqLedger.ApplyAsRequester(*res.Receipt, reqID, time.Now())
	if err != nil || applied.Direction != "peer_served_us" || applied.Peer != donorID || applied.Credited <= 0 {
		t.Fatalf("requester ledger apply = %+v err=%v", applied, err)
	}
	if err := reqLedger.VoidLease(res.LeaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := reqLedger.ApplyAsRequester(*res.Receipt, reqID, time.Now()); !errors.Is(err, reciprocity.ErrReceiptVoided) {
		t.Fatalf("voided lease receipt error = %v", err)
	}
	donorLedger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "donor.json"), donorID, reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	dapplied, err := donorLedger.Apply(*res.Receipt, time.Now())
	if err != nil || dapplied.Direction != "we_served_peer" || dapplied.Peer != reqID {
		t.Fatalf("donor ledger apply = %+v err=%v", dapplied, err)
	}
	for i := range outputTokens {
		if res.OutputTokens[i] != outputTokens[i] {
			t.Fatalf("output tokens = %v", res.OutputTokens)
		}
	}
}

func TestLoopbackTLSProductionDeclineExecutorErrorAndPipelineStage(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()

	// Decline path: donor admission refuses and requester sees content-free busy.
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-0002", nodeTicket)
	declineCh := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(context.Background(), donorPeer, WholeDonor{
			Admit: func(*sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode) {
				return nil, sharedproto.ErrCodeBusy
			},
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) { return []uint64{1}, nil }),
		})
		declineCh <- err
	}()
	_, err := RequestWhole(context.Background(), reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-0002", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1},
	})
	if !errors.Is(err, ErrDeclined) || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("decline requester error = %v", err)
	}
	if derr := <-declineCh; !errors.Is(derr, ErrDeclined) {
		t.Fatalf("decline donor error = %v", derr)
	}
	reqPeer.Close()
	donorPeer.Close()

	// Executor failure maps to a content-free gen_error code.
	reqPeer2, donorPeer2 := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-0003", nodeTicket)
	execErrCh := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(context.Background(), donorPeer2, WholeDonor{
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return nil, errors.New("memory limit reached")
			}),
		})
		execErrCh <- err
	}()
	_, err = RequestWhole(context.Background(), reqPeer2, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-0003", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1},
	})
	if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), "memory_exceeded") {
		t.Fatalf("executor error requester error = %v", err)
	}
	if derr := <-execErrCh; !errors.Is(derr, ErrProtocol) || !strings.Contains(derr.Error(), "memory_exceeded") {
		t.Fatalf("executor error donor error = %v", derr)
	}
	reqPeer2.Close()
	donorPeer2.Close()

	// Pipeline stage over real TLS relay network transport.
	reqStage, donorStage := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModePipeline, "session-node-0004", nodeTicket)
	defer reqStage.Close()
	defer donorStage.Close()
	stageReqPub, stageReqKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, stageDonorKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	stageDonorID := identity.NodeID(stageDonorKey.Public().(ed25519.PublicKey))
	_ = stageReqPub
	spec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{4}}
	stageCh := make(chan struct {
		res *StageDonorResult
		err error
	}, 1)
	go func() {
		res, err := ServeStageDonor(context.Background(), donorStage, StageDonor{
			Manifest: nodeManifest, Stage: "layer-0", Tensor: spec, DonorKey: stageDonorKey,
			Transform: func(in []byte) ([]byte, error) {
				out := make([]byte, len(in))
				for i := range in {
					out[i] = in[i] + 1
				}
				return out, nil
			},
		})
		stageCh <- struct {
			res *StageDonorResult
			err error
		}{res, err}
	}()
	sres, err := RequestStage(context.Background(), reqStage, StageRequest{
		Manifest: nodeManifest, Stage: "layer-0", SessionID: "session-node-0004", RelayTicket: nodeTicket,
		Input: spec, InputData: []byte{1, 2, 3, 4},
		InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash,
		RequesterKey: stageReqKey, DonorID: stageDonorID,
	})
	if err != nil {
		t.Fatalf("RequestStage: %v", err)
	}
	dres := <-stageCh
	if dres.err != nil {
		t.Fatalf("ServeStageDonor: %v", dres.err)
	}
	if string(sres.OutputData) != string([]byte{2, 3, 4, 5}) || !sameTensor(sres.Output, spec) ||
		dres.res.RequestID != sres.RequestID || sres.LeaseID != dres.res.LeaseID {
		t.Fatalf("stage requester=%+v donor=%+v", sres, dres.res)
	}
	if sres.Receipt == nil || dres.res.Receipt == nil {
		t.Fatalf("stage receipt missing requester=%v donor=%v", sres.Receipt, dres.res.Receipt)
	}
	if _, _, err := sres.Receipt.Verify(); err != nil {
		t.Fatalf("stage receipt verify: %v", err)
	}
}

func TestProductionReceiptMismatchRejected(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-0005", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	_, reqKey, _ := ed25519.GenerateKey(nil)
	_, donorKey, _ := ed25519.GenerateKey(nil)
	_, wrongDonorKey, _ := ed25519.GenerateKey(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	donorErrCh := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(ctx, donorPeer, WholeDonor{
			Manifest: nodeManifest,
			Execute:  TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) { return []uint64{1}, nil }),
			DonorKey: donorKey,
		})
		donorErrCh <- err
	}()
	_, err := RequestWhole(ctx, reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-node-0005", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, RequesterKey: reqKey,
		DonorID: identity.NodeID(wrongDonorKey.Public().(ed25519.PublicKey)),
	})
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("mismatched receipt requester error = %v", err)
	}
	if derr := <-donorErrCh; !errors.Is(derr, ErrProtocol) {
		t.Fatalf("mismatched receipt donor error = %v", derr)
	}
}

func TestWholeDonorRejectsTemplateHashMismatch(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-node-0006", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	donorErrCh := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(ctx, donorPeer, WholeDonor{
			Manifest: nodeManifest, TemplateHash: nodeHash,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				t.Error("executor ran despite template hash mismatch")
				return []uint64{1}, nil
			}),
		})
		donorErrCh <- err
	}()
	wrongHash := "sha256:" + strings.Repeat("ef", 32)
	_, err := RequestWhole(ctx, reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: wrongHash, SessionID: "session-node-0006", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1},
	})
	if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), "bad_tensor") {
		t.Fatalf("template mismatch requester error = %v", err)
	}
	if derr := <-donorErrCh; !errors.Is(derr, ErrProtocol) || !strings.Contains(derr.Error(), "invalid gen_input") {
		t.Fatalf("template mismatch donor error = %v", derr)
	}
	if _, err := ServeWholeDonor(ctx, donorPeer, WholeDonor{
		Manifest: nodeManifest, TemplateHash: "bad",
		Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) { return []uint64{1}, nil }),
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("bad donor template hash error = %v", err)
	}
}

func TestStageDonorDynamicExecutorAndInputValidation(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModePipeline, "session-node-dyn1", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	_, reqKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, donorKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorID := identity.NodeID(donorKey.Public().(ed25519.PublicKey))
	inSpec := sharedproto.TensorSpec{Name: "x", DType: "i64", Shape: []uint64{2}}
	outSpec := sharedproto.TensorSpec{Name: "y", DType: "u32", Shape: []uint64{4}}
	echo := inSpec
	echo.Shape = []uint64{1}
	donorDone := make(chan error, 1)
	go func() {
		_, err := ServeStageDonor(context.Background(), donorPeer, StageDonor{
			Manifest: nodeManifest, Stage: "embed", Tensor: echo, DonorKey: donorKey,
			ValidateInput: func(spec sharedproto.TensorSpec) error {
				if spec.Name != "x" || spec.DType != "i64" || len(spec.Shape) != 1 || spec.Shape[0] != 2 {
					return ErrInvalidConfig
				}
				return nil
			},
			Execute: StageExecutorFunc(func(_ context.Context, lease string, spec sharedproto.TensorSpec, data []byte) (sharedproto.TensorSpec, []byte, error) {
				if lease == "" || spec.Name != "x" || len(data) != 16 {
					return sharedproto.TensorSpec{}, nil, ErrInvalidConfig
				}
				return outSpec, []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, nil
			}),
		})
		donorDone <- err
	}()
	data := make([]byte, 16)
	resp, err := RequestStage(context.Background(), reqPeer, StageRequest{
		Manifest: nodeManifest, Stage: "embed", SessionID: "session-node-dyn1", RelayTicket: nodeTicket,
		Input: inSpec, InputData: data, InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash,
		RequesterKey: reqKey, DonorID: donorID,
	})
	if err != nil {
		t.Fatalf("RequestStage dynamic executor: %v", err)
	}
	if !sameTensor(resp.Output, outSpec) || len(resp.OutputData) != 16 || resp.OutputData[0] != 1 || resp.OutputData[15] != 16 {
		t.Fatalf("dynamic output = %+v data=%v", resp.Output, resp.OutputData)
	}
	if resp.Receipt == nil {
		t.Fatal("missing dynamic stage receipt")
	}
	if _, _, err := resp.Receipt.Verify(); err != nil {
		t.Fatalf("dynamic stage receipt: %v", err)
	}
	if err := <-donorDone; err != nil {
		t.Fatalf("ServeStageDonor dynamic: %v", err)
	}
}

func TestStageChunkedTensorOverRelay(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModePipeline, "session-node-chunk1", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	_, reqKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, donorKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorID := identity.NodeID(donorKey.Public().(ed25519.PublicKey))
	// 140000 i64 elements = 1.12 MB, requiring two stage frames.
	const elems = 140000
	inSpec := sharedproto.TensorSpec{Name: "x", DType: "i64", Shape: []uint64{elems}}
	outSpec := sharedproto.TensorSpec{Name: "y", DType: "i64", Shape: []uint64{elems}}
	inData := make([]byte, elems*8)
	for i := range inData {
		inData[i] = byte(i*31 + 7)
	}
	outData := make([]byte, len(inData))
	for i := range outData {
		outData[i] = inData[i] ^ 0x5a
	}
	echo := inSpec
	echo.Shape = []uint64{1}
	donorCh := make(chan struct {
		res *StageDonorResult
		err error
	}, 1)
	go func() {
		res, err := ServeStageDonor(context.Background(), donorPeer, StageDonor{
			Manifest: nodeManifest, Stage: "big", Tensor: echo, DonorKey: donorKey,
			ValidateInput: func(spec sharedproto.TensorSpec) error {
				if spec.Name != "x" || spec.DType != "i64" || len(spec.Shape) != 1 || spec.Shape[0] != elems {
					return ErrInvalidConfig
				}
				return nil
			},
			Execute: StageExecutorFunc(func(_ context.Context, _ string, spec sharedproto.TensorSpec, data []byte) (sharedproto.TensorSpec, []byte, error) {
				if !sameTensor(spec, inSpec) || !bytes.Equal(data, inData) {
					return sharedproto.TensorSpec{}, nil, ErrInvalidConfig
				}
				return outSpec, append([]byte(nil), outData...), nil
			}),
		})
		donorCh <- struct {
			res *StageDonorResult
			err error
		}{res, err}
	}()
	resp, err := RequestStage(context.Background(), reqPeer, StageRequest{
		Manifest: nodeManifest, Stage: "big", SessionID: "session-node-chunk1", RelayTicket: nodeTicket,
		Input: inSpec, InputData: inData, InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash,
		RequesterKey: reqKey, DonorID: donorID, DeadlineMs: 5000,
	})
	if err != nil {
		t.Fatalf("RequestStage chunked: %v", err)
	}
	if !sameTensor(resp.Output, outSpec) || !bytes.Equal(resp.OutputData, outData) || resp.OutputCount != 2 {
		t.Fatalf("chunked output shape=%+v bytes=%d count=%d", resp.Output, len(resp.OutputData), resp.OutputCount)
	}
	if resp.Receipt == nil {
		t.Fatal("missing chunked stage receipt")
	}
	if _, _, err := resp.Receipt.Verify(); err != nil {
		t.Fatalf("chunked stage receipt: %v", err)
	}
	done := <-donorCh
	if done.err != nil || done.res == nil {
		t.Fatalf("chunked donor: res=%+v err=%v", done.res, done.err)
	}
	if !bytes.Equal(done.res.InputData, inData) || !bytes.Equal(done.res.OutputData, outData) {
		t.Fatalf("chunked donor data mismatch in=%d out=%d", len(done.res.InputData), len(done.res.OutputData))
	}
}

func TestWholeSessionTopKLogprobsAndValidation(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-topk-0001", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()

	_, donorKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorID := identity.NodeID(donorKey.Public().(ed25519.PublicKey))
	topk := []sharedproto.TopKEntry{
		{Step: 0, Tokens: []uint64{11, 12}, Logprobs: []int64{-100, -200}},
		{Step: 2, Tokens: []uint64{33, 34}, Logprobs: []int64{-300, -400}},
	}
	donorCh := make(chan struct {
		res *WholeDonorResult
		err error
	}, 1)
	go func() {
		res, err := ServeWholeDonor(context.Background(), donorPeer, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenLogprobExecutorFunc(func(ctx context.Context, lease string, input []uint64, maxTokens uint64) (TokenLogprobOutput, error) {
				return TokenLogprobOutput{Tokens: []uint64{11, 22, 33}, TopK: topk}, nil
			}),
			MaxBatchTokens: 2,
			TopKWidth:      8,
			DonorKey:       donorKey,
		})
		donorCh <- struct {
			res *WholeDonorResult
			err error
		}{res, err}
	}()
	res, err := RequestWhole(context.Background(), reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-topk-0001", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1, 2}, MaxTokens: 32, MaxContext: 1024,
		RequesterKey: testRequesterKey(t), DonorID: donorID,
	})
	if err != nil {
		t.Fatalf("RequestWhole with topk: %v", err)
	}
	dres := <-donorCh
	if dres.err != nil {
		t.Fatalf("ServeWholeDonor with topk: %v", dres.err)
	}
	if len(res.TopK) != 2 || len(dres.res.TopK) != 2 {
		t.Fatalf("topk requester=%v donor=%v", res.TopK, dres.res.TopK)
	}
	for i := range topk {
		if res.TopK[i].Step != topk[i].Step || len(res.TopK[i].Tokens) != 2 ||
			res.TopK[i].Tokens[0] != topk[i].Tokens[0] || res.TopK[i].Logprobs[1] != topk[i].Logprobs[1] {
			t.Fatalf("topk[%d] = %+v, want %+v", i, res.TopK[i], topk[i])
		}
	}
	// Invalid executor top-k fails closed with a content-free bad_tensor error.
	badRelay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	badTS := httptest.NewTLSServer(badRelay.Handler())
	defer badTS.Close()
	defer badRelay.Close()
	badReqPeer, badDonorPeer := openNetPeers(t, badTS.URL, badTS.Client(), sharedflow.ModeWhole, "session-topk-0002", nodeTicket)
	defer badReqPeer.Close()
	defer badDonorPeer.Close()
	go func() {
		_, _ = ServeWholeDonor(context.Background(), badDonorPeer, WholeDonor{
			Manifest: nodeManifest,
			Execute: TokenLogprobExecutorFunc(func(ctx context.Context, lease string, input []uint64, maxTokens uint64) (TokenLogprobOutput, error) {
				return TokenLogprobOutput{
					Tokens: []uint64{11, 22},
					TopK:   []sharedproto.TopKEntry{{Step: 5, Tokens: []uint64{1}, Logprobs: []int64{-1}}},
				}, nil
			}),
		})
	}()
	if _, err := RequestWhole(context.Background(), badReqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-topk-0002", RelayTicket: nodeTicket,
		PromptTokens: []uint64{1}, MaxTokens: 32, MaxContext: 1024,
		RequesterKey: testRequesterKey(t), DonorID: donorID,
	}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("invalid executor topk error = %v", err)
	}
	// Helper rejects duplicate/out-of-range/duplicate-token entries.
	for name, entries := range map[string][]sharedproto.TopKEntry{
		"out of range":   {{Step: 2, Tokens: []uint64{1}, Logprobs: []int64{-1}}},
		"duplicate step": {{Step: 0, Tokens: []uint64{1}, Logprobs: []int64{-1}}, {Step: 0, Tokens: []uint64{2}, Logprobs: []int64{-2}}},
		"duplicate tok":  {{Step: 0, Tokens: []uint64{1, 1}, Logprobs: []int64{-1, -2}}},
		"length":         {{Step: 0, Tokens: []uint64{1}, Logprobs: []int64{-1, -2}}},
		"logprob range":  {{Step: 0, Tokens: []uint64{1}, Logprobs: []int64{-2_000_000}}},
	} {
		if _, err := normalizeExecutorTopK(entries, 2); err == nil {
			t.Fatalf("accepted invalid executor topk %q", name)
		}
	}
}

func testRequesterKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
