package sharedrequester

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/pipeline"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

func f16HiddenData(values ...uint16) []byte {
	data := make([]byte, len(values)*2)
	for i, v := range values {
		binary.LittleEndian.PutUint16(data[i*2:], v)
	}
	return data
}

func TestRequestPipelineSharedStageHiddenSpotCheck(t *testing.T) {
	cases := []struct {
		name        string
		altBits     []uint16
		wantOutcome string
		wantReason  string
	}{
		{name: "passed", altBits: []uint16{0x3c00, 0, 0, 0x3c00}, wantOutcome: "passed"},
		{name: "failed", altBits: []uint16{0x3c00, 0, 0, 0}, wantOutcome: "failed", wantReason: "hidden_state_divergence"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
			ts := httptest.NewTLSServer(relay.Handler())
			defer ts.Close()
			defer relay.Close()
			now := time.Now().UTC().Truncate(time.Second)
			clock := func() time.Time { return now }
			manifest := "man:" + strings.Repeat("a", 64)
			templateHash := "sha256:" + strings.Repeat("b", 64)
			keys := make([]ed25519.PrivateKey, 3)
			ids := make([]string, 3)
			for i := range keys {
				_, key, err := ed25519.GenerateKey(nil)
				if err != nil {
					t.Fatal(err)
				}
				keys[i] = key
				ids[i] = identity.NodeID(key.Public().(ed25519.PublicKey))
			}
			embedRoute := pipelineTestRoute(ids[0], "embed", "session-spot-embed01", ts.URL, now)
			headRoute := pipelineTestRoute(ids[1], "head", "session-spot-head001", ts.URL, now)
			altRoute := pipelineTestRoute(ids[2], "embed", "session-spot-embed02", ts.URL, now)

			svc := testService(t)
			svc.Now = clock
			svc.HTTP = ts.Client()
			localKey := testKey(1)
			ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "stage-spot-ledger.json"), testNodeID(localKey), reciprocity.Config{
				HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
				DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 8,
				Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			svc.Ledger = ledger
			svc.SpotRoutes = func(_ context.Context, manifest, stage, excludeDonor string, _ time.Time) ([]warmroute.RouteEntry, error) {
				if stage != "embed" || excludeDonor == altRoute.DonorID {
					return nil, errors.New("unexpected replay route request")
				}
				return []warmroute.RouteEntry{altRoute}, nil
			}
			results := make(chan audit.StageSpotResult, 2)
			stageSpot, err := audit.NewStageSpotRuntime(audit.StageSpotRuntimeConfig{
				Replay:         svc.ReplayStageSpot,
				NewDonorLeases: 1,
				LeasePct:       100,
				Timeout:        5 * time.Second,
				Now:            func() time.Time { return now },
				OnResult: func(res audit.StageSpotResult) {
					if res.Outcome == "failed" {
						_ = ledger.VoidLease(res.Lease)
					}
					results <- res
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stageSpot.Close()
			svc.StageSpot = stageSpot

			startDonor := func(route warmroute.RouteEntry, key ed25519.PrivateKey,
				validate func(sharedproto.TensorSpec) error,
				exec func(sharedproto.TensorSpec, []byte) (sharedproto.TensorSpec, []byte, error)) <-chan error {
				ch := make(chan error, 1)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
						RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
						Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
						IdentityKey: key,
						HTTP:        ts.Client(), Wait: 50 * time.Millisecond, Now: clock,
					})
					if err != nil {
						ch <- err
						return
					}
					defer peer.Close()
					_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
						Manifest: manifest, Stage: route.Stage, DonorKey: key, Now: clock,
						Tensor:        sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{1}},
						ValidateInput: validate,
						Execute: sharednode.StageExecutorFunc(func(_ context.Context, _ string, spec sharedproto.TensorSpec, data []byte) (sharedproto.TensorSpec, []byte, error) {
							return exec(spec, data)
						}),
					})
					ch <- err
				}()
				return ch
			}
			checkEmbed := func(got sharedproto.TensorSpec) error {
				if got.Name != "input_ids" || got.DType != "i64" || len(got.Shape) != 1 || got.Shape[0] != 2 {
					return errors.New("unexpected embed spec")
				}
				return nil
			}
			embedHidden := f16HiddenData(0x3c00, 0, 0, 0x3c00)
			embedPrimaryErr := startDonor(embedRoute, keys[0], checkEmbed, func(got sharedproto.TensorSpec, data []byte) (sharedproto.TensorSpec, []byte, error) {
				if len(data) != 16 {
					return sharedproto.TensorSpec{}, nil, errors.New("bad embed input")
				}
				return sharedproto.TensorSpec{Name: "hidden", DType: "f16", Shape: []uint64{2, 2}}, append([]byte(nil), embedHidden...), nil
			})
			altHidden := f16HiddenData(tc.altBits...)
			embedAltErr := startDonor(altRoute, keys[2], checkEmbed, func(got sharedproto.TensorSpec, data []byte) (sharedproto.TensorSpec, []byte, error) {
				if len(data) != 16 {
					return sharedproto.TensorSpec{}, nil, errors.New("bad replay input")
				}
				return sharedproto.TensorSpec{Name: "hidden", DType: "f16", Shape: []uint64{2, 2}}, append([]byte(nil), altHidden...), nil
			})
			headErr := startDonor(headRoute, keys[1], func(got sharedproto.TensorSpec) error {
				if got.Name != "hidden" || got.DType != "f16" || len(got.Shape) != 2 || got.Shape[0] != 2 || got.Shape[1] != 2 {
					return errors.New("unexpected head spec")
				}
				return nil
			}, func(got sharedproto.TensorSpec, data []byte) (sharedproto.TensorSpec, []byte, error) {
				if len(data) != 8 {
					return sharedproto.TensorSpec{}, nil, errors.New("bad head input")
				}
				out := make([]byte, 8)
				binary.LittleEndian.PutUint32(out[0:], 11)
				binary.LittleEndian.PutUint32(out[4:], 12)
				return sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{2}}, out, nil
			})

			seq := []pipeline.ShapeDim{{Sequence: true}}
			desc := &pipeline.Descriptor{
				Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
				Stages: []pipeline.Stage{
					{
						ID: "embed", Order: 0, GraphFile: "embed.onnx",
						Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: seq}},
						Outputs: []pipeline.TensorSpec{{Name: "hidden", DType: "f16", Shape: []pipeline.ShapeDim{{Sequence: true}, {Fixed: 2}}}},
						Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 1024,
					},
					{
						ID: "head", Order: 1, GraphFile: "head.onnx",
						Inputs:  []pipeline.TensorSpec{{Name: "hidden", DType: "f16", Shape: []pipeline.ShapeDim{{Sequence: true}, {Fixed: 2}}}},
						Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: seq}},
						Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 1024,
					},
				},
				Edges: []pipeline.Edge{{From: "embed", To: "head"}},
			}
			resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
				Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{7, 8},
				Descriptor: desc, MaxContext: 1024, DeadlineMs: 8000,
				StageMemory: map[string]uint64{"embed": 8, "head": 16},
				Routes:      []warmroute.RouteEntry{embedRoute, headRoute},
			})
			if err != nil {
				t.Fatalf("pipeline request: %v", err)
			}
			if len(resp.OutputTokens) != 2 || resp.OutputTokens[0] != 11 || resp.OutputTokens[1] != 12 {
				t.Fatalf("pipeline tokens = %v", resp.OutputTokens)
			}
			if len(resp.Stages) != 2 || resp.Stages[0].Stage != "embed" || resp.Stages[0].DonorID != ids[0] {
				t.Fatalf("pipeline stages = %+v", resp.Stages)
			}
			waitDonor := func(name string, ch <-chan error) error {
				t.Helper()
				select {
				case err := <-ch:
					return err
				case <-time.After(8 * time.Second):
					t.Fatalf("%s donor timed out", name)
					return nil
				}
			}
			if err := waitDonor("embed primary", embedPrimaryErr); err != nil {
				t.Fatalf("embed primary donor: %v", err)
			}
			if err := waitDonor("head", headErr); err != nil {
				t.Fatalf("head donor: %v", err)
			}
			var spot audit.StageSpotResult
			select {
			case spot = <-results:
			case <-time.After(10 * time.Second):
				t.Fatal("stage spot check result timed out")
			}
			if spot.Stage != "embed" || spot.Donor != ids[0] || spot.ReplayDonor != ids[2] ||
				spot.Outcome != tc.wantOutcome || spot.Reason != tc.wantReason ||
				spot.CheckedTensors != 1 || spot.Attempts != 1 || spot.Lease != resp.Stages[0].LeaseID {
				t.Fatalf("stage spot result = %+v", spot)
			}
			if tc.wantOutcome == "failed" {
				if spot.MinCosine <= 0 || spot.MinCosine >= audit.SpotCheckCosineMin {
					t.Fatalf("failed spot min cosine = %v", spot.MinCosine)
				}
				if !ledger.LeaseVoided(spot.Lease) {
					t.Fatal("failed stage spot check did not void lease")
				}
			} else if spot.MinCosine < audit.SpotCheckCosineMin {
				t.Fatalf("passed spot min cosine = %v", spot.MinCosine)
			}
			if err := waitDonor("embed alternate", embedAltErr); err != nil {
				t.Fatalf("embed alternate donor: %v", err)
			}
			// The alternate replay donor gets no receipt credit in the local ledger.
			if _, ok := ledger.Peer(ids[2], now); ok {
				t.Fatal("replay donor was credited in the local ledger")
			}
			if _, ok := ledger.Peer(ids[0], now); !ok {
				t.Fatal("primary donor missing from local ledger")
			}
			stats := stageSpot.Stats()
			if stats.Scheduled != 1 || stats.Queued != 0 || stats.Active != 0 {
				t.Fatalf("stage spot stats = %+v", stats)
			}
		})
	}
}
