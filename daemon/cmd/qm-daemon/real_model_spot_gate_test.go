package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

type gateSpotGarbageRoute struct {
	RelayURL    string `json:"relay_url"`
	RelayTicket string `json:"relay_ticket"`
	SessionID   string `json:"session_id"`
	DonorID     string `json:"donor_id"`
	Manifest    string `json:"manifest"`
	Stage       string `json:"stage"`
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestRealModelQwen3StageSpotGarbageInjectionGate runs the real stateful
// Qwen3 0.6B pipeline with stage spot checks enabled and replays a target
// stage lease on an alternate garbage donor reached through an external TLS
// relay. The garbage donor returns a finite same-spec wrong hidden tensor;
// the gate requires the audit to detect hidden-state divergence on every
// sampled lease, void every audited lease, and never credit the replay donor.
//
//	QM_REAL_MODEL_STATEFUL_ONNX_DIR=... QM_STAGE_EXECUTOR=... \
//	QM_REAL_MODEL_STATEFUL_GENERATION_JSON=... \
//	QM_REAL_MODEL_SPOT_GARBAGE_ROUTE_JSON=/path/to/alternate-route.json \
//	go test ./cmd/qm-daemon -run TestRealModelQwen3StageSpotGarbageInjectionGate -v
func TestRealModelQwen3StageSpotGarbageInjectionGate(t *testing.T) {
	exp := gateStatefulExport(t)
	routePath := strings.TrimSpace(os.Getenv("QM_REAL_MODEL_SPOT_GARBAGE_ROUTE_JSON"))
	if routePath == "" {
		t.Skip("QM_REAL_MODEL_SPOT_GARBAGE_ROUTE_JSON not set")
	}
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
	rawRoute, err := os.ReadFile(routePath)
	if err != nil {
		t.Fatalf("read alternate garbage route: %v", err)
	}
	var routeSpec gateSpotGarbageRoute
	if err := json.Unmarshal(rawRoute, &routeSpec); err != nil {
		t.Fatalf("decode alternate garbage route: %v", err)
	}
	if routeSpec.Manifest != manifestDigest {
		t.Fatalf("alternate route manifest does not match export descriptor")
	}
	if routeSpec.Stage != "embed" {
		t.Fatalf("alternate garbage stage = %q, want embed", routeSpec.Stage)
	}
	if _, err := identity.ParseNodeID(routeSpec.DonorID); err != nil {
		t.Fatalf("invalid alternate donor id: %v", err)
	}
	relayURL, err := url.Parse(routeSpec.RelayURL)
	if err != nil || relayURL.Scheme != "https" || relayURL.Hostname() == "" {
		t.Fatalf("alternate relay URL must be https")
	}
	if host := relayURL.Hostname(); host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()) {
		t.Fatalf("alternate garbage route must use an external relay, not loopback")
	}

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
	allowed := make(map[string]uint64, len(files))
	byName := make(map[string]stageexec.File, len(files))
	for _, f := range files {
		allowed[f.Path] = f.Size
		byName[f.Path] = stageexec.File{
			Name: f.Path, Path: filepath.Join(dir, f.Path), Size: f.Size, SHA256: f.SHA256,
		}
	}

	const steps = uint64(4)
	if uint64(len(exp.generated)) < steps {
		t.Fatalf("generation reference shorter than %d steps", steps)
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
	const primaryTicket = "relay-ticket-stage-spot-0001"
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
			SessionID: fmt.Sprintf("session-stage-spot-%02d", i), Stage: st.ID,
			Loaded: true, MemoryBytes: exp.memory[st.ID], ContextMax: exp.ctxMax,
			MaxBatch: uint64(st.MaxBatch), RTTMs: 5, BandwidthMbps: 100,
			LeaseExpires: now.Add(10 * time.Minute), ExpiresAt: now.Add(20 * time.Minute),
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

	donorDone := make(chan error, len(donors)*int(steps))
	for _, ds := range donors {
		ds := ds
		go func() {
			for step := uint64(1); step <= steps; step++ {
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
					donorDone <- fmt.Errorf("%s step %d: %w", ds.id, step, err)
					return
				}
				donorDone <- nil
			}
		}()
	}

	_, ledgerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "spot-ledger.json"),
		identity.NodeID(ledgerKey.Public().(ed25519.PublicKey)), reciprocity.Config{
			HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1 << 30, DailyCreditCap: 1 << 30,
			DailyDiminishThreshold: 1 << 30, DiminishFactor: 0.5, MaxReceiptsPerPeer: 128,
			Weights: map[string]float64{reciprocity.KindStageSteps: 1},
		})
	if err != nil {
		t.Fatal(err)
	}
	// Primary model traffic stays on the loopback TLS relay; spot-check
	// replay to the alternate garbage donor uses the external relay.
	localURL, err := url.Parse(relaySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	localRT := relaySrv.Client().Transport
	remoteRT := sharednet.DefaultTLSClient().Transport
	splitHTTP := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == localURL.Host {
			return localRT.RoundTrip(req)
		}
		return remoteRT.RoundTrip(req)
	})}
	svc := &sharedrequester.Service{Ledger: ledger, HTTP: splitHTTP}
	garbageRoute := warmroute.RouteEntry{
		Manifest: manifestDigest, DonorID: routeSpec.DonorID,
		RelayURL: routeSpec.RelayURL, RelayTicket: routeSpec.RelayTicket,
		SessionID: routeSpec.SessionID, Stage: routeSpec.Stage,
		Loaded: true, MemoryBytes: exp.memory["embed"], ContextMax: exp.ctxMax, MaxBatch: 4,
		RTTMs: 50, BandwidthMbps: 10,
		LeaseExpires: now.Add(10 * time.Minute), ExpiresAt: now.Add(20 * time.Minute),
	}
	svc.SpotRoutes = func(_ context.Context, manifest, stage, excludeDonor string, _ time.Time) ([]warmroute.RouteEntry, error) {
		if manifest == manifestDigest && stage == "embed" && excludeDonor != garbageRoute.DonorID {
			return []warmroute.RouteEntry{garbageRoute}, nil
		}
		return nil, nil
	}
	results := make(chan audit.StageSpotResult, 64)
	stageSpot, err := audit.NewStageSpotRuntime(audit.StageSpotRuntimeConfig{
		LeasePct: 2, NewDonorLeases: 20, QueueSize: 128,
		Replay: svc.ReplayStageSpot,
		Now:    func() time.Time { return now },
		OnResult: func(res audit.StageSpotResult) {
			if res.Outcome == "failed" {
				_ = ledger.VoidLease(res.Lease)
			}
			select {
			case results <- res:
			default:
			}
		},
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stageSpot.Close()
	svc.StageSpot = stageSpot

	started := time.Now()
	resp, err := svc.RequestPipelineShared(context.Background(), sharedrequester.PipelineRequest{
		Manifest: manifestDigest, TemplateHash: "sha256:" + strings.Repeat("b", 64),
		PromptTokens: append([]uint64(nil), exp.prompt...), Descriptor: &exp.desc,
		MaxContext: uint64(exp.ctxMax), DeadlineMs: 180000,
		StageMemory: exp.memory, Routes: routes, DecodeSteps: steps,
	})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("stage spot injection pipeline request: %v", err)
	}
	checkStatefulGateResponse(t, resp, &exp.desc, steps, exp.generated[:steps])
	for i := 0; i < len(donors)*int(steps); i++ {
		select {
		case derr := <-donorDone:
			if derr != nil {
				t.Fatalf("primary donor: %v", derr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("primary donor did not finish")
		}
	}

	embedLease := make(map[string]uint32, steps)
	var embedDonor string
	for _, st := range resp.Stages {
		if st.Stage == "embed" {
			embedLease[st.LeaseID] = st.Step
			embedDonor = st.DonorID
		}
	}
	if len(embedLease) != int(steps) {
		t.Fatalf("embed leases = %d, want %d", len(embedLease), steps)
	}
	seen := make(map[string]bool, steps)
	minCosine := 1.0
	deadline := time.After(60 * time.Second)
	for len(seen) < int(steps) {
		select {
		case res := <-results:
			if res.Stage != "embed" {
				continue
			}
			step, ok := embedLease[res.Lease]
			if !ok {
				t.Fatalf("spot result for unknown embed lease %q", res.Lease)
			}
			if seen[res.Lease] {
				t.Fatalf("duplicate spot result for embed lease %q", res.Lease)
			}
			seen[res.Lease] = true
			if res.Donor != embedDonor || res.ReplayDonor != garbageRoute.DonorID ||
				res.Outcome != "failed" || res.Reason != "hidden_state_divergence" ||
				!res.NewDonor || res.CheckedTensors != 1 || res.Attempts != 1 ||
				res.MinCosine >= audit.SpotCheckCosineMin {
				t.Fatalf("embed step %d garbage spot result = %+v", step, res)
			}
			if !ledger.LeaseVoided(res.Lease) {
				t.Fatalf("failed garbage spot did not void lease %q (step %d)", res.Lease, step)
			}
			if res.MinCosine < minCosine {
				minCosine = res.MinCosine
			}
		case <-deadline:
			t.Fatalf("timed out waiting for embed garbage spot results (%d/%d)", len(seen), steps)
		}
	}
	stats := stageSpot.Stats()
	if stats.Failed != steps || stats.Passed != 0 || stats.Dropped != 0 || stats.Skipped != 0 ||
		stats.Scheduled != uint64(len(exp.desc.Stages))*steps {
		t.Fatalf("stage spot stats = %+v", stats)
	}
	if _, ok := ledger.Peer(garbageRoute.DonorID, now); ok {
		t.Fatal("garbage replay donor was credited in the local ledger")
	}
	if _, ok := ledger.Peer(embedDonor, now); !ok {
		t.Fatal("primary embed donor missing from local ledger")
	}
	t.Logf("Phase 3b stage spot injection gate: stage=embed leases=%d failed=%d external_relay=true replay_donor_matched=true min_cosine=%.6f request_elapsed=%s tokens=%v",
		len(seen), stats.Failed, minCosine, elapsed.Round(time.Millisecond), resp.OutputTokens)
}
