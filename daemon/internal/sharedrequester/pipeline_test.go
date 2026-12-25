package sharedrequester

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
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

func testPipelineDescriptor() *pipeline.Descriptor {
	seq := []pipeline.ShapeDim{{Sequence: true}}
	return &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
		Stages: []pipeline.Stage{
			{
				ID: "embed", GraphFile: "embed.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: seq}},
				Outputs: []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: seq}},
				Ops:     []string{"Gather"}, MaxBatch: 4, ContextMax: 1024,
			},
			{
				ID: "head", GraphFile: "head.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: seq}},
				Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: seq}},
				Ops:     []string{"MatMul"}, MaxBatch: 4, ContextMax: 1024,
			},
		},
		Edges: []pipeline.Edge{{From: "embed", To: "head"}},
	}
}

func pipelineTestRoute(donorID, stage, sessionID, relayURL string, now time.Time) warmroute.RouteEntry {
	return warmroute.RouteEntry{
		Manifest: "man:" + strings.Repeat("a", 64), DonorID: donorID,
		RelayURL: relayURL, RelayTicket: "relay-ticket-pipe-0001", SessionID: sessionID,
		Stage: stage, Loaded: true, MemoryBytes: 64, ContextMax: 1024, MaxBatch: 4,
		RTTMs: 10, BandwidthMbps: 50,
		LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(2 * time.Minute),
	}
}

func TestRequestPipelineSharedValidationAndUnsupportedShapes(t *testing.T) {
	svc := testService(t)
	now := time.Now().UTC()
	svc.Now = func() time.Time { return now }
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	d := testPipelineDescriptor()
	base := PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{1, 2, 3},
		Descriptor: d, MaxContext: 1024, DeadlineMs: 1000,
		StageMemory: map[string]uint64{"embed": 8, "head": 16},
		Routes: []warmroute.RouteEntry{
			pipelineTestRoute(testNodeID(testKey(2)), "embed", "session-pipe-0001", "https://relay.example:8443", now),
			pipelineTestRoute(testNodeID(testKey(3)), "head", "session-pipe-0002", "https://relay.example:8443", now),
		},
	}
	for name, mutate := range map[string]func(*PipelineRequest){
		"no descriptor":        func(r *PipelineRequest) { r.Descriptor = nil },
		"bad manifest":         func(r *PipelineRequest) { r.Manifest = "bad" },
		"bad template":         func(r *PipelineRequest) { r.TemplateHash = "bad" },
		"no prompt":            func(r *PipelineRequest) { r.PromptTokens = nil },
		"too many tokens":      func(r *PipelineRequest) { r.PromptTokens = make([]uint64, sharedproto.MaxTokensPerFrame+1) },
		"token out of range":   func(r *PipelineRequest) { r.PromptTokens = []uint64{1 << 33} },
		"no routes":            func(r *PipelineRequest) { r.Routes = nil },
		"no stage memory":      func(r *PipelineRequest) { r.StageMemory = nil },
		"missing stage memory": func(r *PipelineRequest) { r.StageMemory = map[string]uint64{"embed": 8} },
		"context too small":    func(r *PipelineRequest) { r.MaxContext = 2 },
		"deadline too large":   func(r *PipelineRequest) { r.DeadlineMs = sharedproto.MaxDeadlineMs + 1 },
		"attempt timeout too large": func(r *PipelineRequest) {
			r.StageAttemptTimeoutMs = sharedproto.MaxDeadlineMs + 1
		},
		"too many decode steps": func(r *PipelineRequest) { r.DecodeSteps = pipeline.MaxDecodeSteps + 1 },
		"decode context overflow": func(r *PipelineRequest) {
			r.DecodeSteps = 2
			r.MaxContext = uint64(len(r.PromptTokens))
		},
		"bad sampling": func(r *PipelineRequest) { r.Sampling.TemperatureMilli = 10001 },
	} {
		req := base
		mutate(&req)
		if _, err := svc.RequestPipelineShared(context.Background(), req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s error = %v, want ErrInvalidRequest", name, err)
		}
	}

	// Multi-sink branching DAGs and MoE expert groups are outside the supported path.
	branch := testPipelineDescriptor()
	branch.Stages = append(branch.Stages, pipeline.Stage{
		ID: "extra", GraphFile: "extra.onnx",
		Inputs:  []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: []pipeline.ShapeDim{{Sequence: true}}}},
		Outputs: []pipeline.TensorSpec{{Name: "extra", DType: "u8", Shape: []pipeline.ShapeDim{{Sequence: true}}}},
		Ops:     []string{"Relu"}, MaxBatch: 4, ContextMax: 1024,
	})
	branch.Edges = append(branch.Edges, pipeline.Edge{From: "embed", To: "extra"})
	req := base
	req.Descriptor = branch
	if _, err := svc.RequestPipelineShared(context.Background(), req); !errors.Is(err, ErrUnsupportedPipeline) {
		t.Fatalf("branching pipeline error = %v, want ErrUnsupportedPipeline", err)
	}
	if _, err := decodeTokenOutput(
		sharedproto.TensorSpec{Name: "tokens", DType: "f32", Shape: []uint64{3}},
		make([]byte, 12),
		pipeline.TensorSpec{Name: "tokens", DType: "f32", Shape: []pipeline.ShapeDim{{Sequence: true}}},
	); !errors.Is(err, ErrUnsupportedOutput) {
		t.Fatalf("float token output error = %v, want ErrUnsupportedOutput", err)
	}

	// Reusing one donor for both stages violates pipeline placement.
	same := base
	same.Routes = []warmroute.RouteEntry{
		pipelineTestRoute(testNodeID(testKey(2)), "embed", "session-pipe-0001", "https://relay.example:8443", now),
		pipelineTestRoute(testNodeID(testKey(2)), "head", "session-pipe-0002", "https://relay.example:8443", now),
	}
	if _, err := svc.RequestPipelineShared(context.Background(), same); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("same-donor pipeline error = %v, want ErrNoRoute", err)
	}

	// Relay policy verification excludes non-matching/expired relays before
	// any stage session starts.
	svc.RelayAllowed = func(url string, at time.Time) bool { return false }
	if _, err := svc.RequestPipelineShared(context.Background(), base); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("relay-policy pipeline error = %v, want ErrNoRoute", err)
	}
	svc.RelayAllowed = nil

	// Denied stage route yields no route; activity stays metadata-only.
	log, err := activity.Open(filepath.Join(t.TempDir(), "pipeline-activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc.Activity = log
	denied := base
	svc.Denied = func(donor string) bool { return donor == denied.Routes[0].DonorID }
	if _, err := svc.RequestPipelineShared(context.Background(), denied); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("denied pipeline error = %v, want ErrNoRoute", err)
	}
	events := log.List(5)
	if len(events) != 1 || events[0].Kind != "shared_request" || events[0].Outcome != "denied" ||
		events[0].Reason != "no_route" || events[0].Manifest != manifest || events[0].Tokens != 0 {
		t.Fatalf("pipeline activity = %+v", events)
	}
}

func TestRequestPipelineSharedExecutesSequentialStagesOverTLSRelay(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }

	_, donor1Key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, donor2Key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donor1ID := identity.NodeID(donor1Key.Public().(ed25519.PublicKey))
	donor2ID := identity.NodeID(donor2Key.Public().(ed25519.PublicKey))
	route1 := pipelineTestRoute(donor1ID, "embed", "session-pipe-0001", ts.URL, now)
	route2 := pipelineTestRoute(donor2ID, "head", "session-pipe-0002", ts.URL, now)

	svc := testService(t)
	svc.Now = clock
	svc.HTTP = ts.Client()
	// Recreate the local ledger with stage-step weights so pipeline receipts
	// credit correctly.
	localKey := testKey(1)
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "pipe-ledger.json"), testNodeID(localKey), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 8,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger
	log, err := activity.Open(filepath.Join(t.TempDir(), "pipe-activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc.Activity = log

	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	promptTokens := []uint64{7, 8, 9}
	inputData := make([]byte, 24)
	for i, tok := range promptTokens {
		binary.LittleEndian.PutUint64(inputData[i*8:], tok)
	}
	inputSpec := sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{3}}
	hiddenSpec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{3}}
	tokenSpec := sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{3}}

	startDonor := func(route warmroute.RouteEntry, key ed25519.PrivateKey, inSpec, outSpec sharedproto.TensorSpec, transform func([]byte) ([]byte, error)) <-chan error {
		ch := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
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
				Manifest: manifest, Stage: route.Stage, Tensor: inSpec, OutputTensor: &outSpec,
				DonorKey: key, Now: clock, Transform: transform, Compression: "zstd",
			})
			ch <- err
		}()
		return ch
	}
	// The fake embed stage turns token IDs into one hidden byte per token.
	embedErr := startDonor(route1, donor1Key, inputSpec, hiddenSpec, func(in []byte) ([]byte, error) {
		if len(in) != 24 {
			return nil, errors.New("unexpected input length")
		}
		out := make([]byte, 3)
		for i := 0; i < 3; i++ {
			out[i] = byte(binary.LittleEndian.Uint64(in[i*8:]) & 0xff)
		}
		return out, nil
	})
	// The fake head stage turns hidden bytes into u32 output token IDs.
	headErr := startDonor(route2, donor2Key, hiddenSpec, tokenSpec, func(in []byte) ([]byte, error) {
		if len(in) != 3 {
			return nil, errors.New("unexpected hidden length")
		}
		out := make([]byte, 12)
		for i := 0; i < 3; i++ {
			binary.LittleEndian.PutUint32(out[i*4:], uint32(in[i])+3)
		}
		return out, nil
	})

	compressedDesc := testPipelineDescriptor()
	compressedDesc.AllowedCompression = []string{"none", "zstd"}
	compressedDesc.Stages[0].Compression = "zstd"
	compressedDesc.Stages[1].Compression = "zstd"
	resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: promptTokens,
		Descriptor: compressedDesc, MaxContext: 1024, DeadlineMs: 5000,
		StageMemory: map[string]uint64{"embed": 8, "head": 16},
		Routes:      []warmroute.RouteEntry{route1, route2},
	})
	if err != nil {
		if d1 := <-embedErr; d1 != nil {
			t.Fatalf("pipeline request: %v (embed donor: %v)", err, d1)
		}
		t.Fatalf("pipeline request: %v (head donor: %v)", err, <-headErr)
	}
	if err := <-embedErr; err != nil {
		t.Fatalf("embed donor: %v", err)
	}
	if err := <-headErr; err != nil {
		t.Fatalf("head donor: %v", err)
	}
	if len(resp.OutputTokens) != 3 || resp.OutputTokens[0] != 10 || resp.OutputTokens[1] != 11 || resp.OutputTokens[2] != 12 {
		t.Fatalf("pipeline output tokens = %v, want [10 11 12]", resp.OutputTokens)
	}
	if len(resp.Stages) != 2 || resp.Stages[0].Stage != "embed" || resp.Stages[1].Stage != "head" ||
		resp.Stages[0].DonorID != donor1ID || resp.Stages[1].DonorID != donor2ID ||
		resp.Stages[0].SessionID != "session-pipe-0001" || resp.Stages[1].SessionID != "session-pipe-0002" ||
		resp.Stages[0].LeaseID == resp.Stages[1].LeaseID || resp.Stages[0].ReceiptID == resp.Stages[1].ReceiptID ||
		resp.Stages[0].Receipt == nil || resp.Stages[1].Receipt == nil ||
		resp.Stages[0].Receipt.ReceiptID != resp.Stages[0].ReceiptID ||
		resp.Stages[1].Receipt.ReceiptID != resp.Stages[1].ReceiptID {
		t.Fatalf("pipeline stages = %+v", resp.Stages)
	}
	events := log.List(5)
	if len(events) != 1 || events[0].Kind != "shared_request" || events[0].Outcome != "completed" ||
		events[0].Manifest != manifest || events[0].Tokens != 3 ||
		events[0].Lease != resp.Stages[1].LeaseID {
		t.Fatalf("pipeline completed activity = %+v", events)
	}
	raw, err := os.ReadFile(log.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "7,8,9") || strings.Contains(string(raw), "10,11,12") {
		t.Fatalf("pipeline activity leaked token values: %s", raw)
	}
}

func branchPipelineDescriptor() *pipeline.Descriptor {
	seq := []pipeline.ShapeDim{{Sequence: true}}
	u8 := func(name string) pipeline.TensorSpec {
		return pipeline.TensorSpec{Name: name, DType: "u8", Shape: seq}
	}
	return &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
		Stages: []pipeline.Stage{
			{ID: "embed", Order: 0, GraphFile: "embed.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: seq}},
				Outputs: []pipeline.TensorSpec{u8("hidden"), u8("aux")},
				Ops:     []string{"Gather"}, MaxBatch: 4, ContextMax: 1024},
			{ID: "left", Order: 1, GraphFile: "left.onnx",
				Inputs: []pipeline.TensorSpec{u8("hidden")}, Outputs: []pipeline.TensorSpec{u8("left_out")},
				Ops: []string{"Add"}, MaxBatch: 4, ContextMax: 1024},
			{ID: "right", Order: 2, GraphFile: "right.onnx",
				Inputs: []pipeline.TensorSpec{u8("aux")}, Outputs: []pipeline.TensorSpec{u8("right_out")},
				Ops: []string{"Add"}, MaxBatch: 4, ContextMax: 1024},
			{ID: "join", Order: 3, GraphFile: "join.onnx",
				Inputs: []pipeline.TensorSpec{u8("left_out"), u8("right_out")}, Outputs: []pipeline.TensorSpec{u8("combined")},
				Ops: []string{"Add"}, MaxBatch: 4, ContextMax: 1024},
			{ID: "head", Order: 4, GraphFile: "head.onnx",
				Inputs:  []pipeline.TensorSpec{u8("combined")},
				Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: seq}},
				Ops:     []string{"MatMul"}, MaxBatch: 4, ContextMax: 1024},
		},
		Edges: []pipeline.Edge{
			{From: "embed", To: "left"}, {From: "embed", To: "right"},
			{From: "left", To: "join"}, {From: "right", To: "join"}, {From: "join", To: "head"},
		},
	}
}

func TestRequestPipelineSharedBranchingMultiTensorDAGOverTLSRelay(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	desc := branchPipelineDescriptor()
	stageIDs := []string{"embed", "left", "right", "join", "head"}
	routes := make([]warmroute.RouteEntry, 0, len(stageIDs))
	keys := make(map[string]ed25519.PrivateKey, len(stageIDs))
	donorIDs := make(map[string]string, len(stageIDs))
	for i, id := range stageIDs {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		keys[id] = key
		donorIDs[id] = identity.NodeID(key.Public().(ed25519.PublicKey))
		routes = append(routes, pipelineTestRoute(donorIDs[id], id, "session-branch-000"+string(rune('1'+i)), ts.URL, now))
	}
	svc := testService(t)
	svc.Now = clock
	svc.HTTP = ts.Client()
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "branch-ledger.json"), testNodeID(testKey(1)), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 16,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger
	log, err := activity.Open(filepath.Join(t.TempDir(), "branch-activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc.Activity = log
	stageMemory := map[string]uint64{"embed": 8, "left": 8, "right": 8, "join": 8, "head": 8}
	promptTokens := []uint64{7, 8, 9}

	type donorRun struct{ id string }
	ch := make(chan donorRun, len(stageIDs))
	startDonor := func(id string, transform func([]sharednode.StageTensor) ([]sharednode.StageTensor, error), inputs map[string]sharedproto.TensorSpec) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			route := routes[0]
			for _, r := range routes {
				if r.Stage == id {
					route = r
					break
				}
			}
			peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
				RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
				Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
				IdentityKey: keys[id],
				HTTP:        ts.Client(), Wait: 50 * time.Millisecond, Now: clock,
			})
			if err != nil {
				ch <- donorRun{id: "error: " + err.Error()}
				return
			}
			defer peer.Close()
			echoName, echoSpec := "", sharedproto.TensorSpec{}
			for name, spec := range inputs {
				echoName = name
				echoSpec = sharedproto.TensorSpec{Name: name, DType: spec.DType, Shape: []uint64{1}}
				break
			}
			_ = echoName
			_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
				Manifest: manifest, Stage: id, Tensor: echoSpec, DonorKey: keys[id], Now: clock,
				ValidateInputs: func(got []sharednode.StageTensor) error {
					if len(got) != len(inputs) {
						return sharednode.ErrInvalidConfig
					}
					seen := map[string]bool{}
					for _, t := range got {
						want, ok := inputs[t.Tensor.Name]
						if !ok || seen[t.Tensor.Name] || t.Tensor.DType != want.DType || len(t.Tensor.Shape) != 1 || t.Tensor.Shape[0] != 3 {
							return sharednode.ErrInvalidConfig
						}
						seen[t.Tensor.Name] = true
					}
					return nil
				},
				ExecuteTensors: sharednode.MultiStageExecutorFunc(func(_ context.Context, _ string, got []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
					return transform(got)
				}),
			})
			if err != nil {
				ch <- donorRun{id: "error " + id + ": " + err.Error()}
				return
			}
			ch <- donorRun{id: id}
		}()
	}
	inputByStage := map[string]map[string]sharedproto.TensorSpec{
		"embed": {"input_ids": {Name: "input_ids", DType: "i64", Shape: []uint64{3}}},
		"left":  {"hidden": {Name: "hidden", DType: "u8", Shape: []uint64{3}}},
		"right": {"aux": {Name: "aux", DType: "u8", Shape: []uint64{3}}},
		"join": {
			"left_out":  {Name: "left_out", DType: "u8", Shape: []uint64{3}},
			"right_out": {Name: "right_out", DType: "u8", Shape: []uint64{3}},
		},
		"head": {"combined": {Name: "combined", DType: "u8", Shape: []uint64{3}}},
	}
	startDonor("embed", func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		raw := in[0].Data
		if len(raw) != 24 {
			return nil, errors.New("bad embed input")
		}
		hidden := make([]byte, 3)
		aux := make([]byte, 3)
		for i := 0; i < 3; i++ {
			v := byte(binary.LittleEndian.Uint64(raw[i*8:]))
			hidden[i] = v
			aux[i] = v + 1
		}
		return []sharednode.StageTensor{
			{Tensor: sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{3}}, Data: hidden},
			{Tensor: sharedproto.TensorSpec{Name: "aux", DType: "u8", Shape: []uint64{3}}, Data: aux},
		}, nil
	}, inputByStage["embed"])
	startDonor("left", func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		out := make([]byte, len(in[0].Data))
		for i, b := range in[0].Data {
			out[i] = b + 1
		}
		return []sharednode.StageTensor{{Tensor: sharedproto.TensorSpec{Name: "left_out", DType: "u8", Shape: []uint64{3}}, Data: out}}, nil
	}, inputByStage["left"])
	startDonor("right", func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		out := make([]byte, len(in[0].Data))
		for i, b := range in[0].Data {
			out[i] = b + 2
		}
		return []sharednode.StageTensor{{Tensor: sharedproto.TensorSpec{Name: "right_out", DType: "u8", Shape: []uint64{3}}, Data: out}}, nil
	}, inputByStage["right"])
	startDonor("join", func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		byName := map[string][]byte{}
		for _, t := range in {
			byName[t.Tensor.Name] = t.Data
		}
		l, r := byName["left_out"], byName["right_out"]
		if len(l) != 3 || len(r) != 3 {
			return nil, errors.New("bad join inputs")
		}
		out := make([]byte, 3)
		for i := range out {
			out[i] = l[i] + r[i]
		}
		return []sharednode.StageTensor{{Tensor: sharedproto.TensorSpec{Name: "combined", DType: "u8", Shape: []uint64{3}}, Data: out}}, nil
	}, inputByStage["join"])
	startDonor("head", func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		out := make([]byte, 12)
		for i := 0; i < 3; i++ {
			binary.LittleEndian.PutUint32(out[i*4:], uint32(in[0].Data[i])+10)
		}
		return []sharednode.StageTensor{{Tensor: sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{3}}, Data: out}}, nil
	}, inputByStage["head"])

	resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: promptTokens,
		Descriptor: desc, MaxContext: 1024, DeadlineMs: 5000,
		StageMemory: stageMemory, Routes: routes,
	})
	if err != nil {
		deadline := time.After(500 * time.Millisecond)
		for {
			select {
			case got := <-ch:
				t.Logf("donor result: %+v", got)
			case <-deadline:
				t.Fatalf("branch pipeline request: %v", err)
			}
		}
	}
	wantTokens := []uint64{28, 30, 32}
	if len(resp.OutputTokens) != len(wantTokens) {
		t.Fatalf("branch tokens = %v, want %v", resp.OutputTokens, wantTokens)
	}
	for i := range wantTokens {
		if resp.OutputTokens[i] != wantTokens[i] {
			t.Fatalf("branch tokens = %v, want %v", resp.OutputTokens, wantTokens)
		}
	}
	if len(resp.Stages) != 5 || resp.Stages[0].Stage != "embed" || resp.Stages[4].Stage != "head" {
		t.Fatalf("branch stages = %+v", resp.Stages)
	}
	seenDonors := map[string]bool{}
	for _, sr := range resp.Stages {
		if sr.Receipt == nil || sr.Receipt.Direction != "peer_served_us" || sr.LeaseID == "" || sr.ReceiptID == "" {
			t.Fatalf("branch stage result = %+v", sr)
		}
		if seenDonors[sr.DonorID] {
			t.Fatalf("branch reused donor %s", sr.DonorID)
		}
		seenDonors[sr.DonorID] = true
	}
	for i := 0; i < len(stageIDs); i++ {
		select {
		case got := <-ch:
			if strings.HasPrefix(got.id, "error") {
				t.Fatalf("branch donor: %s", got.id)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("branch donor did not finish")
		}
	}
	events := log.List(5)
	if len(events) != 1 || events[0].Outcome != "completed" || events[0].Tokens != 3 {
		t.Fatalf("branch activity = %+v", events)
	}
	raw, err := os.ReadFile(log.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "7,8,9") || strings.Contains(string(raw), "28,30,32") {
		t.Fatalf("branch activity leaked tokens: %s", raw)
	}
}

func moePipelineDescriptor() *pipeline.Descriptor {
	seq := []pipeline.ShapeDim{{Sequence: true}}
	u8 := func(name string) pipeline.TensorSpec {
		return pipeline.TensorSpec{Name: name, DType: "u8", Shape: seq}
	}
	return &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
		Stages: []pipeline.Stage{
			{ID: "router", Order: 0, GraphFile: "router.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: seq}},
				Outputs: []pipeline.TensorSpec{u8("routed"), {Name: "route", DType: "u32", Shape: seq}},
				Ops:     []string{"Add", "ArgMax"}, MaxBatch: 4, ContextMax: 1024},
			{ID: "slice-a", Order: 1, GraphFile: "slice-a.onnx",
				Inputs: []pipeline.TensorSpec{u8("routed")}, Outputs: []pipeline.TensorSpec{u8("ea")},
				Ops: []string{"Add"}, MaxBatch: 4, ContextMax: 1024},
			{ID: "slice-b", Order: 2, GraphFile: "slice-b.onnx",
				Inputs: []pipeline.TensorSpec{u8("routed")}, Outputs: []pipeline.TensorSpec{u8("eb")},
				Ops: []string{"Add"}, MaxBatch: 4, ContextMax: 1024},
			{ID: "slice-c", Order: 3, GraphFile: "slice-c.onnx",
				Inputs: []pipeline.TensorSpec{u8("routed")}, Outputs: []pipeline.TensorSpec{u8("ec")},
				Ops: []string{"Add"}, MaxBatch: 4, ContextMax: 1024},
			{ID: "combine", Order: 4, GraphFile: "combine.onnx",
				Inputs:  []pipeline.TensorSpec{u8("ea"), u8("eb"), u8("ec")},
				Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: seq}},
				Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 1024},
		},
		Edges: []pipeline.Edge{
			{From: "router", To: "slice-a"}, {From: "router", To: "slice-b"}, {From: "router", To: "slice-c"},
			{From: "slice-a", To: "combine"}, {From: "slice-b", To: "combine"}, {From: "slice-c", To: "combine"},
		},
		Experts: []pipeline.ExpertGroup{{
			Layer: "moe-0", RouterStage: "router", CombineStage: "combine",
			ExpertCount: 6, GroupSize: 2, RoutingTensor: "route", TopK: 1,
			Slices: []pipeline.ExpertSlice{
				{StageID: "slice-a", ExpertFrom: 0, ExpertTo: 2},
				{StageID: "slice-b", ExpertFrom: 2, ExpertTo: 4},
				{StageID: "slice-c", ExpertFrom: 4, ExpertTo: 6},
			},
		}},
	}
}

func TestRequestPipelineSharedMoEExpertSliceRouting(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	desc := moePipelineDescriptor()
	stageIDs := []string{"router", "slice-a", "slice-b", "slice-c", "combine"}
	routes := make([]warmroute.RouteEntry, 0, len(stageIDs))
	keys := make(map[string]ed25519.PrivateKey, len(stageIDs))
	for i, id := range stageIDs {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		keys[id] = key
		donorID := identity.NodeID(key.Public().(ed25519.PublicKey))
		routes = append(routes, pipelineTestRoute(donorID, id, "session-moe-stage-000"+string(rune('1'+i)), ts.URL, now))
	}
	svc := testService(t)
	svc.Now = clock
	svc.HTTP = ts.Client()
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "moe-ledger.json"), testNodeID(testKey(1)), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 16,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger
	log, err := activity.Open(filepath.Join(t.TempDir(), "moe-activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc.Activity = log

	type donorDone struct {
		id  string
		run bool
		err error
	}
	doneCh := make(chan donorDone, 4)
	startDonor := func(id string, inputs map[string]sharedproto.TensorSpec, fn func([]sharednode.StageTensor) ([]sharednode.StageTensor, error)) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			route := routes[0]
			for _, r := range routes {
				if r.Stage == id {
					route = r
					break
				}
			}
			peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
				RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
				Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
				IdentityKey: keys[id],
				HTTP:        ts.Client(), Wait: 50 * time.Millisecond, Now: clock,
			})
			if err != nil {
				doneCh <- donorDone{id: id, err: err}
				return
			}
			defer peer.Close()
			var echo sharedproto.TensorSpec
			for name, spec := range inputs {
				echo = sharedproto.TensorSpec{Name: name, DType: spec.DType, Shape: []uint64{1}}
				break
			}
			_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
				Manifest: manifest, Stage: id, Tensor: echo, DonorKey: keys[id], Now: clock,
				ValidateInputs: func(got []sharednode.StageTensor) error {
					if len(got) != len(inputs) {
						return sharednode.ErrInvalidConfig
					}
					for _, tensor := range got {
						want, ok := inputs[tensor.Tensor.Name]
						if !ok || tensor.Tensor.DType != want.DType || len(tensor.Tensor.Shape) != 1 || tensor.Tensor.Shape[0] != 3 {
							return sharednode.ErrInvalidConfig
						}
					}
					return nil
				},
				ExecuteTensors: sharednode.MultiStageExecutorFunc(func(_ context.Context, _ string, got []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
					return fn(got)
				}),
			})
			doneCh <- donorDone{id: id, run: true, err: err}
		}()
	}
	u8Spec := func(name string) sharedproto.TensorSpec {
		return sharedproto.TensorSpec{Name: name, DType: "u8", Shape: []uint64{3}}
	}
	startDonor("router", map[string]sharedproto.TensorSpec{
		"input_ids": {Name: "input_ids", DType: "i64", Shape: []uint64{3}},
	}, func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		if len(in[0].Data) != 24 {
			return nil, errors.New("bad router input")
		}
		routeData := make([]byte, 12)
		binary.LittleEndian.PutUint32(routeData[0:4], 0)
		binary.LittleEndian.PutUint32(routeData[4:8], 2)
		binary.LittleEndian.PutUint32(routeData[8:12], 1)
		return []sharednode.StageTensor{
			{Tensor: u8Spec("routed"), Data: []byte{10, 20, 30}},
			{Tensor: sharedproto.TensorSpec{Name: "route", DType: "u32", Shape: []uint64{3}}, Data: routeData},
		}, nil
	})
	startDonor("slice-a", map[string]sharedproto.TensorSpec{"routed": u8Spec("routed")}, func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		if !bytes.Equal(in[0].Data, []byte{10, 20, 30}) {
			return nil, errors.New("unexpected slice-a input")
		}
		out := make([]byte, 3)
		for i, b := range in[0].Data {
			out[i] = b + 1
		}
		return []sharednode.StageTensor{{Tensor: u8Spec("ea"), Data: out}}, nil
	})
	startDonor("slice-b", map[string]sharedproto.TensorSpec{"routed": u8Spec("routed")}, func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		if !bytes.Equal(in[0].Data, []byte{10, 20, 30}) {
			return nil, errors.New("unexpected slice-b input")
		}
		out := make([]byte, 3)
		for i, b := range in[0].Data {
			out[i] = b + 2
		}
		return []sharednode.StageTensor{{Tensor: u8Spec("eb"), Data: out}}, nil
	})
	startDonor("combine", map[string]sharedproto.TensorSpec{
		"ea": u8Spec("ea"), "eb": u8Spec("eb"), "ec": u8Spec("ec"),
	}, func(in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		byName := map[string][]byte{}
		for _, tensor := range in {
			byName[tensor.Tensor.Name] = tensor.Data
		}
		if !bytes.Equal(byName["ea"], []byte{11, 21, 31}) ||
			!bytes.Equal(byName["eb"], []byte{12, 22, 32}) ||
			!bytes.Equal(byName["ec"], []byte{0, 0, 0}) {
			return nil, errors.New("unexpected combine inputs")
		}
		out := make([]byte, 12)
		for i := 0; i < 3; i++ {
			v := uint32(byName["ea"][i]) + uint32(byName["eb"][i]) + uint32(byName["ec"][i])
			binary.LittleEndian.PutUint32(out[i*4:], v)
		}
		return []sharednode.StageTensor{{
			Tensor: sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{3}}, Data: out,
		}}, nil
	})

	resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{7, 8, 9},
		Descriptor: desc, MaxContext: 1024, DeadlineMs: 5000,
		StageMemory: map[string]uint64{"router": 8, "slice-a": 8, "slice-b": 8, "slice-c": 8, "combine": 8},
		Routes:      routes,
	})
	if err != nil {
		t.Fatalf("MoE pipeline request: %v", err)
	}
	wantTokens := []uint64{23, 43, 63}
	if len(resp.OutputTokens) != 3 || resp.OutputTokens[0] != 23 || resp.OutputTokens[1] != 43 || resp.OutputTokens[2] != 63 {
		t.Fatalf("MoE output tokens = %v, want %v", resp.OutputTokens, wantTokens)
	}
	if len(resp.Stages) != 4 {
		t.Fatalf("MoE executed stages = %+v, want router/slice-a/slice-b/combine", resp.Stages)
	}
	stageSet := map[string]bool{}
	donorSet := map[string]bool{}
	for _, sr := range resp.Stages {
		stageSet[sr.Stage] = true
		if sr.Receipt == nil || sr.Receipt.Direction != "peer_served_us" || sr.LeaseID == "" {
			t.Fatalf("MoE stage result missing receipt: %+v", sr)
		}
		if donorSet[sr.DonorID] {
			t.Fatalf("MoE stage reused donor %s", sr.DonorID)
		}
		donorSet[sr.DonorID] = true
	}
	if !stageSet["router"] || !stageSet["slice-a"] || !stageSet["slice-b"] || !stageSet["combine"] || stageSet["slice-c"] {
		t.Fatalf("MoE stage selection = %+v", resp.Stages)
	}
	seenDonors := map[string]int{}
	for i := 0; i < 4; i++ {
		select {
		case d := <-doneCh:
			if d.err != nil {
				t.Fatalf("MoE donor %s: %v", d.id, d.err)
			}
			seenDonors[d.id]++
		case <-time.After(2 * time.Second):
			t.Fatal("MoE donor did not finish")
		}
	}
	if seenDonors["router"] != 1 || seenDonors["slice-a"] != 1 || seenDonors["slice-b"] != 1 || seenDonors["combine"] != 1 || seenDonors["slice-c"] != 0 {
		t.Fatalf("MoE donor execution counts = %+v", seenDonors)
	}
	events := log.List(5)
	if len(events) != 1 || events[0].Outcome != "completed" || events[0].Tokens != 3 {
		t.Fatalf("MoE activity = %+v", events)
	}
}

func TestMoESelectionRejectsInvalidRoutingTensors(t *testing.T) {
	group := moePipelineDescriptor().Experts[0]
	actual := sharedproto.TensorSpec{Name: "route", DType: "u32", Shape: []uint64{3}}
	makeRouting := func(vals ...uint32) []byte {
		out := make([]byte, 4*len(vals))
		for i, v := range vals {
			binary.LittleEndian.PutUint32(out[i*4:], v)
		}
		return out
	}
	sel, err := selectExpertSlices(actual, makeRouting(0, 2, 1), group)
	if err != nil || !sel["slice-a"] || !sel["slice-b"] || sel["slice-c"] {
		t.Fatalf("valid selection = %+v err=%v", sel, err)
	}
	for name, data := range map[string][]byte{
		"expert out of range": makeRouting(0, 6, 1),
		"empty routing data":  nil,
		"short data":          {1, 2, 3},
	} {
		if _, err := selectExpertSlices(actual, data, group); !errors.Is(err, ErrUnsupportedOutput) {
			t.Fatalf("%s error = %v, want ErrUnsupportedOutput", name, err)
		}
	}
	// Duplicate expert IDs within one token's top-k fail closed.
	top2 := group
	top2.TopK = 2
	if _, err := selectExpertSlices(actual, makeRouting(1, 1, 2, 3, 4, 5), top2); !errors.Is(err, ErrUnsupportedOutput) {
		t.Fatalf("duplicate top-k error = %v", err)
	}
	// Non-integer routing tensor fails closed.
	badSpec := sharedproto.TensorSpec{Name: "route", DType: "f32", Shape: []uint64{3}}
	if _, err := selectExpertSlices(badSpec, makeRouting(0, 1, 2), group); !errors.Is(err, ErrUnsupportedOutput) {
		t.Fatalf("float routing error = %v", err)
	}
}

func TestRequestPipelineSharedRetriesFailedStageWithCheckpointRef(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }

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
	embedRoute := pipelineTestRoute(ids[0], "embed", "session-retry-embed1", ts.URL, now)
	failRoute := pipelineTestRoute(ids[1], "head", "session-retry-head01", ts.URL, now)
	failRoute.RTTMs = 1
	okRoute := pipelineTestRoute(ids[2], "head", "session-retry-head02", ts.URL, now)
	okRoute.RTTMs = 50

	svc := testService(t)
	svc.Now = clock
	svc.HTTP = ts.Client()
	localKey := testKey(1)
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "retry-ledger.json"), testNodeID(localKey), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 8,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	promptTokens := []uint64{7, 8, 9}
	inputSpec := sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{3}}
	hiddenSpec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{3}}
	tokenSpec := sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{3}}

	checkpoints := make(chan string, 4)
	startDonor := func(route warmroute.RouteEntry, key ed25519.PrivateKey, inSpec, outSpec sharedproto.TensorSpec, transform func([]byte) ([]byte, error)) <-chan error {
		ch := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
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
				Manifest: manifest, Stage: route.Stage, Tensor: inSpec, OutputTensor: &outSpec,
				DonorKey: key, Now: clock, Transform: transform,
				Admit: func(offer *sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
					if route.Stage == "head" {
						checkpoints <- offer.CheckpointRef
					}
					return &sharednode.DonorGrant{
						LeaseID:    "lease-retry-" + strings.TrimPrefix(route.SessionID, "session-retry-"),
						ContextLen: 1024, ExpiresMs: 5000,
					}, ""
				},
			})
			ch <- err
		}()
		return ch
	}
	waitErr := func(name string, ch <-chan error) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(8 * time.Second):
			t.Fatalf("%s donor timed out", name)
			return nil
		}
	}
	embedErr := startDonor(embedRoute, keys[0], inputSpec, hiddenSpec, func(in []byte) ([]byte, error) {
		if len(in) != 24 {
			return nil, errors.New("unexpected input length")
		}
		out := make([]byte, 3)
		for i := 0; i < 3; i++ {
			out[i] = byte(binary.LittleEndian.Uint64(in[i*8:]) & 0xff)
		}
		return out, nil
	})
	failErr := startDonor(failRoute, keys[1], hiddenSpec, tokenSpec, func([]byte) ([]byte, error) {
		return nil, errors.New("injected donor failure")
	})
	okErr := startDonor(okRoute, keys[2], hiddenSpec, tokenSpec, func(in []byte) ([]byte, error) {
		if len(in) != 3 {
			return nil, errors.New("unexpected hidden length")
		}
		out := make([]byte, 12)
		for i := 0; i < 3; i++ {
			binary.LittleEndian.PutUint32(out[i*4:], uint32(in[i])+3)
		}
		return out, nil
	})

	resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: promptTokens,
		Descriptor: testPipelineDescriptor(), MaxContext: 1024, DeadlineMs: 8000,
		StageMemory: map[string]uint64{"embed": 8, "head": 16},
		Routes:      []warmroute.RouteEntry{embedRoute, failRoute, okRoute},
		MaxAttempts: 2,
	})
	if err != nil {
		t.Fatalf("pipeline retry request: %v", err)
	}
	if err := waitErr("embed", embedErr); err != nil {
		t.Fatalf("embed donor: %v", err)
	}
	if err := waitErr("failed head", failErr); err == nil {
		t.Fatal("injected failing head donor unexpectedly succeeded")
	}
	if err := waitErr("retry head", okErr); err != nil {
		t.Fatalf("retry head donor: %v", err)
	}
	if len(resp.OutputTokens) != 3 || resp.OutputTokens[0] != 10 || resp.OutputTokens[1] != 11 || resp.OutputTokens[2] != 12 {
		t.Fatalf("retry output tokens = %v", resp.OutputTokens)
	}
	if len(resp.Stages) != 2 || resp.Stages[0].Attempts != 1 || resp.Stages[1].Attempts != 2 ||
		resp.Stages[1].DonorID != ids[2] || resp.Stages[1].Stage != "head" {
		t.Fatalf("retry stage metadata = %+v", resp.Stages)
	}
	for _, stageRes := range resp.Stages {
		if !strings.HasPrefix(stageRes.CheckpointRef, "ckpt:") || len(stageRes.CheckpointRef) != len("ckpt:")+64 {
			t.Fatalf("stage checkpoint ref = %q", stageRes.CheckpointRef)
		}
	}
	if resp.Stages[0].CheckpointRef == resp.Stages[1].CheckpointRef {
		t.Fatal("distinct stages produced identical checkpoint refs")
	}
	// Both head attempts received the same recompute input checkpoint ref.
	first := <-checkpoints
	second := <-checkpoints
	if first == "" || first != second || !strings.HasPrefix(first, "ckpt:") {
		t.Fatalf("head attempt checkpoint refs = %q / %q", first, second)
	}
}

func TestRequestPipelineSharedStageAttemptTimeoutRetriesStalledDonor(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }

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
	embedRoute := pipelineTestRoute(ids[0], "embed", "session-timeout-embed1", ts.URL, now)
	stallRoute := pipelineTestRoute(ids[1], "head", "session-timeout-head01", ts.URL, now)
	stallRoute.RTTMs = 1
	okRoute := pipelineTestRoute(ids[2], "head", "session-timeout-head02", ts.URL, now)
	okRoute.RTTMs = 50

	svc := testService(t)
	svc.Now = clock
	svc.HTTP = ts.Client()
	localKey := testKey(1)
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "timeout-ledger.json"), testNodeID(localKey), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 8,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	promptTokens := []uint64{7, 8, 9}
	inputSpec := sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{3}}
	hiddenSpec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{3}}
	tokenSpec := sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{3}}
	releaseStall := make(chan struct{})

	startDonor := func(route warmroute.RouteEntry, key ed25519.PrivateKey, inSpec, outSpec sharedproto.TensorSpec, transform func([]byte) ([]byte, error)) <-chan error {
		ch := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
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
				Manifest: manifest, Stage: route.Stage, Tensor: inSpec, OutputTensor: &outSpec,
				DonorKey: key, Now: clock, Transform: transform,
				Admit: func(*sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
					return &sharednode.DonorGrant{
						LeaseID:    "lease-timeout-" + strings.TrimPrefix(route.SessionID, "session-timeout-"),
						ContextLen: 1024, ExpiresMs: 5000,
					}, ""
				},
			})
			ch <- err
		}()
		return ch
	}
	waitErr := func(name string, ch <-chan error) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(8 * time.Second):
			t.Fatalf("%s donor timed out", name)
			return nil
		}
	}
	embedErr := startDonor(embedRoute, keys[0], inputSpec, hiddenSpec, func(in []byte) ([]byte, error) {
		out := make([]byte, 3)
		for i := 0; i < 3; i++ {
			out[i] = byte(binary.LittleEndian.Uint64(in[i*8:]) & 0xff)
		}
		return out, nil
	})
	stallErr := startDonor(stallRoute, keys[1], hiddenSpec, tokenSpec, func([]byte) ([]byte, error) {
		select {
		case <-releaseStall:
			return nil, errors.New("released stalled donor")
		case <-time.After(5 * time.Second):
			return nil, errors.New("stalled donor watchdog")
		}
	})
	okErr := startDonor(okRoute, keys[2], hiddenSpec, tokenSpec, func(in []byte) ([]byte, error) {
		out := make([]byte, 12)
		for i := 0; i < 3; i++ {
			binary.LittleEndian.PutUint32(out[i*4:], uint32(in[i])+3)
		}
		return out, nil
	})

	started := time.Now()
	resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: promptTokens,
		Descriptor: testPipelineDescriptor(), MaxContext: 1024, DeadlineMs: 8000,
		StageMemory: map[string]uint64{"embed": 8, "head": 16},
		Routes:      []warmroute.RouteEntry{embedRoute, stallRoute, okRoute},
		MaxAttempts: 2, StageAttemptTimeoutMs: 1000,
	})
	elapsed := time.Since(started)
	close(releaseStall)
	if err != nil {
		t.Fatalf("pipeline timeout retry request: %v", err)
	}
	if err := waitErr("embed", embedErr); err != nil {
		t.Fatalf("embed donor: %v", err)
	}
	if err := waitErr("stalled head", stallErr); err == nil {
		t.Fatal("stalled head donor unexpectedly succeeded")
	}
	if err := waitErr("retry head", okErr); err != nil {
		t.Fatalf("retry head donor: %v", err)
	}
	if len(resp.OutputTokens) != 3 || resp.OutputTokens[0] != 10 || resp.OutputTokens[1] != 11 || resp.OutputTokens[2] != 12 {
		t.Fatalf("timeout retry output tokens = %v", resp.OutputTokens)
	}
	if len(resp.Stages) != 2 || resp.Stages[0].Attempts != 1 || resp.Stages[1].Attempts != 2 ||
		resp.Stages[1].DonorID != ids[2] || resp.Stages[1].Stage != "head" {
		t.Fatalf("timeout retry stage metadata = %+v", resp.Stages)
	}
	if elapsed < time.Second || elapsed >= 4*time.Second {
		t.Fatalf("timeout retry elapsed = %s, want [1s, 4s)", elapsed)
	}
}

func TestRequestPipelineSharedExcludesFailedDonorFromLaterDecodeSteps(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }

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
	embedRoute := pipelineTestRoute(ids[0], "embed", "session-exclude-embed1", ts.URL, now)
	stallRoute := pipelineTestRoute(ids[1], "head", "session-exclude-head01", ts.URL, now)
	stallRoute.RTTMs = 1
	okRoute := pipelineTestRoute(ids[2], "head", "session-exclude-head02", ts.URL, now)
	okRoute.RTTMs = 50

	svc := testService(t)
	svc.Now = clock
	svc.HTTP = ts.Client()
	localKey := testKey(1)
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "exclude-ledger.json"), testNodeID(localKey), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 16,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	inputSpec := sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{1}}
	hiddenSpec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{1}}
	tokenSpec := sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{1}}
	releaseStall := make(chan struct{})
	const steps = 2

	startLoopDonor := func(route warmroute.RouteEntry, key ed25519.PrivateKey, inSpec, outSpec sharedproto.TensorSpec,
		transform func([]byte) ([]byte, error), sessions int) <-chan error {
		ch := make(chan error, 1)
		go func() {
			for i := 0; i < sessions; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
					RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
					Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
					IdentityKey: key,
					HTTP:        ts.Client(), Wait: 50 * time.Millisecond, Now: clock,
				})
				if err != nil {
					cancel()
					ch <- err
					return
				}
				_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
					Manifest: manifest, Stage: route.Stage, Tensor: inSpec, OutputTensor: &outSpec,
					DonorKey: key, Now: clock, Transform: transform,
					ValidateInputs: func(got []sharednode.StageTensor) error {
						if len(got) != 1 || got[0].Tensor.Name != inSpec.Name || got[0].Tensor.DType != inSpec.DType ||
							len(got[0].Tensor.Shape) != 1 || got[0].Tensor.Shape[0] == 0 {
							return errors.New("unexpected input tensor")
						}
						return nil
					},
					Admit: func(*sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
						return &sharednode.DonorGrant{
							LeaseID:    "lease-exclude-" + strings.TrimPrefix(route.SessionID, "session-exclude-") + "-" + string(rune('a'+i)),
							ContextLen: 1024, ExpiresMs: 5000,
						}, ""
					},
				})
				peer.Close()
				cancel()
				if err != nil {
					ch <- err
					return
				}
			}
			ch <- nil
		}()
		return ch
	}
	waitErr := func(name string, ch <-chan error) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(8 * time.Second):
			t.Fatalf("%s donor timed out", name)
			return nil
		}
	}
	embedTransform := func(in []byte) ([]byte, error) {
		n := len(in) / 8
		if n == 0 || len(in)%8 != 0 {
			return nil, errors.New("bad prompt input")
		}
		out := make([]byte, n)
		for i := 0; i < n; i++ {
			out[i] = byte(binary.LittleEndian.Uint64(in[i*8:]))
		}
		return out, nil
	}
	headTransform := func(in []byte) ([]byte, error) {
		if len(in) == 0 {
			return nil, errors.New("bad hidden input")
		}
		out := make([]byte, len(in)*4)
		for i, h := range in {
			binary.LittleEndian.PutUint32(out[i*4:], uint32(h)+3)
		}
		return out, nil
	}
	embedErr := startLoopDonor(embedRoute, keys[0], inputSpec, hiddenSpec, embedTransform, steps)
	stallErr := startLoopDonor(stallRoute, keys[1], hiddenSpec, tokenSpec, func([]byte) ([]byte, error) {
		select {
		case <-releaseStall:
			return nil, errors.New("released stalled donor")
		case <-time.After(5 * time.Second):
			return nil, errors.New("stalled donor watchdog")
		}
	}, 1)
	okErr := startLoopDonor(okRoute, keys[2], hiddenSpec, tokenSpec, headTransform, steps)

	resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{7},
		Descriptor: testPipelineDescriptor(), MaxContext: 1024, DeadlineMs: 8000,
		StageMemory: map[string]uint64{"embed": 8, "head": 16},
		Routes:      []warmroute.RouteEntry{embedRoute, stallRoute, okRoute},
		DecodeSteps: steps, MaxAttempts: 2, StageAttemptTimeoutMs: 1000,
	})
	close(releaseStall)
	if err != nil {
		t.Fatalf("decode pipeline retry request: %v", err)
	}
	if err := waitErr("embed", embedErr); err != nil {
		t.Fatalf("embed donor: %v", err)
	}
	if err := waitErr("stalled head", stallErr); err == nil {
		t.Fatal("stalled head donor unexpectedly succeeded")
	}
	if err := waitErr("ok head", okErr); err != nil {
		t.Fatalf("ok head donor: %v", err)
	}
	if resp.DecodeSteps != steps || len(resp.StepOutputs) != steps || len(resp.OutputTokens) != 1 || resp.OutputTokens[0] != 13 {
		t.Fatalf("decode response = steps=%d stepOutputs=%v final=%v", resp.DecodeSteps, resp.StepOutputs, resp.OutputTokens)
	}
	wantSteps := [][]uint64{{10}, {13}}
	for i := range wantSteps {
		if len(resp.StepOutputs[i]) != len(wantSteps[i]) {
			t.Fatalf("step %d outputs = %v, want %v", i+1, resp.StepOutputs[i], wantSteps[i])
		}
		for j := range wantSteps[i] {
			if resp.StepOutputs[i][j] != wantSteps[i][j] {
				t.Fatalf("step %d outputs = %v, want %v", i+1, resp.StepOutputs[i], wantSteps[i])
			}
		}
	}
	if len(resp.Stages) != 2*steps {
		t.Fatalf("stage result count = %d, want %d", len(resp.Stages), 2*steps)
	}
	headStep1 := resp.Stages[1]
	headStep2 := resp.Stages[3]
	if headStep1.Stage != "head" || headStep1.Step != 1 || headStep1.DonorID != ids[2] || headStep1.Attempts != 2 {
		t.Fatalf("head step 1 result = %+v", headStep1)
	}
	if headStep2.Stage != "head" || headStep2.Step != 2 || headStep2.DonorID != ids[2] || headStep2.Attempts != 1 {
		t.Fatalf("head step 2 result = %+v, failed donor should be excluded after step 1", headStep2)
	}
}

func statefulPipelineDescriptor() *pipeline.Descriptor {
	seq := []pipeline.ShapeDim{{Sequence: true}}
	fixed := func(n uint64) []pipeline.ShapeDim { return []pipeline.ShapeDim{{Fixed: n}} }
	return &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
		Stages: []pipeline.Stage{
			{
				ID: "embed", Order: 0, GraphFile: "embed.onnx",
				Inputs: []pipeline.TensorSpec{
					{Name: "input_ids", DType: "i64", Shape: seq},
					{Name: "hidden_state", DType: "u8", Shape: fixed(1)},
				},
				Outputs: []pipeline.TensorSpec{
					{Name: "hidden", DType: "u8", Shape: seq},
					{Name: "hidden_state_out", DType: "u8", Shape: fixed(1)},
				},
				Ops: []string{"Gather", "Add"}, MaxBatch: 4, ContextMax: 1024,
				States: []pipeline.StateBinding{{Key: "hidden0", Kind: pipeline.StateKindHidden, Input: "hidden_state", Output: "hidden_state_out"}},
			},
			{
				ID: "head", Order: 1, GraphFile: "head.onnx",
				Inputs: []pipeline.TensorSpec{
					{Name: "hidden", DType: "u8", Shape: seq},
					{Name: "kv_cache", DType: "u8", Shape: fixed(2)},
				},
				Outputs: []pipeline.TensorSpec{
					{Name: "tokens", DType: "u32", Shape: seq},
					{Name: "kv_cache_out", DType: "u8", Shape: fixed(2)},
				},
				Ops: []string{"MatMul"}, MaxBatch: 4, ContextMax: 1024,
				States: []pipeline.StateBinding{{Key: "kv0", Kind: pipeline.StateKindKV, Input: "kv_cache", Output: "kv_cache_out"}},
			},
		},
		Edges: []pipeline.Edge{{From: "embed", To: "head"}},
	}
}

func TestRequestPipelineSharedCarriesExplicitStateAcrossDecodeSteps(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)

	_, key1, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, key2, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	id1 := identity.NodeID(key1.Public().(ed25519.PublicKey))
	id2 := identity.NodeID(key2.Public().(ed25519.PublicKey))
	embedRoute := pipelineTestRoute(id1, "embed", "session-state-embed1", ts.URL, now)
	headRoute := pipelineTestRoute(id2, "head", "session-state-head01", ts.URL, now)

	svc := testService(t)
	svc.Now = clock
	svc.HTTP = ts.Client()
	localKey := testKey(1)
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "state-ledger.json"), testNodeID(localKey), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 32,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger

	const steps = 3
	startLoopDonor := func(route warmroute.RouteEntry, key ed25519.PrivateKey, validate func([]sharednode.StageTensor) error,
		exec func(int, []sharednode.StageTensor) ([]sharednode.StageTensor, error)) <-chan error {
		ch := make(chan error, 1)
		echo := sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{1}}
		go func() {
			for step := 0; step < steps; step++ {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
					RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
					Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
					IdentityKey: key,
					HTTP:        ts.Client(), Wait: 50 * time.Millisecond, Now: clock,
				})
				if err != nil {
					cancel()
					ch <- err
					return
				}
				_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
					Manifest: manifest, Stage: route.Stage, Tensor: echo, DonorKey: key, Now: clock,
					ValidateInputs: validate,
					ExecuteTensors: sharednode.MultiStageExecutorFunc(func(_ context.Context, _ string, in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
						return exec(step, in)
					}),
				})
				peer.Close()
				cancel()
				if err != nil {
					ch <- err
					return
				}
			}
			ch <- nil
		}()
		return ch
	}
	seenEmbedState := make(chan []byte, steps)
	seenHeadKV := make(chan []byte, steps)
	embedErr := startLoopDonor(embedRoute, key1, func(got []sharednode.StageTensor) error {
		if len(got) != 2 {
			return errors.New("embed input count")
		}
		byName := map[string]sharednode.StageTensor{}
		for _, in := range got {
			byName[in.Tensor.Name] = in
		}
		in, ok1 := byName["input_ids"]
		state, ok2 := byName["hidden_state"]
		if !ok1 || !ok2 || in.Tensor.DType != "i64" || len(in.Tensor.Shape) != 1 || in.Tensor.Shape[0] == 0 ||
			state.Tensor.DType != "u8" || len(state.Tensor.Shape) != 1 || state.Tensor.Shape[0] != 1 || len(state.Data) != 1 {
			return errors.New("embed input specs")
		}
		return nil
	}, func(step int, in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		byName := map[string]sharednode.StageTensor{}
		for _, tensor := range in {
			byName[tensor.Tensor.Name] = tensor
		}
		ids := byName["input_ids"]
		state := byName["hidden_state"]
		tokenCount := len(ids.Data) / 8
		if tokenCount == 0 || len(ids.Data)%8 != 0 || len(state.Data) != 1 {
			return nil, errors.New("bad embed input")
		}
		wantState := byte(step)
		if state.Data[0] != wantState {
			return nil, errors.New("unexpected embed state input")
		}
		seenEmbedState <- append([]byte(nil), state.Data...)
		hidden := make([]byte, tokenCount)
		for i := 0; i < tokenCount; i++ {
			tok := binary.LittleEndian.Uint64(ids.Data[i*8:])
			hidden[i] = byte(tok) + wantState + 1
		}
		return []sharednode.StageTensor{
			{Tensor: sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{uint64(tokenCount)}}, Data: hidden},
			{Tensor: sharedproto.TensorSpec{Name: "hidden_state_out", DType: "u8", Shape: []uint64{1}}, Data: []byte{wantState + 1}},
		}, nil
	})
	headErr := startLoopDonor(headRoute, key2, func(got []sharednode.StageTensor) error {
		if len(got) != 2 {
			return errors.New("head input count")
		}
		byName := map[string]sharednode.StageTensor{}
		for _, in := range got {
			byName[in.Tensor.Name] = in
		}
		hidden, ok1 := byName["hidden"]
		kv, ok2 := byName["kv_cache"]
		if !ok1 || !ok2 || hidden.Tensor.DType != "u8" || len(hidden.Tensor.Shape) != 1 || hidden.Tensor.Shape[0] == 0 ||
			kv.Tensor.DType != "u8" || len(kv.Tensor.Shape) != 1 || kv.Tensor.Shape[0] != 2 || len(kv.Data) != 2 {
			return errors.New("head input specs")
		}
		return nil
	}, func(step int, in []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
		byName := map[string]sharednode.StageTensor{}
		for _, tensor := range in {
			byName[tensor.Tensor.Name] = tensor
		}
		hidden := byName["hidden"]
		kv := byName["kv_cache"]
		if len(hidden.Data) == 0 || len(kv.Data) != 2 {
			return nil, errors.New("bad head input")
		}
		wantKV := [2]byte{byte(step), 0}
		switch step {
		case 1:
			wantKV = [2]byte{1, 9}
		case 2:
			wantKV = [2]byte{2, 12}
		}
		if kv.Data[0] != wantKV[0] || kv.Data[1] != wantKV[1] {
			return nil, errors.New("unexpected kv state input")
		}
		seenHeadKV <- append([]byte(nil), kv.Data...)
		tokens := make([]byte, len(hidden.Data)*4)
		for i, h := range hidden.Data {
			binary.LittleEndian.PutUint32(tokens[i*4:], uint32(h)+uint32(kv.Data[0])+1)
		}
		kvOut := []byte{kv.Data[0] + 1, hidden.Data[len(hidden.Data)-1]}
		return []sharednode.StageTensor{
			{Tensor: sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{uint64(len(hidden.Data))}}, Data: tokens},
			{Tensor: sharedproto.TensorSpec{Name: "kv_cache_out", DType: "u8", Shape: []uint64{2}}, Data: kvOut},
		}, nil
	})

	resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{7, 8},
		Descriptor: statefulPipelineDescriptor(), MaxContext: 1024, DeadlineMs: 12000,
		StageMemory: map[string]uint64{"embed": 8, "head": 16},
		Routes:      []warmroute.RouteEntry{embedRoute, headRoute},
		DecodeSteps: steps, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("stateful pipeline request: %v", err)
	}
	waitDonor := func(name string, ch <-chan error) {
		t.Helper()
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s donor: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s donor timed out", name)
		}
	}
	waitDonor("embed", embedErr)
	waitDonor("head", headErr)

	if resp.DecodeSteps != steps || len(resp.StepOutputs) != steps {
		t.Fatalf("decode metadata = steps=%d stepOutputs=%v", resp.DecodeSteps, resp.StepOutputs)
	}
	wantSteps := [][]uint64{{9, 10}, {14}, {20}}
	for i := range wantSteps {
		if len(resp.StepOutputs[i]) != len(wantSteps[i]) {
			t.Fatalf("step %d outputs = %v, want %v", i+1, resp.StepOutputs[i], wantSteps[i])
		}
		for j := range wantSteps[i] {
			if resp.StepOutputs[i][j] != wantSteps[i][j] {
				t.Fatalf("step %d outputs = %v, want %v", i+1, resp.StepOutputs[i], wantSteps[i])
			}
		}
	}
	if len(resp.OutputTokens) != 1 || resp.OutputTokens[0] != 20 {
		t.Fatalf("final output tokens = %v, want [20]", resp.OutputTokens)
	}
	if len(resp.Stages) != 2*steps {
		t.Fatalf("stage result count = %d, want %d", len(resp.Stages), 2*steps)
	}
	checkpoints := map[string]bool{}
	for i, sr := range resp.Stages {
		wantStage := "embed"
		wantStep := uint32(i/2 + 1)
		if i%2 == 1 {
			wantStage = "head"
		}
		if sr.Stage != wantStage || sr.Step != wantStep || sr.Receipt == nil || sr.Attempts != 1 {
			t.Fatalf("stage result %d = %+v", i, sr)
		}
		if !strings.HasPrefix(sr.CheckpointRef, "ckpt:") || len(sr.CheckpointRef) != len("ckpt:")+64 {
			t.Fatalf("stage result %d checkpoint = %q", i, sr.CheckpointRef)
		}
		if checkpoints[sr.CheckpointRef] {
			t.Fatalf("duplicate checkpoint ref %q at stage result %d", sr.CheckpointRef, i)
		}
		checkpoints[sr.CheckpointRef] = true
	}
	for i, want := range [][]byte{{0}, {1}, {2}} {
		select {
		case got := <-seenEmbedState:
			if len(got) != 1 || got[0] != want[0] {
				t.Fatalf("embed state step %d = %v, want %v", i+1, got, want)
			}
		default:
			t.Fatalf("embed state step %d was not observed", i+1)
		}
	}
	wantKV := [][]byte{{0, 0}, {1, 9}, {2, 12}}
	for i, want := range wantKV {
		select {
		case got := <-seenHeadKV:
			if !bytes.Equal(got, want) {
				t.Fatalf("head kv step %d = %v, want %v", i+1, got, want)
			}
		default:
			t.Fatalf("head kv step %d was not observed", i+1)
		}
	}
}

func TestRequestPipelineSharedSamplesFloatLogits(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	manifest := "man:" + strings.Repeat("a", 64)
	templateHash := "sha256:" + strings.Repeat("b", 64)
	_, donorKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorID := identity.NodeID(donorKey.Public().(ed25519.PublicKey))
	route := pipelineTestRoute(donorID, "head", "session-logits-head1", ts.URL, now)

	svc := testService(t)
	svc.Now = clock
	svc.HTTP = ts.Client()
	localKey := testKey(1)
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "logits-ledger.json"), testNodeID(localKey), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 8,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger
	seq := []pipeline.ShapeDim{{Sequence: true}, {Fixed: 4}}
	desc := &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
		Stages: []pipeline.Stage{{
			ID: "head", GraphFile: "head.onnx",
			Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: []pipeline.ShapeDim{{Sequence: true}}}},
			Outputs: []pipeline.TensorSpec{{Name: "logits", DType: "f32", Shape: seq}},
			Ops:     []string{"MatMul"}, MaxBatch: 4, ContextMax: 1024,
		}},
	}
	logitsData := f32LogitsData([]float32{9, 8, 7, 6}, []float32{0.1, 3.0, 2.0, 0.5})
	donorErr := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		peer, err := sharednet.OpenPeer(ctx, sharednet.PeerConfig{
			RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, SessionID: route.SessionID,
			Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline,
			IdentityKey: donorKey,
			HTTP:        ts.Client(), Wait: 50 * time.Millisecond, Now: clock,
		})
		if err != nil {
			donorErr <- err
			return
		}
		defer peer.Close()
		_, err = sharednode.ServeStageDonor(ctx, peer, sharednode.StageDonor{
			Manifest: manifest, Stage: "head", DonorKey: donorKey, Now: clock,
			Tensor: sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{1}},
			ValidateInput: func(spec sharedproto.TensorSpec) error {
				if spec.Name != "input_ids" || spec.DType != "i64" || len(spec.Shape) != 1 || spec.Shape[0] != 2 {
					return errors.New("unexpected input spec")
				}
				return nil
			},
			Execute: sharednode.StageExecutorFunc(func(_ context.Context, _ string, in sharedproto.TensorSpec, data []byte) (sharedproto.TensorSpec, []byte, error) {
				if len(data) != 16 || len(in.Shape) != 1 || in.Shape[0] != 2 {
					return sharedproto.TensorSpec{}, nil, errors.New("unexpected logits input")
				}
				return sharedproto.TensorSpec{Name: "logits", DType: "f32", Shape: []uint64{2, 4}}, append([]byte(nil), logitsData...), nil
			}),
		})
		donorErr <- err
	}()
	resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{7, 8},
		Descriptor: desc, MaxContext: 1024, DeadlineMs: 5000,
		StageMemory: map[string]uint64{"head": 16}, Routes: []warmroute.RouteEntry{route},
	})
	if err != nil {
		t.Fatalf("logits pipeline request: %v", err)
	}
	if len(resp.OutputTokens) != 1 || resp.OutputTokens[0] != 1 {
		t.Fatalf("sampled logits tokens = %v, want [1]", resp.OutputTokens)
	}
	if len(resp.Stages) != 1 || resp.Stages[0].Stage != "head" || resp.Stages[0].Receipt == nil {
		t.Fatalf("logits pipeline stages = %+v", resp.Stages)
	}
	select {
	case err := <-donorErr:
		if err != nil {
			t.Fatalf("logits donor: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("logits donor timed out")
	}
}

type failStageOutputSendLink struct {
	link      sharednode.Link
	remaining int
	failed    bool
	err       error
}

func (l *failStageOutputSendLink) SendMessage(ctx context.Context, msg *sharedproto.Message) error {
	if msg != nil && (msg.Type == sharedproto.TypeStageOutput || msg.Type == sharedproto.TypeStageOutputChunk) {
		if l.remaining <= 0 && !l.failed {
			l.failed = true
			return l.err
		}
		l.remaining--
	}
	return l.link.SendMessage(ctx, msg)
}

func (l *failStageOutputSendLink) RecvMessage(ctx context.Context) (*sharedproto.Message, error) {
	return l.link.RecvMessage(ctx)
}

func TestRequestPipelineSharedResumesPartialStageOutputOnChunkFailure(t *testing.T) {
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
	embedPrimary := pipelineTestRoute(ids[0], "embed", "session-resume-embed1", ts.URL, now)
	embedPrimary.RTTMs = 1
	embedAlt := pipelineTestRoute(ids[1], "embed", "session-resume-embed2", ts.URL, now)
	embedAlt.RTTMs = 80
	headRoute := pipelineTestRoute(ids[2], "head", "session-resume-head01", ts.URL, now)
	svc := testService(t)
	svc.Now = clock
	svc.HTTP = ts.Client()
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "resume-ledger.json"), testNodeID(testKey(1)), reciprocity.Config{
		HalfLife: 30 * 24 * time.Hour, MaxPeerBalance: 1000, DailyCreditCap: 1000,
		DailyDiminishThreshold: 1000, DiminishFactor: 0.5, MaxReceiptsPerPeer: 8,
		Weights: map[string]float64{reciprocity.KindGenSteps: 1, reciprocity.KindStageSteps: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Ledger = ledger

	bigLen := 2*sharedproto.MaxStageChunkBytes + 4096
	makeHidden := func() []byte {
		out := make([]byte, bigLen)
		for i := range out {
			out[i] = byte((i*11 + 3) % 251)
		}
		return out
	}
	hiddenSpec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{uint64(bigLen)}}
	tokenSpec := sharedproto.TensorSpec{Name: "tokens", DType: "u32", Shape: []uint64{3}}

	startDonor := func(route warmroute.RouteEntry, key ed25519.PrivateKey, wrap func(sharednode.Link) sharednode.Link,
		validate func(sharedproto.TensorSpec) error,
		exec func() (sharedproto.TensorSpec, []byte, error)) <-chan error {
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
			var link sharednode.Link = peer
			if wrap != nil {
				link = wrap(peer)
			}
			_, err = sharednode.ServeStageDonor(ctx, link, sharednode.StageDonor{
				Manifest: manifest, Stage: route.Stage, DonorKey: key, Now: clock,
				Tensor:        sharedproto.TensorSpec{Name: "input_ids", DType: "i64", Shape: []uint64{3}},
				ValidateInput: validate,
				Execute: sharednode.StageExecutorFunc(func(_ context.Context, _ string, in sharedproto.TensorSpec, data []byte) (sharedproto.TensorSpec, []byte, error) {
					if in.Name != "input_ids" && in.Name != "hidden" {
						return sharedproto.TensorSpec{}, nil, errors.New("unexpected stage input")
					}
					if in.Name == "input_ids" && len(data) != 24 {
						return sharedproto.TensorSpec{}, nil, errors.New("bad token input")
					}
					if in.Name == "hidden" && len(data) != bigLen {
						return sharedproto.TensorSpec{}, nil, errors.New("bad hidden input")
					}
					return exec()
				}),
			})
			ch <- err
		}()
		return ch
	}
	embedInput := func(spec sharedproto.TensorSpec) error {
		if spec.Name != "input_ids" || spec.DType != "i64" || len(spec.Shape) != 1 || spec.Shape[0] != 3 {
			return errors.New("bad embed input spec")
		}
		return nil
	}
	headInput := func(spec sharedproto.TensorSpec) error {
		if spec.Name != "hidden" || spec.DType != "u8" || len(spec.Shape) != 1 || spec.Shape[0] != uint64(bigLen) {
			return errors.New("bad head input spec")
		}
		return nil
	}
	var sendErr error
	primaryEmbedErr := startDonor(embedPrimary, keys[0], func(link sharednode.Link) sharednode.Link {
		sendErr = errors.New("injected output preemption")
		return &failStageOutputSendLink{link: link, remaining: 2, err: sendErr}
	}, embedInput, func() (sharedproto.TensorSpec, []byte, error) {
		return hiddenSpec, makeHidden(), nil
	})
	altEmbedErr := startDonor(embedAlt, keys[1], nil, embedInput, func() (sharedproto.TensorSpec, []byte, error) {
		return hiddenSpec, makeHidden(), nil
	})
	headErr := startDonor(headRoute, keys[2], nil, headInput, func() (sharedproto.TensorSpec, []byte, error) {
		out := make([]byte, 12)
		binary.LittleEndian.PutUint32(out[0:], 21)
		binary.LittleEndian.PutUint32(out[4:], 22)
		binary.LittleEndian.PutUint32(out[8:], 23)
		return tokenSpec, out, nil
	})
	desc := &pipeline.Descriptor{
		Schema: pipeline.SchemaVersion, VariantFormat: pipeline.VariantFormat,
		Stages: []pipeline.Stage{
			{
				ID: "embed", Order: 0, GraphFile: "embed.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "input_ids", DType: "i64", Shape: []pipeline.ShapeDim{{Sequence: true}}}},
				Outputs: []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: []pipeline.ShapeDim{{Fixed: uint64(bigLen)}}}},
				Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 1024,
			},
			{
				ID: "head", Order: 1, GraphFile: "head.onnx",
				Inputs:  []pipeline.TensorSpec{{Name: "hidden", DType: "u8", Shape: []pipeline.ShapeDim{{Fixed: uint64(bigLen)}}}},
				Outputs: []pipeline.TensorSpec{{Name: "tokens", DType: "u32", Shape: []pipeline.ShapeDim{{Sequence: true}}}},
				Ops:     []string{"Add"}, MaxBatch: 4, ContextMax: 1024,
			},
		},
		Edges: []pipeline.Edge{{From: "embed", To: "head"}},
	}
	resp, err := svc.RequestPipelineShared(context.Background(), PipelineRequest{
		Manifest: manifest, TemplateHash: templateHash, PromptTokens: []uint64{7, 8, 9},
		Descriptor: desc, MaxContext: 1024, DeadlineMs: 8000,
		StageMemory: map[string]uint64{"embed": 16, "head": 16},
		Routes:      []warmroute.RouteEntry{embedPrimary, embedAlt, headRoute},
		MaxAttempts: 2,
	})
	if err != nil {
		t.Fatalf("resume pipeline request: %v", err)
	}
	waitDonor := func(name string, ch <-chan error, wantErr bool) {
		t.Helper()
		select {
		case err := <-ch:
			if wantErr && err == nil {
				t.Fatalf("%s donor unexpectedly succeeded", name)
			}
			if !wantErr && err != nil {
				t.Fatalf("%s donor: %v", name, err)
			}
		case <-time.After(8 * time.Second):
			t.Fatalf("%s donor timed out", name)
		}
	}
	waitDonor("embed primary", primaryEmbedErr, true)
	waitDonor("embed alternate", altEmbedErr, false)
	waitDonor("head", headErr, false)
	if len(resp.OutputTokens) != 3 || resp.OutputTokens[0] != 21 || resp.OutputTokens[1] != 22 || resp.OutputTokens[2] != 23 {
		t.Fatalf("resume pipeline tokens = %v", resp.OutputTokens)
	}
	if len(resp.Stages) != 2 || resp.Stages[0].Stage != "embed" || resp.Stages[0].DonorID != ids[1] ||
		resp.Stages[0].Attempts != 2 || resp.Stages[1].Stage != "head" || resp.Stages[1].DonorID != ids[2] ||
		resp.Stages[0].Receipt == nil || resp.Stages[1].Receipt == nil {
		t.Fatalf("resume pipeline stages = %+v", resp.Stages)
	}
	_ = sendErr
}
