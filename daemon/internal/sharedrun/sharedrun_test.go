package sharedrun

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

const (
	srManifest = "man:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	srHash     = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	srTicket   = "relay-ticket-0123456789"
)

func testKeyPair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv, identity.NodeID(pub)
}

func testRoute(t *testing.T, donorID, stage string, now time.Time) warmroute.RouteEntry {
	t.Helper()
	_ = donorID
	return warmroute.RouteEntry{
		Manifest: srManifest, DonorID: donorID, RelayURL: "https://relay.example:443", RelayTicket: srTicket,
		Stage: stage, Loaded: true, MemoryBytes: 1 << 20, ContextMax: 4096, MaxBatch: 8,
		RTTMs: 20, BandwidthMbps: 50, LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(time.Minute),
	}
}

func TestP4P5WholeModelEncryptedFlowReceiptAuditAndCanary(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	_, reqPriv, reqID := testKeyPair(t)
	_, donorPriv, donorID := testKeyPair(t)
	route := testRoute(t, donorID, "model", now)
	prompt := []uint64{101, 202}
	answer := []uint64{0x11111111, 0x22222222, 0x33333333, 0x44444444, 0x55555555}
	result, err := RunWholeModel(context.Background(), WholeConfig{
		Route: route, Manifest: srManifest, TemplateHash: srHash, PromptTokens: prompt,
		MaxTokens: 32, MaxContext: 1024, DeadlineMs: 1000,
		Sampling:       sharedproto.Sampling{TemperatureMilli: 300, TopPMilli: 900, TopK: 40, Seed: 7},
		MaxBatchTokens: 2, RequesterKey: reqPriv, DonorKey: donorPriv, Now: clock,
		Donor: WholeDonorConfig{
			Admit: func(offer *sharedproto.Message) (bool, sharedproto.ErrorCode) {
				return offer.Man == srManifest && offer.MaxTokens == 32, ""
			},
			Generate: func(input *sharedproto.Message, maxTokens uint64) ([]uint64, sharedproto.ErrorCode) {
				if len(input.Tokens) != 2 || maxTokens != 32 {
					return nil, sharedproto.ErrCodeUnsupportedModel
				}
				return append([]uint64(nil), answer...), ""
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.OutputTokens) != len(answer) {
		t.Fatalf("output tokens = %v", result.OutputTokens)
	}
	for i := range answer {
		if result.OutputTokens[i] != answer[i] {
			t.Fatalf("output tokens = %v want %v", result.OutputTokens, answer)
		}
	}
	if result.Batches != 3 || result.PaddedPromptTokens != 16 {
		t.Fatalf("batches=%d padded=%d", result.Batches, result.PaddedPromptTokens)
	}
	// Wire frames are encrypted and padded: relay-visible bytes contain no
	// plaintext message type/manifest/tokens, and each frame length equals a
	// padding bucket plus relaywire header/tag overhead.
	if len(result.RelayedFrames) == 0 || len(result.Transcript) != len(result.RelayedFrames) {
		t.Fatalf("relay transcript/frames = %d/%d", len(result.Transcript), len(result.RelayedFrames))
	}
	var sawReq, sawDonor bool
	for i, frame := range result.RelayedFrames {
		rec := result.Transcript[i]
		if rec.Bytes != len(frame) {
			t.Fatalf("transcript bytes %d != frame %d", rec.Bytes, len(frame))
		}
		switch rec.Direction {
		case "requester_to_donor":
			sawReq = true
		case "donor_to_requester":
			sawDonor = true
		default:
			t.Fatalf("unexpected direction %q", rec.Direction)
		}
		bucket := uint64(len(frame) - 26)
		valid := false
		for _, b := range sharedflow.WireBuckets {
			if bucket == b {
				valid = true
				break
			}
		}
		if !valid {
			t.Fatalf("frame %d length %d is not a padded bucket+26", i, len(frame))
		}
		for _, needle := range [][]byte{
			[]byte("gen_offer"), []byte("gen_input"), []byte("gen_output"), []byte("receipt_digest"),
			[]byte(srManifest), []byte("11111111"), []byte("c0ffee"),
		} {
			if bytes.Contains(frame, needle) {
				t.Fatalf("encrypted relay frame leaked plaintext %q", needle)
			}
		}
	}
	if !sawReq || !sawDonor {
		t.Fatalf("missing directions req=%v donor=%v", sawReq, sawDonor)
	}
	// Receipt verifies and applies to both local ledgers; denial lease void
	// rejects future replay.
	if result.Receipt == nil {
		t.Fatal("missing signed receipt")
	}
	verifiedReceipt, receiptID, err := result.Receipt.Verify()
	if err != nil || verifiedReceipt.Manifest != srManifest || receiptID == "" {
		t.Fatalf("receipt verify = %+v id=%q err=%v", verifiedReceipt, receiptID, err)
	}
	reqLedger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "req-ledger.json"), reqID, reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	applied, err := reqLedger.Apply(*result.Receipt, now)
	if err != nil || applied.Direction != "peer_served_us" || applied.Peer != donorID || applied.Credited <= 0 {
		t.Fatalf("requester ledger apply = %+v err=%v", applied, err)
	}
	donorLedger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "donor-ledger.json"), donorID, reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	donorApplied, err := donorLedger.Apply(*result.Receipt, now)
	if err != nil || donorApplied.Direction != "we_served_peer" || donorApplied.Peer != reqID {
		t.Fatalf("donor ledger apply = %+v err=%v", donorApplied, err)
	}
	// Spot-check assignment covers a new donor's first lease in full.
	sched, err := audit.NewSpotScheduler(audit.SpotConfig{StepsFn: func(n uint64) (uint64, error) { return 0, nil }})
	if err != nil {
		t.Fatal(err)
	}
	assignment, err := sched.Assign(donorID, result.LeaseID, uint64(len(answer)), 1)
	if err != nil || !assignment.FullLease || !assignment.NewDonor || len(assignment.StepRanges) != 1 || assignment.StepRanges[0].To != uint64(len(answer)) {
		t.Fatalf("spot assignment = %+v err=%v", assignment, err)
	}
	if err := reqLedger.VoidLease(result.LeaseID); err != nil {
		t.Fatal(err)
	}
	again, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "req-ledger2.json"), reqID, reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := again.Apply(*result.Receipt, now); err != nil {
		t.Fatal(err) // fresh ledger accepts it before void
	}
	_ = again.VoidLease(result.LeaseID)
	if _, err := again.Apply(*result.Receipt, now); !errors.Is(err, reciprocity.ErrReceiptVoided) && !errors.Is(err, reciprocity.ErrDuplicateReceipt) {
		t.Fatalf("voided/duplicate receipt error = %v", err)
	}
}

func TestWholeModelDeclineErrorDirectRouteAndExpiredRoute(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	_, donorPriv, donorID := testKeyPair(t)
	_, reqPriv, _ := testKeyPair(t)
	route := testRoute(t, donorID, "model", now)
	base := WholeConfig{
		Route: route, Manifest: srManifest, TemplateHash: srHash, PromptTokens: []uint64{1},
		RequesterKey: reqPriv, DonorKey: donorPriv, Now: func() time.Time { return now },
		Donor: WholeDonorConfig{
			Admit: func(*sharedproto.Message) (bool, sharedproto.ErrorCode) {
				return false, sharedproto.ErrCodeBusy
			},
			Generate: func(*sharedproto.Message, uint64) ([]uint64, sharedproto.ErrorCode) { return []uint64{2}, "" },
		},
	}
	if _, err := RunWholeModel(context.Background(), base); !errors.Is(err, ErrDeclined) || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("decline error = %v", err)
	}
	genErr := base
	genErr.Donor.Admit = nil
	genErr.Donor.Generate = func(*sharedproto.Message, uint64) ([]uint64, sharedproto.ErrorCode) {
		return nil, sharedproto.ErrCodeCap
	}
	if _, err := RunWholeModel(context.Background(), genErr); !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("gen error = %v", err)
	}
	// Direct path is refused before any session; expired route also fails.
	direct := base
	direct.Route.Direct = true
	direct.Donor.Admit = nil
	if _, err := RunWholeModel(context.Background(), direct); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("direct route error = %v", err)
	}
	expired := base
	expired.Route.LeaseExpires = now.Add(-time.Second)
	expired.Donor.Admit = nil
	if _, err := RunWholeModel(context.Background(), expired); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expired route error = %v", err)
	}
	// Receipt requires both keys when one is provided.
	oneKey := base
	oneKey.Donor.Admit = nil
	oneKey.DonorKey = nil
	if _, err := RunWholeModel(context.Background(), oneKey); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("one receipt key error = %v", err)
	}
	// Context cancellation fails closed.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	noAdmit := base
	noAdmit.Donor.Admit = nil
	if _, err := RunWholeModel(ctx, noAdmit); err == nil {
		t.Fatal("cancelled context succeeded")
	}
}

func TestP4P5PipelineEncryptedStageFlowAndWarmRoutePlan(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	_, reqPriv, reqID := testKeyPair(t)
	_, donor1Priv, donor1ID := testKeyPair(t)
	_, donor2Priv, donor2ID := testKeyPair(t)
	req := warmroute.PlanRequest{
		Manifest: srManifest, Mode: warmroute.ModePipeline,
		Stages: []warmroute.StageRequirement{
			{ID: "stage-a", MemoryBytes: 100, ContextLen: 128, Batch: 2},
			{ID: "stage-b", MemoryBytes: 100, ContextLen: 128, Batch: 2},
		},
		Edges: [][2]string{{"stage-a", "stage-b"}},
	}
	r1 := testRoute(t, donor1ID, "stage-a", now)
	r2 := testRoute(t, donor2ID, "stage-b", now)
	plan, err := warmroute.Build(req, []warmroute.RouteEntry{r1, r2}, now)
	if err != nil {
		t.Fatal(err)
	}
	inputSpec := sharedproto.TensorSpec{Name: "hidden", DType: "u8", Shape: []uint64{4}}
	inputData := []byte{1, 2, 3, 4}
	cfgFor := func(i int, donorPriv ed25519.PrivateKey, add byte, input sharedproto.TensorSpec, data []byte) StageConfig {
		return StageConfig{
			Route: plan.Routes[i].Entry, Manifest: srManifest, Stage: plan.Routes[i].Stage,
			Input: input, InputData: data,
			InputSpecDigest: srHash, OutputSpecDigest: srHash,
			ContextLen: 64, Batch: 2, RequesterKey: reqPriv, DonorKey: donorPriv, Now: clock,
			Transform: func(in []byte) ([]byte, sharedproto.ErrorCode) {
				out := make([]byte, len(in))
				for j := range in {
					out[j] = in[j] + add
				}
				return out, ""
			},
		}
	}
	stages := []StageConfig{
		cfgFor(0, donor1Priv, 1, inputSpec, inputData),
		cfgFor(1, donor2Priv, 2, inputSpec, inputData),
	}
	res, err := RunPipeline(context.Background(), stages)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{4, 5, 6, 7}
	if len(res.Stages) != 2 || !bytes.Equal(res.Output, want) {
		t.Fatalf("pipeline output = %v stages=%d", res.Output, len(res.Stages))
	}
	if len(res.Receipts) != 2 {
		t.Fatalf("pipeline receipts = %d", len(res.Receipts))
	}
	for i, stageRes := range res.Stages {
		if stageRes.Manifest != srManifest || stageRes.Receipt == nil {
			t.Fatalf("stage %d result = %+v", i, stageRes)
		}
		if r, _, err := stageRes.Receipt.Verify(); err != nil || r.Kind != reciprocity.KindStageSteps || r.Stage != plan.Routes[i].Stage {
			t.Fatalf("stage %d receipt = %+v err=%v", i, r, err)
		}
	}
	if len(res.Transcript) == 0 {
		t.Fatal("pipeline relay transcript empty")
	}
	// Relay frames for each stage are ciphertext: no tensor name/data plaintext.
	for i, stageRes := range res.Stages {
		for _, frame := range stageRes.RelayedFrames {
			for _, needle := range [][]byte{[]byte("stage_offer"), []byte("hidden"), inputData, stageRes.OutputData} {
				if bytes.Contains(frame, needle) {
					t.Fatalf("stage %d relay frame leaked plaintext %q", i, needle)
				}
			}
		}
	}
	// Receipts apply to the requester ledger for both distinct stage donors.
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "pipe-ledger.json"), reqID, reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	for i, receipt := range res.Receipts {
		applied, err := ledger.Apply(*receipt, now)
		if err != nil || applied.Direction != "peer_served_us" || applied.Units != 1 {
			t.Fatalf("stage %d ledger apply = %+v err=%v", i, applied, err)
		}
	}
	// Adjacent stages reusing a donor fail closed; stage error path returns a
	// content-free protocol error.
	if _, err := RunPipeline(context.Background(), []StageConfig{
		cfgFor(0, donor1Priv, 1, inputSpec, inputData),
		func() StageConfig {
			c := cfgFor(1, donor2Priv, 2, inputSpec, inputData)
			c.Route.DonorID = plan.Routes[0].Entry.DonorID
			return c
		}(),
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("adjacent donor reuse error = %v", err)
	}
	errStage := cfgFor(0, donor1Priv, 1, inputSpec, inputData)
	errStage.Transform = func([]byte) ([]byte, sharedproto.ErrorCode) {
		return nil, sharedproto.ErrCodeBadTensor
	}
	if _, err := RunStage(context.Background(), errStage); !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), "bad_tensor") {
		t.Fatalf("stage error = %v", err)
	}
}
