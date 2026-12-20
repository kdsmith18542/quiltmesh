package sharednode

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

type failAfterOutputsLink struct {
	link      Link
	remaining int
	err       error
}

func (l *failAfterOutputsLink) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	return l.link.SendMessage(ctx, msg)
}

func (l *failAfterOutputsLink) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	if l.remaining <= 0 {
		return nil, l.err
	}
	msg, err := l.link.RecvMessage(ctx)
	if err != nil {
		return nil, err
	}
	if msg.Type == sharedproto.TypeStageOutput || msg.Type == sharedproto.TypeStageOutputChunk {
		if l.remaining <= 0 {
			return nil, l.err
		}
		l.remaining--
	}
	return msg, nil
}

func resumePattern(i int) byte { return byte((i*29 + 7) % 251) }

func TestStageResumeContinuesPartialOutputAndLargeTensor(t *testing.T) {
	cases := []struct {
		name  string
		bytes int
	}{
		{name: "multi-chunk", bytes: 3*sharedproto.MaxStageChunkBytes + 113},
		{name: "over-64MiB", bytes: (64 << 20) + 12345},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
			ts := httptest.NewTLSServer(relay.Handler())
			defer ts.Close()
			defer relay.Close()
			_, donor1Key, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			_, donor2Key, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			_, reqKey, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			donor1ID := identity.NodeID(donor1Key.Public().(ed25519.PublicKey))
			donor2ID := identity.NodeID(donor2Key.Public().(ed25519.PublicKey))
			_ = donor1ID
			inSpec := sharedproto.TensorSpec{Name: "x", DType: "u8", Shape: []uint64{4}}
			outSpec := sharedproto.TensorSpec{Name: "y", DType: "u8", Shape: []uint64{uint64(tc.bytes)}}
			makeOutput := func() ([]byte, error) {
				out := make([]byte, tc.bytes)
				for i := range out {
					out[i] = resumePattern(i)
				}
				return out, nil
			}
			// Attempt 1: requester fails after two output chunks, retaining a
			// verified partial output.
			reqPeer1, donorPeer1 := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModePipeline, "session-resume-one-01", nodeTicket)
			donor1Ctx, cancel1 := context.WithCancel(context.Background())
			donor1Err := make(chan error, 1)
			go func() {
				_, err := ServeStageDonor(donor1Ctx, donorPeer1, StageDonor{
					Manifest: nodeManifest, Stage: "layer-0", Tensor: inSpec, OutputTensor: &outSpec,
					DonorKey: donor1Key,
					Admit: func(*sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode) {
						return &DonorGrant{ExpiresMs: 60000}, ""
					},
					Transform: func([]byte) ([]byte, error) {
						return makeOutput()
					},
				})
				donor1Err <- err
			}()
			req1 := StageRequest{
				Manifest: nodeManifest, Stage: "layer-0", SessionID: "session-resume-one-01",
				RelayTicket: nodeTicket, Input: inSpec, InputData: []byte{1, 2, 3, 4},
				InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash, DeadlineMs: 60000,
				RequesterKey: reqKey, DonorID: donor1ID,
			}
			flaky := &failAfterOutputsLink{link: reqPeer1, remaining: 2, err: errors.New("injected preemption")}
			resp1, partial, err1 := RequestStageResuming(context.Background(), flaky, req1, StageResume{})
			if err1 == nil || resp1 != nil {
				t.Fatalf("attempt 1 unexpectedly completed: resp=%+v err=%v", resp1, err1)
			}
			wantPartial := 2 * sharedproto.MaxStageChunkBytes
			if len(partial.Complete) != 0 || len(partial.PartialData) != wantPartial ||
				partial.PartialSpec.Name != "y" || partial.PartialSpec.DType != "u8" ||
				len(partial.PartialSpec.Shape) != 1 || partial.PartialSpec.Shape[0] != uint64(tc.bytes) {
				t.Fatalf("attempt 1 partial len=%d complete=%d spec=%+v",
					len(partial.PartialData), len(partial.Complete), partial.PartialSpec)
			}
			for i := 0; i < wantPartial; i += 4096 {
				if partial.PartialData[i] != resumePattern(i) {
					t.Fatalf("partial byte %d mismatch", i)
				}
			}
			cancel1()
			reqPeer1.Close()
			donorPeer1.Close()
			select {
			case <-donor1Err:
			case <-time.After(5 * time.Second):
				t.Fatal("first donor did not stop")
			}

			// Attempt 2: a fresh donor recomputes full output and streams only
			// the remainder from the retained tensor/byte boundary. Receipt
			// validation then binds the merged full output.
			reqPeer2, donorPeer2 := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModePipeline, "session-resume-two-02", nodeTicket)
			donor2Ctx, cancel2 := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel2()
			donor2Err := make(chan error, 1)
			go func() {
				_, err := ServeStageDonor(donor2Ctx, donorPeer2, StageDonor{
					Manifest: nodeManifest, Stage: "layer-0", Tensor: inSpec, OutputTensor: &outSpec,
					DonorKey: donor2Key,
					Admit: func(*sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode) {
						return &DonorGrant{ExpiresMs: 60000}, ""
					},
					Transform: func([]byte) ([]byte, error) {
						return makeOutput()
					},
				})
				donor2Err <- err
			}()
			req2 := StageRequest{
				Manifest: nodeManifest, Stage: "layer-0", SessionID: "session-resume-two-02",
				RelayTicket: nodeTicket, Input: inSpec, InputData: []byte{1, 2, 3, 4},
				InputSpecDigest: nodeHash, OutputSpecDigest: nodeHash, DeadlineMs: 60000,
				RequesterKey: reqKey, DonorID: donor2ID,
			}
			ctx2, cancelReq := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancelReq()
			resp, remaining, err := RequestStageResuming(ctx2, reqPeer2, req2, partial)
			partial.Zero()
			reqPeer2.Close()
			donorPeer2.Close()
			if err != nil {
				select {
				case derr := <-donor2Err:
					t.Fatalf("resumed attempt failed: %v (donor: %v)", err, derr)
				case <-time.After(time.Second):
					t.Fatalf("resumed attempt failed: %v (donor still running)", err)
				}
			}
			if !remaining.Empty() {
				t.Fatalf("resumed attempt returned non-empty partial")
			}
			select {
			case derr := <-donor2Err:
				if derr != nil {
					t.Fatalf("second donor: %v", derr)
				}
			case <-time.After(45 * time.Second):
				t.Fatal("second donor timed out")
			}
			if resp == nil || len(resp.Outputs) != 1 || resp.Receipt == nil {
				t.Fatalf("resumed response = %+v", resp)
			}
			if len(resp.Outputs[0].Data) != tc.bytes {
				t.Fatalf("resumed output bytes = %d want %d", len(resp.Outputs[0].Data), tc.bytes)
			}
			for i, b := range resp.Outputs[0].Data {
				if b != resumePattern(i) {
					t.Fatalf("resumed output byte %d = %d want %d", i, b, resumePattern(i))
				}
			}
			if _, _, err := resp.Receipt.Verify(); err != nil {
				t.Fatalf("resumed receipt verify: %v", err)
			}
			zeroStageTensorsData(resp.Outputs)
		})
	}
}
