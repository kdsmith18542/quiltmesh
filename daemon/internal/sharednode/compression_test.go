package sharednode

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/compression"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

type captureStageLink struct {
	Link
	mu         sync.Mutex
	codecs     map[string]int
	sentCodecs map[string]int
}

func (l *captureStageLink) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg != nil && (msg.Type == sharedproto.TypeStageInput || msg.Type == sharedproto.TypeStageInputChunk) {
		l.mu.Lock()
		l.sentCodecs[msg.Compression] += len(msg.Data)
		l.mu.Unlock()
	}
	return l.Link.SendMessage(ctx, msg)
}

func (l *captureStageLink) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	msg, err := l.Link.RecvMessage(ctx)
	if err == nil && msg != nil && (msg.Type == sharedproto.TypeStageOutput || msg.Type == sharedproto.TypeStageOutputChunk) {
		l.mu.Lock()
		l.codecs[msg.Compression] += len(msg.Data)
		l.mu.Unlock()
	}
	return msg, err
}

func TestStageCompressionCodecsRoundTripAndMismatch(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	inputData := make([]byte, 180_000)
	for i := range inputData {
		inputData[i] = byte('a' + i%7)
	}
	inputSpec := sharedproto.TensorSpec{Name: "x", DType: "u8", Shape: []uint64{uint64(len(inputData))}}
	outputData := make([]byte, 200_000)
	for i := range outputData {
		outputData[i] = byte('A' + i%3)
	}
	outputSpec := sharedproto.TensorSpec{Name: "y", DType: "u8", Shape: []uint64{uint64(len(outputData))}}
	for i, codec := range []string{"zstd", "lz4"} {
		sessionID := "session-compress-000" + string(rune('1'+i))
		_, donorKey, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		_, reqKey, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		donorID := identity.NodeID(donorKey.Public().(ed25519.PublicKey))
		reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModePipeline, sessionID, nodeTicket)
		donorErr := make(chan error, 1)
		go func() {
			_, err := ServeStageDonor(context.Background(), donorPeer, StageDonor{
				Manifest: nodeManifest, Stage: "layer-0", Tensor: inputSpec, OutputTensor: &outputSpec,
				DonorKey: donorKey, Compression: codec,
				Admit: func(*sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode) {
					return &DonorGrant{ExpiresMs: 10000}, ""
				},
				Transform: func(in []byte) ([]byte, error) {
					if !bytes.Equal(in, inputData) {
						return nil, errors.New("compressed stage input mismatch")
					}
					return append([]byte(nil), outputData...), nil
				},
			})
			donorErr <- err
		}()
		capture := &captureStageLink{Link: reqPeer, codecs: map[string]int{}, sentCodecs: map[string]int{}}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err := RequestStage(ctx, capture, StageRequest{
			Manifest: nodeManifest, Stage: "layer-0", SessionID: sessionID, RelayTicket: nodeTicket,
			Input: inputSpec, InputData: inputData,
			InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash,
			RequesterKey: reqKey, DonorID: donorID, Compression: codec, DeadlineMs: 10000,
		})
		cancel()
		reqPeer.Close()
		donorPeer.Close()
		if err != nil {
			t.Fatalf("%s request stage: %v", codec, err)
		}
		if len(resp.Outputs) != 1 || !bytes.Equal(resp.Outputs[0].Data, outputData) || resp.Receipt == nil {
			t.Fatalf("%s output mismatch len=%d", codec, len(resp.Outputs[0].Data))
		}
		if _, _, err := resp.Receipt.Verify(); err != nil {
			t.Fatalf("%s receipt verify: %v", codec, err)
		}
		capture.mu.Lock()
		compressedBytes := capture.codecs[codec]
		rawBytes := capture.codecs[""]
		sentCompressed := capture.sentCodecs[codec]
		sentRaw := capture.sentCodecs[""]
		capture.mu.Unlock()
		if compressedBytes == 0 || rawBytes != 0 || compressedBytes >= len(outputData) {
			t.Fatalf("%s wire codecs=%v (raw=%d want compressed <%d)", codec, capture.codecs, len(outputData), len(outputData))
		}
		if sentCompressed == 0 || sentRaw != 0 || sentCompressed >= len(inputData) {
			t.Fatalf("%s sent codecs=%v (raw=%d want compressed <%d)", codec, capture.sentCodecs, len(inputData), len(inputData))
		}
		select {
		case derr := <-donorErr:
			if derr != nil {
				t.Fatalf("%s donor: %v", codec, derr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s donor timed out", codec)
		}
	}

	// Offer codec mismatch fails closed before lease/work.
	_, donorKey, _ := ed25519.GenerateKey(nil)
	_, reqKey, _ := ed25519.GenerateKey(nil)
	donorID := identity.NodeID(donorKey.Public().(ed25519.PublicKey))
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModePipeline, "session-compress-mismatch", nodeTicket)
	donorErr := make(chan error, 1)
	go func() {
		_, err := ServeStageDonor(context.Background(), donorPeer, StageDonor{
			Manifest: nodeManifest, Stage: "layer-0", Tensor: inputSpec, OutputTensor: &outputSpec,
			DonorKey: donorKey, Compression: "zstd",
			Transform: func([]byte) ([]byte, error) { return append([]byte(nil), outputData...), nil },
		})
		donorErr <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, err := RequestStage(ctx, reqPeer, StageRequest{
		Manifest: nodeManifest, Stage: "layer-0", SessionID: "session-compress-mismatch", RelayTicket: nodeTicket,
		Input: inputSpec, InputData: inputData, InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash,
		RequesterKey: reqKey, DonorID: donorID, Compression: "lz4", DeadlineMs: 5000,
	})
	cancel()
	reqPeer.Close()
	donorPeer.Close()
	if !errors.Is(err, ErrDeclined) {
		t.Fatalf("codec mismatch requester error = %v", err)
	}
	select {
	case derr := <-donorErr:
		if !errors.Is(derr, ErrDeclined) {
			t.Fatalf("codec mismatch donor error = %v", derr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mismatch donor timed out")
	}
	// Invalid codec names fail before network work.
	if _, err := RequestStage(context.Background(), nil, StageRequest{
		Manifest: nodeManifest, Stage: "layer-0", SessionID: "session-compress-invalid", RelayTicket: nodeTicket,
		Input: inputSpec, InputData: inputData, InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash,
		Compression: "gzip",
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid codec error = %v", err)
	}
}

func TestStageCompressionResumePartialWirePrefix(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	inputSpec := sharedproto.TensorSpec{Name: "x", DType: "u8", Shape: []uint64{4}}
	outputData := make([]byte, 6<<20)
	rng := uint64(0x9e3779b97f4a7c15)
	for i := 0; i < 3<<20; i++ {
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		outputData[i] = byte(rng)
	}
	for _, codec := range []string{"zstd", "lz4"} {
		wire, used, err := compression.Compress(codec, outputData)
		if err != nil || used != codec || len(wire) <= sharedproto.MaxStageChunkBytes<<1 || len(wire) >= len(outputData) {
			t.Fatalf("%s fixture compression not multi-chunk: used=%q wire=%d raw=%d err=%v", codec, used, len(wire), len(outputData), err)
		}
		outputSpec := sharedproto.TensorSpec{Name: "y", DType: "u8", Shape: []uint64{uint64(len(outputData))}}
		_, donor1Key, _ := ed25519.GenerateKey(nil)
		_, donor2Key, _ := ed25519.GenerateKey(nil)
		_, reqKey, _ := ed25519.GenerateKey(nil)
		d1 := identity.NodeID(donor1Key.Public().(ed25519.PublicKey))
		d2 := identity.NodeID(donor2Key.Public().(ed25519.PublicKey))
		runDonor := func(ctx context.Context, sessionID string, key ed25519.PrivateKey) (*sharednet.Peer, *sharednet.Peer, chan error) {
			reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModePipeline, sessionID, nodeTicket)
			ch := make(chan error, 1)
			go func() {
				_, err := ServeStageDonor(ctx, donorPeer, StageDonor{
					Manifest: nodeManifest, Stage: "layer-0", Tensor: inputSpec, OutputTensor: &outputSpec,
					DonorKey: key, Compression: codec,
					Admit: func(*sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode) {
						return &DonorGrant{ExpiresMs: 60000}, ""
					},
					Transform: func([]byte) ([]byte, error) { return append([]byte(nil), outputData...), nil },
				})
				ch <- err
			}()
			return reqPeer, donorPeer, ch
		}
		donorCtx1, cancelDonor1 := context.WithCancel(context.Background())
		reqPeer1, donorPeer1, donorErr1 := runDonor(donorCtx1, "session-cresume-a01-"+codec, donor1Key)
		flaky := &failAfterOutputsLink{link: reqPeer1, remaining: 1, err: errors.New("injected codec preemption")}
		ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Second)
		_, partial, err := RequestStageResuming(ctx1, flaky, StageRequest{
			Manifest: nodeManifest, Stage: "layer-0", SessionID: "session-cresume-a01-" + codec, RelayTicket: nodeTicket,
			Input: inputSpec, InputData: []byte{1, 2, 3, 4}, InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash,
			RequesterKey: reqKey, DonorID: d1, Compression: codec, DeadlineMs: 60000,
		}, StageResume{})
		cancel1()
		reqPeer1.Close()
		donorPeer1.Close()
		cancelDonor1()
		if err == nil || len(partial.PartialData) != sharedproto.MaxStageChunkBytes ||
			partial.PartialCompression != codec || partial.PartialSpec.Name != "y" {
			t.Fatalf("%s first attempt err=%v partial len=%d comp=%q", codec, err, len(partial.PartialData), partial.PartialCompression)
		}
		select {
		case <-donorErr1:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s first donor did not stop", codec)
		}
		donorCtx2, cancelDonor2 := context.WithCancel(context.Background())
		defer cancelDonor2()
		reqPeer2, donorPeer2, donorErr2 := runDonor(donorCtx2, "session-cresume-b02-"+codec, donor2Key)
		defer donorPeer2.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		resp, remaining, err := RequestStageResuming(ctx, reqPeer2, StageRequest{
			Manifest: nodeManifest, Stage: "layer-0", SessionID: "session-cresume-b02-" + codec, RelayTicket: nodeTicket,
			Input: inputSpec, InputData: []byte{1, 2, 3, 4}, InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash,
			RequesterKey: reqKey, DonorID: d2, Compression: codec, DeadlineMs: 60000,
		}, partial)
		cancel()
		partial.Zero()
		reqPeer2.Close()
		if err != nil {
			t.Fatalf("%s resumed compressed attempt: %v", codec, err)
		}
		if !remaining.Empty() || len(resp.Outputs) != 1 || !bytes.Equal(resp.Outputs[0].Data, outputData) {
			t.Fatalf("%s resumed compressed output mismatch len=%d", codec, len(resp.Outputs[0].Data))
		}
		if _, _, err := resp.Receipt.Verify(); err != nil {
			t.Fatalf("%s resumed receipt: %v", codec, err)
		}
		select {
		case derr := <-donorErr2:
			if derr != nil {
				t.Fatalf("%s second donor: %v", codec, derr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s second donor timed out", codec)
		}
	}
}

func TestStageCompressionFallsBackToRawFrame(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	inputSpec := sharedproto.TensorSpec{Name: "x", DType: "u8", Shape: []uint64{4}}
	// Deterministic pseudorandom bytes are incompressible, so zstd/lz4
	// negotiates successfully but the sender falls back to raw frames.
	outputData := make([]byte, 96<<10)
	rng := uint64(0x123456789abcdef)
	for i := range outputData {
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		outputData[i] = byte(rng >> 23)
	}
	outputSpec := sharedproto.TensorSpec{Name: "y", DType: "u8", Shape: []uint64{uint64(len(outputData))}}
	_, donorKey, _ := ed25519.GenerateKey(nil)
	_, reqKey, _ := ed25519.GenerateKey(nil)
	donorID := identity.NodeID(donorKey.Public().(ed25519.PublicKey))
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModePipeline, "session-cfallback-01", nodeTicket)
	donorErr := make(chan error, 1)
	go func() {
		_, err := ServeStageDonor(context.Background(), donorPeer, StageDonor{
			Manifest: nodeManifest, Stage: "layer-0", Tensor: inputSpec, OutputTensor: &outputSpec,
			DonorKey: donorKey, Compression: "zstd",
			Admit: func(*sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode) {
				return &DonorGrant{ExpiresMs: 10000}, ""
			},
			Transform: func([]byte) ([]byte, error) { return append([]byte(nil), outputData...), nil },
		})
		donorErr <- err
	}()
	capture := &captureStageLink{Link: reqPeer, codecs: map[string]int{}, sentCodecs: map[string]int{}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	resp, err := RequestStage(ctx, capture, StageRequest{
		Manifest: nodeManifest, Stage: "layer-0", SessionID: "session-cfallback-01", RelayTicket: nodeTicket,
		Input: inputSpec, InputData: []byte{1, 2, 3, 4}, InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash,
		RequesterKey: reqKey, DonorID: donorID, Compression: "zstd", DeadlineMs: 10000,
	})
	cancel()
	reqPeer.Close()
	donorPeer.Close()
	if err != nil {
		t.Fatalf("fallback request: %v", err)
	}
	if len(resp.Outputs) != 1 || !bytes.Equal(resp.Outputs[0].Data, outputData) || resp.Receipt == nil {
		t.Fatalf("fallback output mismatch len=%d", len(resp.Outputs[0].Data))
	}
	if _, _, err := resp.Receipt.Verify(); err != nil {
		t.Fatalf("fallback receipt: %v", err)
	}
	capture.mu.Lock()
	rawBytes := capture.codecs[""]
	compressedBytes := capture.codecs["zstd"]
	capture.mu.Unlock()
	if rawBytes != len(outputData) || compressedBytes != 0 {
		t.Fatalf("fallback wire codecs=%v want raw=%d compressed=0", capture.codecs, len(outputData))
	}
	select {
	case derr := <-donorErr:
		if derr != nil {
			t.Fatalf("fallback donor: %v", derr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fallback donor timed out")
	}
}
