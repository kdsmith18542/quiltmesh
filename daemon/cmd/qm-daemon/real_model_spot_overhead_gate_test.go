package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

func cloneOverheadStageTensors(in []sharedproto.StageTensor) []sharedproto.StageTensor {
	out := make([]sharedproto.StageTensor, len(in))
	for i := range in {
		out[i] = sharedproto.StageTensor{
			Tensor: sharedproto.TensorSpec{
				Name: in[i].Tensor.Name, DType: in[i].Tensor.DType,
				Shape: append([]uint64(nil), in[i].Tensor.Shape...),
			},
			Data: append([]byte(nil), in[i].Data...),
		}
	}
	return out
}

// TestRealModelQwen3StageSpotEstablishedOverheadGate runs repeated real
// stateful Qwen3 0.6B 4-step decode requests against the same nine stage
// donors so every donor passes its 20-lease new-donor window (>20 leases per
// donor). It measures the established-donor spot-check overhead: the share
// of post-window leases selected for audit must stay at or below 5% under the
// default 2% sampling policy. Replay comparison exercises the real stage
// tensor inputs/expected outputs in memory.
func TestRealModelQwen3StageSpotEstablishedOverheadGate(t *testing.T) {
	exp := gateStatefulExport(t)
	executor := strings.TrimSpace(os.Getenv("QM_STAGE_EXECUTOR"))
	if executor == "" {
		t.Skip("QM_STAGE_EXECUTOR not set")
	}
	lib := findDaemonTestOnnxRuntime(t)
	dir := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_STATEFUL_ONNX_DIR"))
	rawDesc, err := os.ReadFile(filepath.Join(dir, "descriptor.json"))
	if err != nil {
		t.Fatalf("read descriptor: %v", err)
	}
	descHash := sha256.Sum256(rawDesc)
	manifestDigest := "man:" + hex.EncodeToString(descHash[:])

	type fileDigest struct {
		Path   string `json:"path"`
		Size   uint64 `json:"size"`
		SHA256 string `json:"sha256"`
	}
	var files []fileDigest
	rawFiles, err := os.ReadFile(filepath.Join(dir, "files.json"))
	if err != nil {
		t.Fatalf("read files.json: %v", err)
	}
	if err := json.Unmarshal(rawFiles, &files); err != nil {
		t.Fatalf("decode files.json: %v", err)
	}
	byName := make(map[string]stageexec.File, len(files))
	for _, f := range files {
		byName[f.Path] = stageexec.File{
			Name: f.Path, Path: filepath.Join(dir, f.Path), Size: f.Size, SHA256: f.SHA256,
		}
	}

	const (
		steps         = uint64(4)
		requests      = 15
		newLeaseWin   = 20
		stageCount    = 9
		totalDonors   = 9
		maxOverhead   = 5.0
		leasePct      = 2
		newDonorLease = 20
	)
	if len(exp.desc.Stages) != stageCount {
		t.Fatalf("stateful export has %d stages, want %d", len(exp.desc.Stages), stageCount)
	}
	if uint64(len(exp.generated)) < steps {
		t.Fatalf("generation reference shorter than %d steps", steps)
	}
	if uint64(len(exp.prompt))+steps-1 > uint64(exp.ctxMax) {
		t.Fatalf("context %d too small for %d prompt + %d steps", exp.ctxMax, len(exp.prompt), steps)
	}

	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 200 * time.Millisecond})
	defer relay.Close()
	relaySrv := httptest.NewTLSServer(relay.Handler())
	defer relaySrv.Close()
	relayClient := relaySrv.Client()
	now := time.Now().UTC()

	type donorStage struct {
		id     string
		runner *stageexec.Stage
		key    ed25519.PrivateKey
		route  warmroute.RouteEntry
	}
	const primaryTicket = "relay-ticket-overhead-measure-0001"
	donors := make([]donorStage, 0, len(exp.desc.Stages))
	routes := make([]warmroute.RouteEntry, 0, len(exp.desc.Stages))
	for i, st := range exp.desc.Stages {
		sf := make(map[string]stageexec.File, 1+len(st.WeightFiles))
		sf[st.GraphFile] = byName[st.GraphFile]
		for _, wf := range st.WeightFiles {
			sf[wf] = byName[wf]
		}
		runner, err := stageexec.New(stageexec.Config{
			ExecutorPath: executor, OnnxRuntimePath: lib, Timeout: 120 * time.Second,
			ExecutionProvider: stageTestProvider(),
		}, manifestDigest, st, sf)
		if err != nil {
			t.Fatalf("stage %s init: %v", st.ID, err)
		}
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		route := warmroute.RouteEntry{
			Manifest: manifestDigest, DonorID: identity.NodeID(key.Public().(ed25519.PublicKey)),
			RelayURL: relaySrv.URL, RelayTicket: primaryTicket,
			SessionID: fmt.Sprintf("session-overhead-stage-%02d", i), Stage: st.ID,
			Loaded: true, MemoryBytes: exp.memory[st.ID], ContextMax: exp.ctxMax,
			MaxBatch: uint64(st.MaxBatch), RTTMs: 5, BandwidthMbps: 100,
			LeaseExpires: now.Add(30 * time.Minute), ExpiresAt: now.Add(60 * time.Minute),
		}
		donors = append(donors, donorStage{id: st.ID, runner: runner, key: key, route: route})
		routes = append(routes, route)
	}
	defer func() {
		for _, ds := range donors {
			if ds.runner != nil {
				ds.runner.Close()
			}
		}
	}()

	totalSessions := len(donors) * int(steps) * requests
	doneCh := make(chan error, totalSessions+1)
	for _, ds := range donors {
		ds := ds
		go func() {
			for session := 0; session < int(steps)*requests; session++ {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
					RelayURL: ds.route.RelayURL, RelayTicket: ds.route.RelayTicket, SessionID: ds.route.SessionID,
					Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
					IdentityKey: ds.key,
					HTTP:        relayClient, Wait: 50 * time.Millisecond,
				})
				if err == nil {
					_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
						Manifest: manifestDigest, Stage: ds.id,
						Tensor:         ds.runner.EchoInput(),
						ValidateInput:  ds.runner.ValidateInput,
						ValidateInputs: ds.runner.ValidateInputs,
						MaxBatch:       descStageBatch(&exp.desc, ds.id),
						DonorKey:       ds.key,
						ExecuteTensors: sharednode.MultiStageExecutorFunc(func(execCtx context.Context, lease string, inputs []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
							return ds.runner.ExecuteStageTensors(execCtx, lease, inputs)
						}),
					})
					peer.Close()
				}
				cancel()
				if err != nil {
					doneCh <- fmt.Errorf("%s session %d: %w", ds.id, session+1, err)
					return
				}
				doneCh <- nil
			}
		}()
	}

	_, ledgerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "overhead-ledger.json"),
		identity.NodeID(ledgerKey.Public().(ed25519.PublicKey)), reciprocity.Config{
			HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1 << 30, DailyCreditCap: 1 << 30,
			DailyDiminishThreshold: 1 << 30, DiminishFactor: 0.5, MaxReceiptsPerPeer: 512,
			Weights: map[string]float64{reciprocity.KindStageSteps: 1},
		})
	if err != nil {
		t.Fatal(err)
	}
	svc := &sharedrequester.Service{Ledger: ledger, HTTP: relayClient}
	_, altKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	altDonor := identity.NodeID(altKey.Public().(ed25519.PublicKey))
	results := make(chan audit.StageSpotResult, 512)
	stageSpot, err := audit.NewStageSpotRuntime(audit.StageSpotRuntimeConfig{
		LeasePct: leasePct, NewDonorLeases: newDonorLease, QueueSize: 512,
		Replay: func(_ context.Context, view audit.StageSpotReplay) (audit.StageSpotObservation, error) {
			if len(view.Expected) == 0 {
				return audit.StageSpotObservation{}, errors.New("empty expected stage outputs")
			}
			return audit.StageSpotObservation{
				ReplayDonor: altDonor,
				Outputs:     cloneOverheadStageTensors(view.Expected),
			}, nil
		},
		OnResult: func(res audit.StageSpotResult) {
			results <- res
		},
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stageSpot.Close()
	svc.StageSpot = stageSpot

	durations := make([]time.Duration, 0, requests)
	for reqIdx := 0; reqIdx < requests; reqIdx++ {
		started := time.Now()
		resp, err := svc.RequestPipelineShared(context.Background(), sharedrequester.PipelineRequest{
			Manifest: manifestDigest, TemplateHash: "sha256:" + strings.Repeat("b", 64),
			PromptTokens: append([]uint64(nil), exp.prompt...), Descriptor: &exp.desc,
			MaxContext: uint64(exp.ctxMax), DeadlineMs: 180000,
			StageMemory: exp.memory, Routes: routes, DecodeSteps: steps,
		})
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("request %d: %v", reqIdx+1, err)
		}
		checkStatefulGateResponse(t, resp, &exp.desc, steps, exp.generated[:steps])
		durations = append(durations, elapsed)
	}
	for i := 0; i < totalSessions; i++ {
		select {
		case derr := <-doneCh:
			if derr != nil {
				t.Fatalf("primary donor: %v", derr)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("primary donor did not finish all sessions")
		}
	}

	deadline := time.Now().Add(120 * time.Second)
	var stats audit.StageSpotStats
	for {
		stats = stageSpot.Stats()
		if stats.Queued == 0 && stats.Active == 0 &&
			stats.Scheduled == stats.Passed+stats.Failed+stats.Errors {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stage spot checks did not drain: %+v", stats)
		}
		time.Sleep(10 * time.Millisecond)
	}
	newAudits := 0
	establishedAudits := 0
	for {
		select {
		case res := <-results:
			if res.Outcome != "passed" || res.CheckedTensors == 0 || res.ReplayDonor != altDonor {
				t.Fatalf("stage spot result = %+v, want passed real-tensor comparison", res)
			}
			if res.NewDonor {
				newAudits++
			} else {
				establishedAudits++
			}
		default:
			goto drained
		}
	}
drained:
	totalLeases := totalDonors * int(steps) * requests
	newWindowLeases := newLeaseWin * totalDonors
	establishedLeases := totalLeases - newWindowLeases
	if newAudits != newWindowLeases {
		t.Fatalf("new-donor audits = %d, want %d (first %d leases per donor)", newAudits, newWindowLeases, newLeaseWin)
	}
	if stats.Scheduled != uint64(newAudits+establishedAudits) ||
		stats.Passed != stats.Scheduled || stats.Failed != 0 || stats.Errors != 0 ||
		stats.Dropped != 0 || stats.Skipped != uint64(establishedLeases-establishedAudits) {
		t.Fatalf("stage spot stats = %+v (newAudits=%d establishedAudits=%d establishedLeases=%d)",
			stats, newAudits, establishedAudits, establishedLeases)
	}
	overheadPct := float64(establishedAudits) * 100 / float64(establishedLeases)
	if overheadPct > maxOverhead {
		t.Fatalf("established-donor spot overhead = %.2f%% (%d/%d), want <= %.1f%%",
			overheadPct, establishedAudits, establishedLeases, maxOverhead)
	}
	var totalDuration time.Duration
	for _, d := range durations {
		totalDuration += d
	}
	meanDuration := totalDuration / time.Duration(len(durations))
	t.Logf("Phase 3b established-donor stage spot overhead gate: requests=%d steps=%d leases_per_donor=%d total_leases=%d new_window_audits=%d established_leases=%d established_audits=%d overhead_pct=%.3f stats=%+v mean_request=%s tokens=%v",
		requests, steps, int(steps)*requests, totalLeases, newAudits, establishedLeases, establishedAudits,
		overheadPct, stats, meanDuration.Round(time.Millisecond), exp.generated[:steps])
}
