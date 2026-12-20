// Package sharednode implements production requester/donor protocol drivers
// over any sharednet-style encrypted relay link. It separates the requester
// and donor roles (unlike the in-process sharedrun harness) so they can run in
// different processes/machines: the donor admits requests, runs a token
// executor (wired to infer.Manager in the daemon), and streams encrypted
// output batches; the requester needs no model file.
package sharednode

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	DefaultMaxTokens      = 32
	DefaultMaxContext     = 1024
	DefaultDeadlineMs     = 1000
	DefaultLeaseTTLMs     = 2000
	DefaultMaxBatchTokens = 16
	DefaultCapsClass      = "cpu-small"
	maxOutputFrames       = 1024
)

var (
	ErrInvalidConfig = errors.New("sharednode: invalid config")
	ErrDeclined      = errors.New("sharednode: request declined")
	ErrProtocol      = errors.New("sharednode: protocol failure")
)

var (
	idRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
	manRE  = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	hashRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Link is one encrypted protocol channel endpoint (implemented by
// sharednet.Peer for production HTTPS relay transport).
type Link interface {
	SendMessage(ctx context.Context, msg *sharedproto.Message) error
	RecvMessage(ctx context.Context) (*sharedproto.Message, error)
}

// TokenExecutor executes one admitted token-generation request. The daemon
// wires this to infer.Manager.ChatSharedTokens so admission/lease/duty/
// preemption remain enforced inside the Shared executor.
type TokenExecutor interface {
	ExecuteSharedTokens(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64) ([]uint64, error)
}

// TokenExecutorFunc adapts a function to TokenExecutor.
type TokenExecutorFunc func(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64) ([]uint64, error)

func (f TokenExecutorFunc) ExecuteSharedTokens(ctx context.Context, leaseID string, inputTokens []uint64, maxTokens uint64) ([]uint64, error) {
	return f(ctx, leaseID, inputTokens, maxTokens)
}

func randomID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func validSafeHash(s string) bool { return hashRE.MatchString(s) }

// WholeRequest is the requester side of one whole-model Shared session.
type WholeRequest struct {
	Manifest      string
	TemplateHash  string
	SessionID     string
	RelayTicket   string
	RequestID     string
	PromptTokens  []uint64
	MaxTokens     uint64
	MaxContext    uint64
	DeadlineMs    uint64
	Sampling      sharedproto.Sampling
	MaxOutputRows int // optional upper bound on output messages (default 1024)
	// RequesterKey enables over-wire receipt exchange and must use a fresh
	// per-conversation Ed25519 key. DonorID is the donor's node ID from the
	// selected warm route.
	RequesterKey ed25519.PrivateKey
	DonorID      string
	Now          func() time.Time
}

// WholeResponse is the requester-visible result.
type WholeResponse struct {
	Manifest      string
	RequestID     string
	LeaseID       string
	OutputTokens  []uint64
	Batches       int
	ReceiptDigest string
	Receipt       *reciprocity.SignedReceipt
}

// RequestWhole runs the requester side of a whole-model protocol session over
// link. It validates output step ranges and never reads a local model.
func RequestWhole(ctx context.Context, link Link, req WholeRequest) (*WholeResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if link == nil || !manRE.MatchString(req.Manifest) || !validSafeHash(req.TemplateHash) ||
		len(req.PromptTokens) == 0 || len(req.PromptTokens) > sharedproto.MaxTokensPerFrame ||
		!idRE.MatchString(req.SessionID) || req.RelayTicket == "" {
		return nil, ErrInvalidConfig
	}
	if len(req.RequesterKey) > 0 {
		if len(req.RequesterKey) != ed25519.PrivateKeySize {
			return nil, ErrInvalidConfig
		}
		if _, err := identity.ParseNodeID(req.DonorID); err != nil {
			return nil, ErrInvalidConfig
		}
	}
	nowFn := req.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn().UTC()
	requestID := req.RequestID
	if requestID == "" {
		var err error
		requestID, err = randomID("req-")
		if err != nil {
			return nil, err
		}
	}
	if !idRE.MatchString(requestID) {
		return nil, ErrInvalidConfig
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = DefaultMaxTokens
	}
	maxContext := req.MaxContext
	if maxContext == 0 {
		maxContext = DefaultMaxContext
	}
	deadline := req.DeadlineMs
	if deadline == 0 {
		deadline = DefaultDeadlineMs
	}
	limit := req.MaxOutputRows
	if limit <= 0 || limit > maxOutputFrames {
		limit = maxOutputFrames
	}
	offer := &sharedproto.Message{
		Type: sharedproto.TypeGenOffer, Man: req.Manifest, Req: requestID,
		MaxTokens: maxTokens, MaxContext: maxContext, DeadlineMs: deadline,
		Session: req.SessionID, RelayTicket: req.RelayTicket, Sampling: req.Sampling,
	}
	if err := link.SendMessage(ctx, offer); err != nil {
		return nil, fmt.Errorf("%w: send gen_offer: %v", ErrProtocol, err)
	}
	got, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive offer response: %v", ErrProtocol, err)
	}
	switch got.Type {
	case sharedproto.TypeGenDecline:
		return nil, fmt.Errorf("%w: %s", ErrDeclined, got.Reason)
	case sharedproto.TypeGenError:
		return nil, fmt.Errorf("%w: %s", ErrProtocol, got.Code)
	case sharedproto.TypeGenAccept:
	default:
		return nil, fmt.Errorf("%w: unexpected offer response %s", ErrProtocol, got.Type)
	}
	if !idRE.MatchString(got.Lease) {
		return nil, fmt.Errorf("%w: invalid lease", ErrProtocol)
	}
	input := &sharedproto.Message{
		Type: sharedproto.TypeGenInput, Lease: got.Lease,
		Tokens: append([]uint64(nil), req.PromptTokens...), TemplateHash: req.TemplateHash,
		Sampling: sharedproto.Sampling{Seed: req.Sampling.Seed},
	}
	if err := link.SendMessage(ctx, input); err != nil {
		return nil, fmt.Errorf("%w: send gen_input: %v", ErrProtocol, err)
	}
	var out []uint64
	var expectedStep uint64
	batches := 0
	for {
		msg, err := link.RecvMessage(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: receive output: %v", ErrProtocol, err)
		}
		switch msg.Type {
		case sharedproto.TypeGenError:
			return nil, fmt.Errorf("%w: %s", ErrProtocol, msg.Code)
		case sharedproto.TypeGenOutput:
		default:
			return nil, fmt.Errorf("%w: unexpected output message %s", ErrProtocol, msg.Type)
		}
		if msg.Lease != got.Lease {
			return nil, fmt.Errorf("%w: lease mismatch", ErrProtocol)
		}
		if msg.StepRange.From != expectedStep || msg.StepRange.To <= msg.StepRange.From ||
			uint64(len(msg.Tokens)) != msg.StepRange.To-msg.StepRange.From {
			return nil, fmt.Errorf("%w: output step gap", ErrProtocol)
		}
		batches++
		if batches > limit {
			return nil, fmt.Errorf("%w: too many output frames", ErrProtocol)
		}
		out = append(out, msg.Tokens...)
		expectedStep = msg.StepRange.To
		if msg.Done {
			var receipt *reciprocity.SignedReceipt
			if len(req.RequesterKey) > 0 {
				end := nowFn().UTC()
				if end.Before(start) {
					end = start
				}
				requester, err := requesterID(req.RequesterKey)
				if err != nil {
					return nil, ErrInvalidConfig
				}
				steps := [2]uint64{0, uint64(len(out))}
				rc := reciprocity.Receipt{
					Version: reciprocity.ReceiptVersion, Kind: reciprocity.KindGenSteps,
					Manifest: req.Manifest, Donor: req.DonorID, Requester: requester,
					Units: uint64(len(out)), Lease: got.Lease,
					Start: start.UnixMilli(), End: end.UnixMilli(),
					InHash: tokenDigest(req.PromptTokens), OutHash: tokenDigest(out), Steps: &steps,
				}
				receipt, err = exchangeRequesterReceipt(ctx, link, rc, req.RequesterKey)
				if err != nil {
					return nil, err
				}
			}
			return &WholeResponse{
				Manifest: req.Manifest, RequestID: requestID, LeaseID: got.Lease,
				OutputTokens: out, Batches: batches, ReceiptDigest: msg.ReceiptDigest,
				Receipt: receipt,
			}, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
}

// DonorGrant is the donor's accepted lease terms for one request.
type DonorGrant struct {
	LeaseID        string
	MaxTokens      uint64
	ContextLen     uint64
	Budget         sharedproto.Budget
	DonorCapsClass string
	ExpiresMs      uint64
}

// WholeDonor configures the donor side of one whole-model session.
type WholeDonor struct {
	// Manifest, if set, rejects offers for other manifest digests.
	Manifest string
	// TemplateHash, if set, rejects gen_input requests whose prompt template
	// hash/version differs from the donor's configured model template.
	TemplateHash   string
	Admit          func(offer *sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode)
	Execute        TokenExecutor
	ErrorCode      func(err error) sharedproto.ErrorCode
	MaxBatchTokens int
	// DonorKey enables over-wire receipt exchange; the donor verifies the
	// requester's signed receipt proposal, countersigns it and returns the
	// dual-signed receipt. OnReceipt is invoked after successful verification.
	DonorKey  ed25519.PrivateKey
	OnReceipt func(reciprocity.SignedReceipt)
	Now       func() time.Time
}

// WholeDonorResult is metadata and output for one donor-side session.
type WholeDonorResult struct {
	Manifest     string
	RequestID    string
	LeaseID      string
	InputTokens  []uint64
	OutputTokens []uint64
	Batches      int
	Receipt      *reciprocity.SignedReceipt
}

func defaultErrorCode(err error) sharedproto.ErrorCode {
	if err == nil {
		return sharedproto.ErrCodeCap
	}
	msg := err.Error()
	switch {
	case errors.Is(err, context.Canceled):
		return sharedproto.ErrCodeCancelled
	case errors.Is(err, context.DeadlineExceeded):
		return sharedproto.ErrCodeTimeout
	case bytes.Contains([]byte(msg), []byte("memory")):
		return sharedproto.ErrCodeMemoryExceeded
	case bytes.Contains([]byte(msg), []byte("context")):
		return sharedproto.ErrCodeContextExceeded
	case bytes.Contains([]byte(msg), []byte("lease")):
		return sharedproto.ErrCodeLeaseExpired
	case bytes.Contains([]byte(msg), []byte("queued")):
		return sharedproto.ErrCodeBusy
	case bytes.Contains([]byte(msg), []byte("output")) || bytes.Contains([]byte(msg), []byte("tensor")):
		return sharedproto.ErrCodeBadTensor
	default:
		return sharedproto.ErrCodeCap
	}
}

// ServeWholeDonor runs the donor side of one whole-model session. It sends a
// content-free gen_decline/gen_error on admission or execution failures.
func ServeWholeDonor(ctx context.Context, link Link, cfg WholeDonor) (*WholeDonorResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if link == nil || cfg.Execute == nil {
		return nil, ErrInvalidConfig
	}
	if len(cfg.DonorKey) > 0 && len(cfg.DonorKey) != ed25519.PrivateKeySize {
		return nil, ErrInvalidConfig
	}
	if cfg.TemplateHash != "" && !validSafeHash(cfg.TemplateHash) {
		return nil, ErrInvalidConfig
	}
	offer, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive gen_offer: %v", ErrProtocol, err)
	}
	if offer.Type != sharedproto.TypeGenOffer {
		return nil, fmt.Errorf("%w: expected gen_offer, got %s", ErrProtocol, offer.Type)
	}
	if cfg.Manifest != "" && offer.Man != cfg.Manifest {
		code := sharedproto.ErrCodeUnsupportedModel
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeGenDecline, Reason: string(code)})
		return nil, fmt.Errorf("%w: %s", ErrDeclined, code)
	}
	grant := &DonorGrant{
		LeaseID:        "",
		MaxTokens:      offer.MaxTokens,
		ContextLen:     offer.MaxContext,
		Budget:         sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250},
		DonorCapsClass: DefaultCapsClass,
		ExpiresMs:      DefaultLeaseTTLMs,
	}
	if cfg.Admit != nil {
		var code sharedproto.ErrorCode
		grant, code = cfg.Admit(offer)
		if grant == nil {
			if code == "" {
				code = sharedproto.ErrCodeBusy
			}
			_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeGenDecline, Reason: string(code)})
			return nil, fmt.Errorf("%w: %s", ErrDeclined, code)
		}
	}
	if grant.LeaseID == "" {
		grant.LeaseID, err = randomID("lease-")
		if err != nil {
			return nil, err
		}
	}
	if grant.MaxTokens == 0 || grant.MaxTokens > offer.MaxTokens {
		grant.MaxTokens = offer.MaxTokens
	}
	if grant.ContextLen == 0 {
		grant.ContextLen = offer.MaxContext
	}
	if grant.Budget.WindowMs == 0 {
		grant.Budget = sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}
	}
	if grant.DonorCapsClass == "" {
		grant.DonorCapsClass = DefaultCapsClass
	}
	if grant.ExpiresMs == 0 {
		grant.ExpiresMs = DefaultLeaseTTLMs
	}
	if !idRE.MatchString(grant.LeaseID) || grant.MaxTokens == 0 || grant.MaxTokens > sharedproto.MaxTokensPerFrame ||
		grant.ContextLen == 0 || grant.Budget.WindowMs == 0 || grant.ExpiresMs == 0 || grant.DonorCapsClass == "" {
		return nil, ErrInvalidConfig
	}
	accept := &sharedproto.Message{
		Type: sharedproto.TypeGenAccept, Lease: grant.LeaseID, MaxTokens: grant.MaxTokens,
		ContextLen: grant.ContextLen, Budget: grant.Budget, DonorCapsClass: grant.DonorCapsClass,
		ExpiresMs: grant.ExpiresMs, SamplingEcho: offer.Sampling,
	}
	if err := link.SendMessage(ctx, accept); err != nil {
		return nil, fmt.Errorf("%w: send gen_accept: %v", ErrProtocol, err)
	}
	input, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive gen_input: %v", ErrProtocol, err)
	}
	if input.Type != sharedproto.TypeGenInput || input.Lease != grant.LeaseID ||
		(cfg.TemplateHash != "" && input.TemplateHash != cfg.TemplateHash) {
		code := sharedproto.ErrCodeBadTensor
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: grant.LeaseID, Code: code})
		return nil, fmt.Errorf("%w: invalid gen_input", ErrProtocol)
	}
	output, execErr := cfg.Execute.ExecuteSharedTokens(ctx, grant.LeaseID, append([]uint64(nil), input.Tokens...), grant.MaxTokens)
	if execErr != nil {
		code := defaultErrorCode(execErr)
		if cfg.ErrorCode != nil {
			code = cfg.ErrorCode(execErr)
		}
		if code == "" {
			code = sharedproto.ErrCodeCap
		}
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: grant.LeaseID, Code: code})
		return nil, fmt.Errorf("%w: executor: %s", ErrProtocol, code)
	}
	if len(output) == 0 {
		code := sharedproto.ErrCodeBadTensor
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: grant.LeaseID, Code: code})
		return nil, fmt.Errorf("%w: empty output", ErrProtocol)
	}
	batchSize := cfg.MaxBatchTokens
	if batchSize <= 0 {
		batchSize = DefaultMaxBatchTokens
	}
	batches, err := sharedflow.SplitTokenBatches(output, batchSize)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	var step uint64
	for i, batch := range batches {
		done := i == len(batches)-1
		msg := &sharedproto.Message{
			Type: sharedproto.TypeGenOutput, Lease: grant.LeaseID,
			StepRange: sharedproto.StepRange{From: step, To: step + uint64(len(batch))},
			Tokens:    batch, Done: done,
		}
		if err := link.SendMessage(ctx, msg); err != nil {
			return nil, fmt.Errorf("%w: send gen_output: %v", ErrProtocol, err)
		}
		step += uint64(len(batch))
	}
	var receipt *reciprocity.SignedReceipt
	if len(cfg.DonorKey) > 0 {
		nowFn := cfg.Now
		if nowFn == nil {
			nowFn = time.Now
		}
		donorID := identity.NodeID(cfg.DonorKey.Public().(ed25519.PublicKey))
		steps := [2]uint64{0, uint64(len(output))}
		inHash := tokenDigest(input.Tokens)
		outHash := tokenDigest(output)
		now := nowFn().UTC()
		validate := func(r reciprocity.Receipt) error {
			return validateReceiptFields(r, reciprocity.KindGenSteps, offer.Man, "", grant.LeaseID, donorID,
				uint64(len(output)), &steps, inHash, outHash, now)
		}
		receipt, err = donorReceiveAndCountersign(ctx, link, cfg.DonorKey, validate, cfg.OnReceipt)
		if err != nil {
			return nil, err
		}
	}
	return &WholeDonorResult{
		Manifest: offer.Man, RequestID: offer.Req, LeaseID: grant.LeaseID,
		InputTokens: append([]uint64(nil), input.Tokens...), OutputTokens: output, Batches: len(batches),
		Receipt: receipt,
	}, nil
}

// StageRequest is the requester side of one pipeline-stage session.
type StageRequest struct {
	Manifest         string
	Stage            string
	SessionID        string
	RelayTicket      string
	RequestID        string
	Input            sharedproto.TensorSpec
	InputData        []byte
	InputSpecDigest  string
	OutputSpecDigest string
	MaxSteps         uint64
	DeadlineMs       uint64
	ContextLen       uint64
	Batch            uint64
	MaxOutputRows    int
	RequesterKey     ed25519.PrivateKey
	DonorID          string
	Now              func() time.Time
}

// StageResponse is the requester-visible stage result.
type StageResponse struct {
	Manifest    string
	Stage       string
	RequestID   string
	LeaseID     string
	Output      sharedproto.TensorSpec
	OutputData  []byte
	OutputCount int
	Receipt     *reciprocity.SignedReceipt
}

// RequestStage runs the requester side of one encrypted pipeline-stage session.
func RequestStage(ctx context.Context, link Link, req StageRequest) (*StageResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if link == nil || !manRE.MatchString(req.Manifest) || req.Stage == "" ||
		!validSafeHash(req.InputSpecDigest) || !validSafeHash(req.OutputSpecDigest) ||
		!idRE.MatchString(req.SessionID) || req.RelayTicket == "" || req.Input.Name == "" {
		return nil, ErrInvalidConfig
	}
	if _, err := sharedproto.ValidateTensorSpec(req.Input); err != nil ||
		sharedproto.ValidateStageTensorData(req.Input, req.InputData) != nil {
		return nil, ErrInvalidConfig
	}
	if len(req.RequesterKey) > 0 {
		if len(req.RequesterKey) != ed25519.PrivateKeySize {
			return nil, ErrInvalidConfig
		}
		if _, err := identity.ParseNodeID(req.DonorID); err != nil {
			return nil, ErrInvalidConfig
		}
	}
	nowFn := req.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn().UTC()
	requestID := req.RequestID
	if requestID == "" {
		var err error
		requestID, err = randomID("req-")
		if err != nil {
			return nil, err
		}
	}
	if !idRE.MatchString(requestID) {
		return nil, ErrInvalidConfig
	}
	maxSteps := req.MaxSteps
	if maxSteps == 0 {
		maxSteps = 4
	}
	deadline := req.DeadlineMs
	if deadline == 0 {
		deadline = DefaultDeadlineMs
	}
	contextLen := req.ContextLen
	if contextLen == 0 {
		contextLen = 64
	}
	batch := req.Batch
	if batch == 0 {
		batch = 1
	}
	offer := &sharedproto.Message{
		Type: sharedproto.TypeStageOffer, Man: req.Manifest, Stage: req.Stage, Req: requestID,
		MaxSteps: maxSteps, DeadlineMs: deadline, InputSpecDigest: req.InputSpecDigest,
		OutputSpecDigest: req.OutputSpecDigest, ContextLen: contextLen, Batch: batch,
		Session: req.SessionID, RelayTicket: req.RelayTicket,
	}
	if err := link.SendMessage(ctx, offer); err != nil {
		return nil, fmt.Errorf("%w: send stage_offer: %v", ErrProtocol, err)
	}
	got, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive stage offer response: %v", ErrProtocol, err)
	}
	switch got.Type {
	case sharedproto.TypeStageDecline:
		return nil, fmt.Errorf("%w: %s", ErrDeclined, got.Reason)
	case sharedproto.TypeStageError:
		return nil, fmt.Errorf("%w: %s", ErrProtocol, got.Code)
	case sharedproto.TypeStageAccept:
	default:
		return nil, fmt.Errorf("%w: unexpected stage offer response %s", ErrProtocol, got.Type)
	}
	if got.Stage != req.Stage || !idRE.MatchString(got.Lease) {
		return nil, fmt.Errorf("%w: invalid stage accept", ErrProtocol)
	}
	if err := sendStageInput(ctx, link, got.Lease, req.Input, req.InputData); err != nil {
		return nil, fmt.Errorf("%w: send stage_input: %v", ErrProtocol, err)
	}
	limit := req.MaxOutputRows
	if limit <= 0 || limit > maxOutputFrames {
		limit = maxOutputFrames
	}
	var outData []byte
	var outTensor sharedproto.TensorSpec
	count := 0
	nextChunk := uint64(0)
	done := false
	for !done {
		msg, err := link.RecvMessage(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: receive stage output: %v", ErrProtocol, err)
		}
		switch msg.Type {
		case sharedproto.TypeStageError:
			return nil, fmt.Errorf("%w: %s", ErrProtocol, msg.Code)
		case sharedproto.TypeStageOutput, sharedproto.TypeStageOutputChunk:
		default:
			return nil, fmt.Errorf("%w: unexpected stage output %s", ErrProtocol, msg.Type)
		}
		if msg.Lease != got.Lease || msg.Step != 0 ||
			(msg.Compression != "" && msg.Compression != "none") ||
			msg.SHA256 != sharedproto.HashBytes(msg.Data) {
			return nil, fmt.Errorf("%w: invalid stage output", ErrProtocol)
		}
		if count == 0 {
			outTensor = msg.Tensor
		} else if !sameTensor(outTensor, msg.Tensor) {
			return nil, fmt.Errorf("%w: stage tensor changed", ErrProtocol)
		}
		if uint64(len(outData))+uint64(len(msg.Data)) > sharedproto.MaxStageTensorBytes {
			return nil, fmt.Errorf("%w: stage output too large", ErrProtocol)
		}
		switch msg.Type {
		case sharedproto.TypeStageOutput:
			if nextChunk != 0 {
				return nil, fmt.Errorf("%w: mixed stage output framing", ErrProtocol)
			}
			outData = append(outData, msg.Data...)
			count++
			if msg.Done {
				done = true
			}
		case sharedproto.TypeStageOutputChunk:
			if msg.Done && !msg.Final {
				return nil, fmt.Errorf("%w: stage output done before final chunk", ErrProtocol)
			}
			if msg.ChunkIndex != nextChunk {
				return nil, fmt.Errorf("%w: stage output chunk gap", ErrProtocol)
			}
			if len(msg.Data) == 0 || len(msg.Data) > sharedproto.MaxStageChunkBytes {
				return nil, fmt.Errorf("%w: invalid stage output chunk", ErrProtocol)
			}
			outData = append(outData, msg.Data...)
			count++
			nextChunk++
			if msg.Final {
				if !msg.Done {
					return nil, fmt.Errorf("%w: final stage output chunk without done", ErrProtocol)
				}
				done = true
			}
		}
		if count > limit {
			return nil, fmt.Errorf("%w: too many stage frames", ErrProtocol)
		}
		if !done && ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if sharedproto.ValidateStageTensorData(outTensor, outData) != nil {
		return nil, fmt.Errorf("%w: invalid stage output length", ErrProtocol)
	}
	var receipt *reciprocity.SignedReceipt
	if len(req.RequesterKey) > 0 {
		end := nowFn().UTC()
		if end.Before(start) {
			end = start
		}
		requester, err := requesterID(req.RequesterKey)
		if err != nil {
			return nil, ErrInvalidConfig
		}
		steps := [2]uint64{0, 1}
		rc := reciprocity.Receipt{
			Version: reciprocity.ReceiptVersion, Kind: reciprocity.KindStageSteps,
			Manifest: req.Manifest, Stage: req.Stage, Donor: req.DonorID, Requester: requester,
			Units: 1, Lease: got.Lease, Start: start.UnixMilli(), End: end.UnixMilli(),
			InHash: sharedproto.HashBytes(req.InputData), OutHash: sharedproto.HashBytes(outData),
			Steps: &steps,
		}
		receipt, err = exchangeRequesterReceipt(ctx, link, rc, req.RequesterKey)
		if err != nil {
			return nil, err
		}
	}
	return &StageResponse{
		Manifest: req.Manifest, Stage: req.Stage, RequestID: requestID, LeaseID: got.Lease,
		Output: outTensor, OutputData: outData, OutputCount: count, Receipt: receipt,
	}, nil
}

func sameTensor(a, b sharedproto.TensorSpec) bool {
	if a.Name != b.Name || a.DType != b.DType || len(a.Shape) != len(b.Shape) {
		return false
	}
	for i := range a.Shape {
		if a.Shape[i] != b.Shape[i] {
			return false
		}
	}
	return true
}

// StageExecutor executes one admitted pipeline stage with a lease/context,
// returning the concrete output tensor spec (validated against the signed
// stage descriptor by the executor implementation) and output bytes.
type StageExecutor interface {
	ExecuteStage(ctx context.Context, leaseID string, input sharedproto.TensorSpec, inputData []byte) (sharedproto.TensorSpec, []byte, error)
}

// StageExecutorFunc adapts a function to StageExecutor.
type StageExecutorFunc func(ctx context.Context, leaseID string, input sharedproto.TensorSpec, inputData []byte) (sharedproto.TensorSpec, []byte, error)

func (f StageExecutorFunc) ExecuteStage(ctx context.Context, leaseID string, input sharedproto.TensorSpec, inputData []byte) (sharedproto.TensorSpec, []byte, error) {
	return f(ctx, leaseID, input, inputData)
}

// StageDonor configures the donor side of one pipeline-stage session.
type StageDonor struct {
	Manifest string
	Stage    string
	// Tensor is the exact input concrete spec for legacy Transform stages or
	// the concrete tensor_spec_echo for Execute stages.
	Tensor sharedproto.TensorSpec
	// OutputTensor optionally overrides the output tensor spec for legacy
	// Transform stages; nil reuses Tensor (single-spec stages).
	OutputTensor *sharedproto.TensorSpec
	Admit        func(offer *sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode)
	// Transform is the legacy fixed-spec execution callback. It is ignored
	// when Execute is set.
	Transform func(input []byte) ([]byte, error)
	// Execute is the lease-aware dynamic-spec execution callback used by the
	// ONNX stage executor. Its returned output tensor is validated before send.
	Execute StageExecutor
	// ValidateInput optionally validates a concrete input tensor spec against
	// the signed descriptor pattern. If nil, input must match Tensor exactly.
	ValidateInput func(sharedproto.TensorSpec) error
	ErrorCode     func(err error) sharedproto.ErrorCode
	MaxBatch      uint64
	Budget        sharedproto.Budget
	LeaseTTLMs    uint64
	Now           func() time.Time
	DonorKey      ed25519.PrivateKey
	OnReceipt     func(reciprocity.SignedReceipt)
}

// StageDonorResult is metadata and output for one donor-side stage session.
type StageDonorResult struct {
	Manifest   string
	Stage      string
	RequestID  string
	LeaseID    string
	InputData  []byte
	OutputData []byte
	Output     sharedproto.TensorSpec
	Receipt    *reciprocity.SignedReceipt
}

// ServeStageDonor runs the donor side of one encrypted pipeline-stage session.
func ServeStageDonor(ctx context.Context, link Link, cfg StageDonor) (*StageDonorResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if link == nil || !manRE.MatchString(cfg.Manifest) || cfg.Stage == "" ||
		(cfg.Execute == nil && cfg.Transform == nil) || cfg.Tensor.Name == "" {
		return nil, ErrInvalidConfig
	}
	if _, err := sharedproto.ValidateTensorSpec(cfg.Tensor); err != nil {
		return nil, ErrInvalidConfig
	}
	if cfg.OutputTensor != nil {
		if _, err := sharedproto.ValidateTensorSpec(*cfg.OutputTensor); err != nil {
			return nil, ErrInvalidConfig
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if len(cfg.DonorKey) > 0 && len(cfg.DonorKey) != ed25519.PrivateKeySize {
		return nil, ErrInvalidConfig
	}
	offer, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive stage_offer: %v", ErrProtocol, err)
	}
	if offer.Type != sharedproto.TypeStageOffer {
		return nil, fmt.Errorf("%w: expected stage_offer, got %s", ErrProtocol, offer.Type)
	}
	if offer.Man != cfg.Manifest || offer.Stage != cfg.Stage {
		code := sharedproto.ErrCodeUnsupportedModel
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeStageDecline, Reason: string(code)})
		return nil, fmt.Errorf("%w: %s", ErrDeclined, code)
	}
	batch := cfg.MaxBatch
	if batch == 0 {
		batch = offer.Batch
	}
	budget := cfg.Budget
	if budget.WindowMs == 0 {
		budget = sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}
	}
	expires := cfg.LeaseTTLMs
	if expires == 0 {
		expires = DefaultLeaseTTLMs
	}
	grant := &DonorGrant{
		ContextLen: offer.ContextLen, Budget: budget, DonorCapsClass: DefaultCapsClass, ExpiresMs: expires,
	}
	if cfg.Admit != nil {
		var code sharedproto.ErrorCode
		grant, code = cfg.Admit(offer)
		if grant == nil {
			if code == "" {
				code = sharedproto.ErrCodeBusy
			}
			_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeStageDecline, Reason: string(code)})
			return nil, fmt.Errorf("%w: %s", ErrDeclined, code)
		}
	}
	if grant.LeaseID == "" {
		grant.LeaseID, err = randomID("lease-")
		if err != nil {
			return nil, err
		}
	}
	if grant.MaxTokens == 0 {
		grant.MaxTokens = offer.MaxTokens
	}
	if grant.ContextLen == 0 {
		grant.ContextLen = offer.MaxContext
	}
	if grant.Budget.WindowMs == 0 {
		grant.Budget = budget
	}
	if grant.DonorCapsClass == "" {
		grant.DonorCapsClass = DefaultCapsClass
	}
	if grant.ExpiresMs == 0 {
		grant.ExpiresMs = expires
	}
	if !idRE.MatchString(grant.LeaseID) || batch == 0 || grant.Budget.WindowMs == 0 {
		return nil, ErrInvalidConfig
	}
	accept := &sharedproto.Message{
		Type: sharedproto.TypeStageAccept, Lease: grant.LeaseID, Stage: cfg.Stage, MaxBatch: batch,
		DeadlineMs: offer.DeadlineMs, Budget: grant.Budget, Tensor: cfg.Tensor, ExpiresMs: grant.ExpiresMs,
	}
	if err := link.SendMessage(ctx, accept); err != nil {
		return nil, fmt.Errorf("%w: send stage_accept: %v", ErrProtocol, err)
	}
	validateInput := func(spec sharedproto.TensorSpec) bool {
		if cfg.ValidateInput != nil {
			return cfg.ValidateInput(spec) == nil
		}
		return sameTensor(spec, cfg.Tensor)
	}
	inputTensor, inputData, err := receiveStageInput(ctx, link, grant.LeaseID, cfg.Tensor, validateInput)
	if err != nil {
		return nil, err
	}
	var outTensor sharedproto.TensorSpec
	var outData []byte
	if cfg.Execute != nil {
		outTensor, outData, err = cfg.Execute.ExecuteStage(ctx, grant.LeaseID, inputTensor, append([]byte(nil), inputData...))
		if err == nil {
			if _, verr := sharedproto.ValidateTensorSpec(outTensor); verr != nil || len(outData) == 0 ||
				sharedproto.ValidateStageTensorData(outTensor, outData) != nil {
				err = errors.New("invalid stage executor output tensor")
			}
		}
		if err != nil {
			code := defaultErrorCode(err)
			if cfg.ErrorCode != nil {
				code = cfg.ErrorCode(err)
			}
			if code == "" {
				code = sharedproto.ErrCodeCap
			}
			_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeStageError, Lease: grant.LeaseID, Code: code})
			return nil, fmt.Errorf("%w: stage executor failed: %s", ErrProtocol, code)
		}
	} else {
		outData, err = cfg.Transform(append([]byte(nil), inputData...))
		if err != nil || len(outData) == 0 {
			code := sharedproto.ErrCodeBadTensor
			if err != nil && cfg.ErrorCode != nil {
				code = cfg.ErrorCode(err)
			}
			_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeStageError, Lease: grant.LeaseID, Code: code})
			return nil, fmt.Errorf("%w: stage transform failed", ErrProtocol)
		}
		outTensor = cfg.Tensor
		if cfg.OutputTensor != nil {
			outTensor = *cfg.OutputTensor
		}
		if _, verr := sharedproto.ValidateTensorSpec(outTensor); verr != nil ||
			sharedproto.ValidateStageTensorData(outTensor, outData) != nil {
			code := sharedproto.ErrCodeBadTensor
			_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeStageError, Lease: grant.LeaseID, Code: code})
			return nil, fmt.Errorf("%w: invalid stage transform output", ErrProtocol)
		}
	}
	if err := sendStageOutput(ctx, link, grant.LeaseID, outTensor, outData); err != nil {
		return nil, fmt.Errorf("%w: send stage_output: %v", ErrProtocol, err)
	}
	var receipt *reciprocity.SignedReceipt
	if len(cfg.DonorKey) > 0 {
		donorID := identity.NodeID(cfg.DonorKey.Public().(ed25519.PublicKey))
		steps := [2]uint64{0, 1}
		inHash := sharedproto.HashBytes(inputData)
		outHash := sharedproto.HashBytes(outData)
		now := cfg.Now().UTC()
		validate := func(r reciprocity.Receipt) error {
			return validateReceiptFields(r, reciprocity.KindStageSteps, cfg.Manifest, cfg.Stage, grant.LeaseID,
				donorID, 1, &steps, inHash, outHash, now)
		}
		receipt, err = donorReceiveAndCountersign(ctx, link, cfg.DonorKey, validate, cfg.OnReceipt)
		if err != nil {
			return nil, err
		}
	}
	return &StageDonorResult{
		Manifest: cfg.Manifest, Stage: cfg.Stage, RequestID: offer.Req, LeaseID: grant.LeaseID,
		InputData: append([]byte(nil), inputData...), OutputData: append([]byte(nil), outData...), Output: outTensor,
		Receipt: receipt,
	}, nil
}

// StageDonorResult is metadata and output for one donor-side stage session.
