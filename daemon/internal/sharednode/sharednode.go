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
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/compression"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	DefaultMaxTokens  = 32
	DefaultMaxContext = 1024
	DefaultDeadlineMs = 60000
	DefaultLeaseTTLMs = 2000
	// DefaultWholeLeaseTTLMs is the whole-model grant lifetime when Admit
	// sets none: it covers the longest output stream, like the daemon's.
	DefaultWholeLeaseTTLMs = 90000
	DefaultMaxBatchTokens  = 16
	DefaultCapsClass       = "cpu-small"
	maxOutputFrames        = 1024
)

var (
	ErrInvalidConfig = errors.New("sharednode: invalid config")
	ErrDeclined      = errors.New("sharednode: request declined")
	ErrProtocol      = errors.New("sharednode: protocol failure")
	// ErrNotStarted marks a request that ended before the donor was sent any
	// input, because it was busy or its session was gone. Trying again is safe.
	ErrNotStarted = errors.New("sharednode: request not started")
	// ErrNoOffer reports a peer that joined and then asked for nothing.
	ErrNoOffer = errors.New("sharednode: no offer arrived")
)

var (
	idRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
	manRE  = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	hashRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	refRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/#-]{0,127}$`)
)

// Link is one encrypted protocol channel endpoint (implemented by
// sharednet.Peer for production HTTPS relay transport).
type Link interface {
	SendMessage(ctx context.Context, msg *sharedproto.Message) error
	RecvMessage(ctx context.Context) (*sharedproto.Message, error)
}

// Poller is implemented by links that can check for a waiting message
// without blocking (sharednet.Peer). The donor uses it between paced
// output frames to notice a gen_cancel.
type Poller interface {
	PollMessage(ctx context.Context) (*sharedproto.Message, error)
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
	// Cadence is the donor's output cadence used to bound the frame count
	// (zero means sharedflow.DefaultBatchCadence).
	Cadence time.Duration
	// InputBy, if set, is when the input must have been sent (queue wait,
	// offer and accept included). The output stream that follows is bounded
	// by its own budget, not by what is left of InputBy.
	InputBy time.Time
	// RequesterKey enables over-wire receipt exchange and must use a fresh
	// per-conversation Ed25519 key. DonorID is the donor's node ID from the
	// selected warm route.
	RequesterKey ed25519.PrivateKey
	DonorID      string
	Queue        *QueueRequest
	Now          func() time.Time
}

// WholeResponse is the requester-visible result.
type WholeResponse struct {
	Manifest      string
	RequestID     string
	LeaseID       string
	OutputTokens  []uint64
	Batches       int
	TopK          []sharedproto.TopKEntry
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
	// Fmax is sized from the deadline; a deadline too short to stream any
	// useful output is refused before anything is sent.
	if !WholeDeadlineOK(deadline) {
		return nil, ErrInvalidConfig
	}
	fmax := fmaxFor(deadline, req.Cadence)
	// InputBy bounds getting the input to the donor (queue, offer, input);
	// the output stream then has its own budget: Fmax beats plus the margin
	// for prompt processing and the receipt.
	inCtx := ctx
	if !req.InputBy.IsZero() {
		var cancelIn context.CancelFunc
		inCtx, cancelIn = context.WithDeadline(ctx, req.InputBy)
		defer cancelIn()
		if err := inCtx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrProtocol, err)
		}
	}
	if req.Queue != nil {
		if err := waitInQueue(inCtx, link, req.Manifest, "model", requestID, req.SessionID, maxTokens, deadline, req.Queue); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNotStarted, err)
		}
	}
	offer := &sharedproto.Message{
		Type: sharedproto.TypeGenOffer, Man: req.Manifest, Req: requestID,
		MaxTokens: maxTokens, MaxContext: maxContext, DeadlineMs: deadline,
		Session: req.SessionID, RelayTicket: req.RelayTicket, Sampling: req.Sampling,
	}
	if err := link.SendMessage(inCtx, offer); err != nil {
		return nil, fmt.Errorf("%w: %w: send gen_offer: %v", ErrNotStarted, ErrProtocol, err)
	}
	got, err := link.RecvMessage(inCtx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: receive offer response: %v", ErrNotStarted, ErrProtocol, err)
	}
	switch got.Type {
	case sharedproto.TypeGenDecline:
		if got.Reason == string(sharedproto.ErrCodeBusy) {
			return nil, fmt.Errorf("%w: %w: %s", ErrNotStarted, ErrDeclined, got.Reason)
		}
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
	if err := link.SendMessage(inCtx, input); err != nil {
		if inCtx.Err() != nil {
			// The input may have arrived before the upload was cut off.
			cancelOutput(inCtx, link, got.Lease)
		}
		return nil, fmt.Errorf("%w: send gen_input: %v", ErrProtocol, err)
	}
	cadence := req.Cadence
	if cadence <= 0 {
		cadence = sharedflow.DefaultBatchCadence
	}
	outCtx, cancelOut := context.WithTimeout(ctx, time.Duration(fmax)*cadence+streamDeadlineMargin)
	defer cancelOut()
	var out []uint64
	var topk []sharedproto.TopKEntry
	var lastTopKStep uint64
	haveTopK := false
	var expectedStep uint64
	batches, slots := 0, 0
	for {
		msg, err := link.RecvMessage(outCtx)
		if err != nil {
			if outCtx.Err() != nil {
				cancelOutput(outCtx, link, got.Lease)
			}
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
		// Every frame has the same number of token slots: the real tokens
		// of its step range first, then filler token 0.
		if slots == 0 {
			slots = len(msg.Tokens)
			if slots < minStreamSlots {
				return nil, fmt.Errorf("%w: too few output slots", ErrProtocol)
			}
		}
		if len(msg.Tokens) != slots {
			return nil, fmt.Errorf("%w: output slot count changed", ErrProtocol)
		}
		if msg.StepRange.From != expectedStep || msg.StepRange.To < msg.StepRange.From ||
			msg.StepRange.To-msg.StepRange.From > uint64(slots) {
			return nil, fmt.Errorf("%w: output step gap", ErrProtocol)
		}
		real := int(msg.StepRange.To - msg.StepRange.From)
		for _, tok := range msg.Tokens[real:] {
			if tok != 0 {
				return nil, fmt.Errorf("%w: non-zero output filler", ErrProtocol)
			}
		}
		batches++
		if batches > limit || batches > fmax {
			return nil, fmt.Errorf("%w: too many output frames", ErrProtocol)
		}
		if len(msg.TopK) > 0 {
			if err := validateFrameTopK(msg.TopK, msg.StepRange.From, msg.StepRange.To, lastTopKStep, haveTopK); err != nil {
				return nil, fmt.Errorf("%w: invalid output topk", ErrProtocol)
			}
			if len(topk)+len(msg.TopK) > sharedproto.MaxTokensPerFrame {
				return nil, fmt.Errorf("%w: too many output topk entries", ErrProtocol)
			}
			for _, entry := range msg.TopK {
				topk = append(topk, cloneTopKEntry(entry))
			}
			lastTopKStep = msg.TopK[len(msg.TopK)-1].Step
			haveTopK = true
		}
		out = append(out, msg.Tokens[:real]...)
		if uint64(len(out)) > got.MaxTokens {
			return nil, fmt.Errorf("%w: output above the granted max_tokens", ErrProtocol)
		}
		expectedStep = msg.StepRange.To
		if msg.Done {
			if !isPow2(batches) {
				return nil, fmt.Errorf("%w: output frame count not a power of two", ErrProtocol)
			}
			if msg.OutLen == 0 || msg.OutLen != uint64(len(out)) {
				return nil, fmt.Errorf("%w: out_len does not match the output", ErrProtocol)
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
				steps := [2]uint64{0, uint64(len(out))}
				rc := reciprocity.Receipt{
					Version: reciprocity.ReceiptVersion, Kind: reciprocity.KindGenSteps,
					Manifest: req.Manifest, Donor: req.DonorID, Requester: requester,
					Units: uint64(len(out)), Lease: got.Lease,
					Start: start.UnixMilli(), End: end.UnixMilli(),
					InHash: tokenDigest(req.PromptTokens), OutHash: tokenDigest(out), Steps: &steps,
				}
				receipt, err = exchangeRequesterReceipt(outCtx, link, rc, req.RequesterKey)
				if err != nil {
					return nil, err
				}
			}
			return &WholeResponse{
				Manifest: req.Manifest, RequestID: requestID, LeaseID: got.Lease,
				OutputTokens: out, Batches: batches, TopK: topk, ReceiptDigest: msg.ReceiptDigest,
				Receipt: receipt,
			}, nil
		}
		if outCtx.Err() != nil {
			cancelOutput(outCtx, link, got.Lease)
			return nil, outCtx.Err()
		}
	}
}

// cancelOutput tells the donor the requester gave up on lease.
func cancelOutput(ctx context.Context, link Link, lease string) {
	reason := "user_cancel"
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		reason = "timeout"
	}
	sendBestEffort(ctx, link, &sharedproto.Message{Type: sharedproto.TypeGenCancel, Lease: lease, Reason: reason})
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
	TemplateHash string
	Admit        func(offer *sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode)
	Execute      TokenExecutor
	ErrorCode    func(err error) sharedproto.ErrorCode
	// MaxBatchTokens is the number of token slots per output frame
	// (default 16, at least 8).
	MaxBatchTokens int
	// Cadence is the fixed interval between gen_output frames. Zero means
	// sharedflow.DefaultBatchCadence. The first frame is sent as soon as
	// gen_input arrives.
	Cadence time.Duration
	// TopKWidth is the number of top-k alternatives sent per real step; 0
	// sends no top-k. It is fixed for the whole stream.
	TopKWidth int
	// DonorKey enables over-wire receipt exchange; the donor verifies the
	// requester's signed receipt proposal, countersigns it and returns the
	// dual-signed receipt. OnReceipt is invoked after successful verification.
	DonorKey  ed25519.PrivateKey
	OnReceipt func(reciprocity.SignedReceipt)
	// Queue optionally enables bounded queue_join/queue_pos/queue_leave and
	// per-donor rate/fairness admission before the offer.
	Queue *QueueController
	Now   func() time.Time
}

// WholeDonorResult is metadata and output for one donor-side session.
type WholeDonorResult struct {
	Manifest     string
	RequestID    string
	LeaseID      string
	InputTokens  []uint64
	OutputTokens []uint64
	Batches      int
	TopK         []sharedproto.TopKEntry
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
	var offer *sharedproto.Message
	var err error
	var queueTicket *QueueTicket
	if cfg.Queue != nil {
		offer, queueTicket, err = awaitQueuedOffer(ctx, link, cfg.Queue, sharedflow.ModeWhole, sharedproto.TypeGenOffer, sharedproto.TypeGenDecline, cfg.Manifest, "model")
		if err != nil {
			return nil, err
		}
		defer cfg.Queue.Release(queueTicket)
	} else {
		offer, err = link.RecvMessage(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: receive gen_offer: %v", ErrProtocol, err)
		}
	}
	if offer.Type != sharedproto.TypeGenOffer {
		return nil, fmt.Errorf("%w: expected gen_offer, got %s", ErrProtocol, offer.Type)
	}
	if cfg.Manifest != "" && offer.Man != cfg.Manifest {
		code := sharedproto.ErrCodeUnsupportedModel
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeGenDecline, Reason: string(code)})
		return nil, fmt.Errorf("%w: %s", ErrDeclined, code)
	}
	if !WholeDeadlineOK(offer.DeadlineMs) {
		code := sharedproto.ErrCodeTimeout
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeGenDecline, Reason: string(code)})
		return nil, fmt.Errorf("%w: %s", ErrDeclined, code)
	}
	grant := &DonorGrant{
		LeaseID:        "",
		MaxTokens:      offer.MaxTokens,
		ContextLen:     offer.MaxContext,
		Budget:         sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250},
		DonorCapsClass: DefaultCapsClass,
		ExpiresMs:      DefaultWholeLeaseTTLMs,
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
		grant.ExpiresMs = DefaultWholeLeaseTTLMs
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
		sendBestEffort(ctx, link, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: grant.LeaseID, Code: code})
		return nil, fmt.Errorf("%w: invalid gen_input", ErrProtocol)
	}
	stream, err := streamOutput(ctx, link, cfg, grant.LeaseID, input.Tokens, grant.MaxTokens, offer.DeadlineMs)
	if err != nil {
		return nil, err
	}
	output, topk := stream.output, stream.topk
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
	topkCopy := make([]sharedproto.TopKEntry, len(topk))
	for i := range topk {
		topkCopy[i] = cloneTopKEntry(topk[i])
	}
	return &WholeDonorResult{
		Manifest: offer.Man, RequestID: offer.Req, LeaseID: grant.LeaseID,
		InputTokens: append([]uint64(nil), input.Tokens...), OutputTokens: output, Batches: stream.frames,
		TopK: topkCopy, Receipt: receipt,
	}, nil
}

// StageTensor pairs one concrete tensor spec with raw bytes. It aliases
// sharedproto.StageTensor so stageexec and sharednode share one type.
type StageTensor = sharedproto.StageTensor

// StageRequest is the requester side of one pipeline-stage session.
type StageRequest struct {
	Manifest    string
	Stage       string
	SessionID   string
	RelayTicket string
	RequestID   string
	// Input/InputData are the legacy single-input fields. When Inputs is
	// non-empty it takes precedence and carries one or more named tensors.
	Input            sharedproto.TensorSpec
	InputData        []byte
	Inputs           []StageTensor
	InputSpecDigest  string
	OutputSpecDigest string
	MaxSteps         uint64
	DeadlineMs       uint64
	ContextLen       uint64
	Batch            uint64
	MaxOutputRows    int
	RequesterKey     ed25519.PrivateKey
	DonorID          string
	Queue            *QueueRequest
	// CheckpointRef optionally carries a metadata-only checkpoint/state
	// digest for recompute/resume semantics in stage_offer.
	CheckpointRef string
	// Compression optionally names the manifest-allowlisted wire codec
	// (""/"none", "zstd" or "lz4") for stage tensor frames.
	Compression string
	Now         func() time.Time
}

// StageResponse is the requester-visible stage result. Output/OutputData are
// populated from the first output tensor for single-tensor compatibility;
// Outputs carries all named outputs in wire order.
type StageResponse struct {
	Manifest      string
	Stage         string
	RequestID     string
	LeaseID       string
	Output        sharedproto.TensorSpec
	OutputData    []byte
	Outputs       []StageTensor
	OutputCount   int
	CheckpointRef string
	Receipt       *reciprocity.SignedReceipt
}

// StageResume carries verified output bytes already received from a
// preempted/interrupted stage attempt so a fresh donor can continue from a
// tensor/byte boundary instead of resending completed output. It is transient
// in-memory tensor state and must be zeroed with Zero when abandoned.
type StageResume struct {
	Complete           []StageTensor
	PartialSpec        sharedproto.TensorSpec
	PartialCompression string
	PartialData        []byte
}

// Empty reports whether no output bytes have been retained.
func (r StageResume) Empty() bool { return len(r.Complete) == 0 && len(r.PartialData) == 0 }

// Clone returns an independent copy of the retained output bytes.
func (r StageResume) Clone() StageResume {
	return StageResume{
		Complete: cloneStageTensors(r.Complete), PartialSpec: r.PartialSpec,
		PartialCompression: r.PartialCompression, PartialData: append([]byte(nil), r.PartialData...),
	}
}

// Zero wipes and clears retained output bytes.
func (r *StageResume) Zero() {
	if r == nil {
		return
	}
	zeroStageTensorsData(r.Complete)
	zeroBytes(r.PartialData)
	r.Complete = nil
	r.PartialSpec = sharedproto.TensorSpec{}
	r.PartialCompression = ""
	r.PartialData = nil
}

// RequestStage runs the requester side of one encrypted pipeline-stage session.
// It supports one or more named input/output tensors; single-tensor requests
// keep the legacy Input/InputData fields and response compatibility fields.
func RequestStage(ctx context.Context, link Link, req StageRequest) (*StageResponse, error) {
	resp, _, err := RequestStageResuming(ctx, link, req, StageResume{})
	return resp, err
}

// RequestStageResuming is RequestStage with optional output-stream resumption
// across preemption/churn. On error it returns the latest verified partial
// output (transferred ownership; caller should Zero it when done). On success
// the returned partial is empty. It never applies ledger credit itself.
func RequestStageResuming(ctx context.Context, link Link, req StageRequest, resume StageResume) (*StageResponse, StageResume, error) {
	state := resume
	resp, err := requestStage(ctx, link, req, &state)
	if err != nil {
		return nil, state, err
	}
	return resp, StageResume{}, nil
}

func requestStage(ctx context.Context, link Link, req StageRequest, resume *StageResume) (resp *StageResponse, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqCompression, compressionOK := compression.Normalize(req.Compression)
	if !compressionOK {
		return nil, ErrInvalidConfig
	}
	if link == nil || !manRE.MatchString(req.Manifest) || req.Stage == "" ||
		!validSafeHash(req.InputSpecDigest) || !validSafeHash(req.OutputSpecDigest) ||
		!idRE.MatchString(req.SessionID) || req.RelayTicket == "" ||
		(req.CheckpointRef != "" && (!refRE.MatchString(req.CheckpointRef) || strings.Contains(req.CheckpointRef, ".."))) {
		return nil, ErrInvalidConfig
	}
	inputs, err := normalizeStageInputs(&req)
	if err != nil {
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
	if req.Queue != nil {
		if err := waitInQueue(ctx, link, req.Manifest, req.Stage, requestID, req.SessionID, 1, deadline, req.Queue); err != nil {
			return nil, err
		}
	}
	var work StageResume
	if resume != nil {
		work = *resume
		*resume = StageResume{}
	}
	outputs := work.Complete
	current := work.PartialSpec
	currentData := work.PartialData
	currentCompression, partialCompOK := compression.Normalize(work.PartialCompression)
	done := false
	defer func() {
		if resume == nil {
			zeroStageTensorsData(outputs)
			zeroBytes(currentData)
			return
		}
		if err != nil && !done {
			*resume = StageResume{
				Complete: outputs, PartialSpec: current, PartialCompression: currentCompression,
				PartialData: currentData,
			}
			outputs = nil
			currentData = nil
			return
		}
		zeroStageTensorsData(outputs)
		zeroBytes(currentData)
		*resume = StageResume{}
	}()
	if !compressionOK || !partialCompOK ||
		(currentCompression != "" && (reqCompression == "" || currentCompression != reqCompression)) {
		return nil, ErrInvalidConfig
	}
	expectedCount := uint64(0)
	currentChunk := uint64(0)
	inChunks := len(currentData) > 0
	if len(outputs) > sharedproto.MaxStageTensors ||
		(inChunks && uint64(len(outputs)) >= sharedproto.MaxStageTensors) {
		return nil, ErrInvalidConfig
	}
	seenResumeNames := map[string]bool{}
	rawBytes := 0
	for i := range outputs {
		if _, verr := sharedproto.ValidateTensorSpec(outputs[i].Tensor); verr != nil ||
			sharedproto.ValidateStageTensorData(outputs[i].Tensor, outputs[i].Data) != nil ||
			seenResumeNames[outputs[i].Tensor.Name] {
			return nil, ErrInvalidConfig
		}
		rawBytes += len(outputs[i].Data)
		if rawBytes > sharedproto.MaxStageTensorBytes {
			return nil, ErrInvalidConfig
		}
		seenResumeNames[outputs[i].Tensor.Name] = true
	}
	if inChunks {
		expectedBytes, verr := sharedproto.ValidateTensorSpec(current)
		if verr != nil || expectedBytes <= sharedproto.MaxStageChunkBytes ||
			uint64(len(currentData)) >= expectedBytes ||
			uint64(len(currentData))%sharedproto.MaxStageChunkBytes != 0 {
			return nil, ErrInvalidConfig
		}
	} else if current.Name != "" || currentCompression != "" {
		return nil, ErrInvalidConfig
	}
	offer := &sharedproto.Message{
		Type: sharedproto.TypeStageOffer, Man: req.Manifest, Stage: req.Stage, Req: requestID,
		MaxSteps: maxSteps, DeadlineMs: deadline, InputSpecDigest: req.InputSpecDigest,
		OutputSpecDigest: req.OutputSpecDigest, ContextLen: contextLen, Batch: batch,
		Session: req.SessionID, RelayTicket: req.RelayTicket, CheckpointRef: req.CheckpointRef,
		ResumeTensor: uint64(len(outputs)), ResumeOffset: uint64(len(currentData)),
		Compression: reqCompression,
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
	for i := range inputs {
		if err := sendStageInput(ctx, link, got.Lease, inputs[i].Tensor, inputs[i].Data, uint64(i), uint64(len(inputs)), reqCompression); err != nil {
			return nil, fmt.Errorf("%w: send stage_input: %v", ErrProtocol, err)
		}
	}
	limit := req.MaxOutputRows
	if limit <= 0 || limit > maxOutputFrames {
		limit = maxOutputFrames
	}
	totalBytes := len(currentData)
	frameCount := 0
	for !done {
		msg, err := link.RecvMessage(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: receive stage output: %v", ErrProtocol, err)
		}
		if msg.Type == sharedproto.TypeStageError {
			return nil, fmt.Errorf("%w: %s", ErrProtocol, msg.Code)
		}
		if msg.Type != sharedproto.TypeStageOutput && msg.Type != sharedproto.TypeStageOutputChunk {
			return nil, fmt.Errorf("%w: unexpected stage output %s", ErrProtocol, msg.Type)
		}
		msgCompression, msgCompOK := compression.Normalize(msg.Compression)
		if msg.Lease != got.Lease || msg.Step != 0 || !msgCompOK ||
			(msgCompression != "" && (reqCompression == "" || msgCompression != reqCompression)) ||
			msg.SHA256 != sharedproto.HashBytes(msg.Data) {
			return nil, fmt.Errorf("%w: invalid stage output", ErrProtocol)
		}
		idx, count := sharedproto.StageTensorPosition(msg)
		if expectedCount == 0 {
			if count == 0 || count > sharedproto.MaxStageTensors || count <= uint64(len(outputs)) {
				return nil, fmt.Errorf("%w: invalid stage output tensor count", ErrProtocol)
			}
			expectedCount = count
		} else if count != expectedCount {
			return nil, fmt.Errorf("%w: stage output tensor count changed", ErrProtocol)
		}
		if idx != uint64(len(outputs)) {
			return nil, fmt.Errorf("%w: stage output tensor index gap", ErrProtocol)
		}
		frameCount++
		if frameCount > limit {
			return nil, fmt.Errorf("%w: too many stage frames", ErrProtocol)
		}
		switch msg.Type {
		case sharedproto.TypeStageOutputChunk:
			if msg.Done && !msg.Final {
				return nil, fmt.Errorf("%w: stage output done before final chunk", ErrProtocol)
			}
			if msg.ChunkIndex != currentChunk {
				return nil, fmt.Errorf("%w: stage output chunk gap", ErrProtocol)
			}
			if !inChunks {
				current = msg.Tensor
				currentData = nil
				currentCompression = msgCompression
				inChunks = true
			} else if !sameTensor(current, msg.Tensor) || currentCompression != msgCompression {
				return nil, fmt.Errorf("%w: stage tensor changed", ErrProtocol)
			}
			if len(msg.Data) == 0 || len(msg.Data) > sharedproto.MaxStageChunkBytes {
				return nil, fmt.Errorf("%w: invalid stage output chunk", ErrProtocol)
			}
			if totalBytes+len(msg.Data) > sharedproto.MaxStageTensorBytes {
				return nil, fmt.Errorf("%w: stage output payload too large", ErrProtocol)
			}
			currentData = append(currentData, msg.Data...)
			totalBytes += len(msg.Data)
			currentChunk++
			if msg.Final {
				expectedBytes, verr := sharedproto.ValidateTensorSpec(current)
				if verr != nil {
					done = true
					return nil, fmt.Errorf("%w: invalid stage output tensor spec", ErrProtocol)
				}
				finalData := currentData
				if currentCompression != "" {
					finalData, verr = compression.Decompress(currentCompression, currentData, expectedBytes)
					if verr != nil {
						done = true
						return nil, fmt.Errorf("%w: invalid compressed stage output", ErrProtocol)
					}
				}
				if sharedproto.ValidateStageTensorData(current, finalData) != nil ||
					rawBytes+len(finalData) > sharedproto.MaxStageTensorBytes {
					done = true
					return nil, fmt.Errorf("%w: invalid stage output tensor length", ErrProtocol)
				}
				rawBytes += len(finalData)
				outputs = append(outputs, StageTensor{Tensor: current, Data: finalData})
				current = sharedproto.TensorSpec{}
				currentCompression = ""
				currentData = nil
				inChunks = false
				currentChunk = 0
				if uint64(len(outputs)) == expectedCount {
					if !msg.Done {
						return nil, fmt.Errorf("%w: final stage output missing done", ErrProtocol)
					}
					done = true
				} else if msg.Done {
					return nil, fmt.Errorf("%w: stage output done on non-final tensor", ErrProtocol)
				}
			}
		case sharedproto.TypeStageOutput:
			if inChunks {
				return nil, fmt.Errorf("%w: mixed stage output framing", ErrProtocol)
			}
			if len(msg.Data) == 0 || uint64(len(msg.Data)) > sharedproto.MaxDataFrameBytes {
				return nil, fmt.Errorf("%w: invalid stage output frame", ErrProtocol)
			}
			if totalBytes+len(msg.Data) > sharedproto.MaxStageTensorBytes {
				return nil, fmt.Errorf("%w: stage output payload too large", ErrProtocol)
			}
			expectedBytes, verr := sharedproto.ValidateTensorSpec(msg.Tensor)
			if verr != nil {
				return nil, fmt.Errorf("%w: invalid stage output tensor spec", ErrProtocol)
			}
			finalData := msg.Data
			if msgCompression != "" {
				finalData, verr = compression.Decompress(msgCompression, msg.Data, expectedBytes)
				if verr != nil {
					done = true
					return nil, fmt.Errorf("%w: invalid compressed stage output", ErrProtocol)
				}
			}
			if sharedproto.ValidateStageTensorData(msg.Tensor, finalData) != nil ||
				rawBytes+len(finalData) > sharedproto.MaxStageTensorBytes {
				return nil, fmt.Errorf("%w: invalid stage output tensor length", ErrProtocol)
			}
			rawBytes += len(finalData)
			outputs = append(outputs, StageTensor{Tensor: msg.Tensor, Data: append([]byte(nil), finalData...)})
			totalBytes += len(msg.Data)
			if uint64(len(outputs)) == expectedCount {
				if !msg.Done {
					return nil, fmt.Errorf("%w: final stage output missing done", ErrProtocol)
				}
				done = true
			} else if msg.Done {
				return nil, fmt.Errorf("%w: stage output done on non-final tensor", ErrProtocol)
			}
		}
		if !done && ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if uint64(len(outputs)) != expectedCount || len(outputs) == 0 {
		return nil, fmt.Errorf("%w: stage output set incomplete", ErrProtocol)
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
			InHash: stageTensorsDigest(inputs), OutHash: stageTensorsDigest(outputs),
			Steps: &steps,
		}
		receipt, err = exchangeRequesterReceipt(ctx, link, rc, req.RequesterKey)
		if err != nil {
			return nil, err
		}
	}
	resp = &StageResponse{
		Manifest: req.Manifest, Stage: req.Stage, RequestID: requestID, LeaseID: got.Lease,
		Output: outputs[0].Tensor, OutputData: append([]byte(nil), outputs[0].Data...),
		Outputs: make([]StageTensor, len(outputs)), OutputCount: frameCount,
		CheckpointRef: req.CheckpointRef, Receipt: receipt,
	}
	for i := range outputs {
		resp.Outputs[i] = StageTensor{Tensor: outputs[i].Tensor, Data: append([]byte(nil), outputs[i].Data...)}
	}
	return resp, nil
}

func normalizeStageInputs(req *StageRequest) ([]StageTensor, error) {
	if req == nil {
		return nil, ErrInvalidConfig
	}
	inputs := req.Inputs
	if len(inputs) == 0 {
		if req.Input.Name == "" {
			return nil, ErrInvalidConfig
		}
		inputs = []StageTensor{{Tensor: req.Input, Data: req.InputData}}
	}
	if len(inputs) == 0 || len(inputs) > sharedproto.MaxStageTensors {
		return nil, ErrInvalidConfig
	}
	seen := map[string]bool{}
	total := 0
	out := make([]StageTensor, len(inputs))
	for i := range inputs {
		t := inputs[i]
		if _, err := sharedproto.ValidateTensorSpec(t.Tensor); err != nil ||
			sharedproto.ValidateStageTensorData(t.Tensor, t.Data) != nil || seen[t.Tensor.Name] {
			return nil, ErrInvalidConfig
		}
		seen[t.Tensor.Name] = true
		total += len(t.Data)
		if total > sharedproto.MaxStageTensorBytes {
			return nil, ErrInvalidConfig
		}
		out[i] = StageTensor{Tensor: t.Tensor, Data: append([]byte(nil), t.Data...)}
	}
	return out, nil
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

func cloneStageTensors(tensors []StageTensor) []StageTensor {
	out := make([]StageTensor, len(tensors))
	for i := range tensors {
		out[i] = StageTensor{Tensor: tensors[i].Tensor, Data: append([]byte(nil), tensors[i].Data...)}
	}
	return out
}

func zeroBytes(data []byte) {
	for i := range data {
		data[i] = 0
	}
}

func zeroStageTensorsData(tensors []StageTensor) {
	for i := range tensors {
		zeroBytes(tensors[i].Data)
	}
}

func validateStageOutputs(outputs []StageTensor) error {
	if len(outputs) == 0 || len(outputs) > sharedproto.MaxStageTensors {
		return ErrInvalidConfig
	}
	seen := map[string]bool{}
	total := 0
	for i := range outputs {
		t := outputs[i]
		if _, err := sharedproto.ValidateTensorSpec(t.Tensor); err != nil ||
			sharedproto.ValidateStageTensorData(t.Tensor, t.Data) != nil || seen[t.Tensor.Name] {
			return ErrInvalidConfig
		}
		seen[t.Tensor.Name] = true
		total += len(t.Data)
		if total > sharedproto.MaxStageTensorBytes {
			return ErrInvalidConfig
		}
	}
	return nil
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

// MultiStageExecutor executes one admitted stage with one or more named input
// tensors and returns one or more named outputs.
type MultiStageExecutor interface {
	ExecuteStageTensors(ctx context.Context, leaseID string, inputs []StageTensor) ([]StageTensor, error)
}

// MultiStageExecutorFunc adapts a function to MultiStageExecutor.
type MultiStageExecutorFunc func(ctx context.Context, leaseID string, inputs []StageTensor) ([]StageTensor, error)

func (f MultiStageExecutorFunc) ExecuteStageTensors(ctx context.Context, leaseID string, inputs []StageTensor) ([]StageTensor, error) {
	return f(ctx, leaseID, inputs)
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
	// Execute is the lease-aware dynamic-spec single-tensor execution callback
	// used by the ONNX stage executor. Its returned output tensor is validated
	// before send.
	Execute StageExecutor
	// ExecuteTensors is the multi-tensor lease-aware execution callback. When
	// set it takes precedence over Execute/Transform.
	ExecuteTensors MultiStageExecutor
	// ValidateInput optionally validates a concrete input tensor spec against
	// the signed descriptor pattern. If nil, input must match Tensor exactly.
	ValidateInput func(sharedproto.TensorSpec) error
	// ValidateInputs optionally validates the complete named input set for a
	// multi-tensor stage (names/count/patterns).
	ValidateInputs func([]StageTensor) error
	// Compression is the signed-descriptor wire codec for this stage
	// (""/"none", "zstd" or "lz4"); offers must match it.
	Compression string
	ErrorCode   func(err error) sharedproto.ErrorCode
	// Queue optionally enables bounded queue_join/queue_pos/queue_leave and
	// per-donor rate/fairness admission before the offer.
	Queue      *QueueController
	MaxBatch   uint64
	Budget     sharedproto.Budget
	LeaseTTLMs uint64
	Now        func() time.Time
	DonorKey   ed25519.PrivateKey
	OnReceipt  func(reciprocity.SignedReceipt)
}

// StageDonorResult is metadata and output for one donor-side stage session.
// Inputs/Outputs carry all named tensors; legacy single-tensor fields mirror
// the first tensor for compatibility.
type StageDonorResult struct {
	Manifest      string
	Stage         string
	RequestID     string
	LeaseID       string
	InputData     []byte
	OutputData    []byte
	Output        sharedproto.TensorSpec
	Inputs        []StageTensor
	Outputs       []StageTensor
	CheckpointRef string
	Receipt       *reciprocity.SignedReceipt
}

// ServeStageDonor runs the donor side of one encrypted pipeline-stage session.
func ServeStageDonor(ctx context.Context, link Link, cfg StageDonor) (*StageDonorResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if link == nil || !manRE.MatchString(cfg.Manifest) || cfg.Stage == "" ||
		(cfg.Execute == nil && cfg.ExecuteTensors == nil && cfg.Transform == nil) || cfg.Tensor.Name == "" {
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
	configuredCompression, compressionOK := compression.Normalize(cfg.Compression)
	if !compressionOK {
		return nil, ErrInvalidConfig
	}
	if len(cfg.DonorKey) > 0 && len(cfg.DonorKey) != ed25519.PrivateKeySize {
		return nil, ErrInvalidConfig
	}
	var offer *sharedproto.Message
	var err error
	var queueTicket *QueueTicket
	if cfg.Queue != nil {
		offer, queueTicket, err = awaitQueuedOffer(ctx, link, cfg.Queue, sharedflow.ModePipeline, sharedproto.TypeStageOffer, sharedproto.TypeStageDecline, cfg.Manifest, cfg.Stage)
		if err != nil {
			return nil, err
		}
		defer cfg.Queue.Release(queueTicket)
	} else {
		offer, err = link.RecvMessage(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: receive stage_offer: %v", ErrProtocol, err)
		}
	}
	if offer.Type != sharedproto.TypeStageOffer {
		return nil, fmt.Errorf("%w: expected stage_offer, got %s", ErrProtocol, offer.Type)
	}
	if offer.Man != cfg.Manifest || offer.Stage != cfg.Stage {
		code := sharedproto.ErrCodeUnsupportedModel
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeStageDecline, Reason: string(code)})
		return nil, fmt.Errorf("%w: %s", ErrDeclined, code)
	}
	offerCompression, offerCompOK := compression.Normalize(offer.Compression)
	if !offerCompOK || offerCompression != configuredCompression {
		code := sharedproto.ErrCodeUnsupportedOp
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
	var perTensor func(sharedproto.TensorSpec) bool
	if cfg.ValidateInput != nil {
		perTensor = func(spec sharedproto.TensorSpec) bool { return cfg.ValidateInput(spec) == nil }
	} else if cfg.ValidateInputs == nil {
		perTensor = func(spec sharedproto.TensorSpec) bool { return sameTensor(spec, cfg.Tensor) }
	} else {
		perTensor = func(sharedproto.TensorSpec) bool { return true }
	}
	inputs, err := receiveStageInputs(ctx, link, grant.LeaseID, cfg.Tensor, perTensor, cfg.ValidateInputs, offerCompression)
	if err != nil {
		return nil, err
	}
	var outputs []StageTensor
	stageFail := func(err error, fallback string) (*StageDonorResult, error) {
		code := defaultErrorCode(err)
		if cfg.ErrorCode != nil {
			code = cfg.ErrorCode(err)
		}
		if code == "" {
			code = sharedproto.ErrCodeCap
		}
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeStageError, Lease: grant.LeaseID, Code: code})
		return nil, fmt.Errorf("%w: %s: %s", ErrProtocol, fallback, code)
	}
	switch {
	case cfg.ExecuteTensors != nil:
		outputs, err = cfg.ExecuteTensors.ExecuteStageTensors(ctx, grant.LeaseID, cloneStageTensors(inputs))
		if err == nil {
			if err = validateStageOutputs(outputs); err != nil {
				err = errors.New("invalid stage executor output tensor")
			}
		}
		if err != nil {
			return stageFail(err, "stage executor failed")
		}
	case cfg.Execute != nil:
		if len(inputs) != 1 {
			return stageFail(errors.New("stage executor expects one input tensor"), "stage executor input mismatch")
		}
		outTensor, outData, err := cfg.Execute.ExecuteStage(ctx, grant.LeaseID, inputs[0].Tensor, append([]byte(nil), inputs[0].Data...))
		if err == nil {
			if _, verr := sharedproto.ValidateTensorSpec(outTensor); verr != nil || len(outData) == 0 ||
				sharedproto.ValidateStageTensorData(outTensor, outData) != nil {
				err = errors.New("invalid stage executor output tensor")
			}
		}
		if err != nil {
			return stageFail(err, "stage executor failed")
		}
		outputs = []StageTensor{{Tensor: outTensor, Data: outData}}
	default:
		if len(inputs) != 1 {
			return stageFail(errors.New("stage transform expects one input tensor"), "stage transform input mismatch")
		}
		outData, err := cfg.Transform(append([]byte(nil), inputs[0].Data...))
		if err != nil || len(outData) == 0 {
			return stageFail(err, "stage transform failed")
		}
		outTensor := cfg.Tensor
		if cfg.OutputTensor != nil {
			outTensor = *cfg.OutputTensor
		}
		if _, verr := sharedproto.ValidateTensorSpec(outTensor); verr != nil ||
			sharedproto.ValidateStageTensorData(outTensor, outData) != nil {
			return stageFail(errors.New("invalid stage transform output tensor"), "stage transform output")
		}
		outputs = []StageTensor{{Tensor: outTensor, Data: outData}}
	}
	if err := sendStageOutputsResumeCodec(ctx, link, grant.LeaseID, outputs, offer.ResumeTensor, offer.ResumeOffset, offerCompression); err != nil {
		_ = link.SendMessage(ctx, &sharedproto.Message{Type: sharedproto.TypeStageError, Lease: grant.LeaseID, Code: sharedproto.ErrCodeBadTensor})
		zeroStageTensorsData(outputs)
		return nil, fmt.Errorf("%w: send stage_output: %v", ErrProtocol, err)
	}
	var receipt *reciprocity.SignedReceipt
	if len(cfg.DonorKey) > 0 {
		donorID := identity.NodeID(cfg.DonorKey.Public().(ed25519.PublicKey))
		steps := [2]uint64{0, 1}
		inHash := stageTensorsDigest(inputs)
		outHash := stageTensorsDigest(outputs)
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
	inCopy := cloneStageTensors(inputs)
	outCopy := cloneStageTensors(outputs)
	result := &StageDonorResult{
		Manifest: cfg.Manifest, Stage: cfg.Stage, RequestID: offer.Req, LeaseID: grant.LeaseID,
		Inputs: inCopy, Outputs: outCopy, CheckpointRef: offer.CheckpointRef, Receipt: receipt,
	}
	if len(inCopy) > 0 {
		result.InputData = append([]byte(nil), inCopy[0].Data...)
	}
	if len(outCopy) > 0 {
		result.Output = outCopy[0].Tensor
		result.OutputData = append([]byte(nil), outCopy[0].Data...)
	}
	return result, nil
}

// StageDonorResult is metadata and output for one donor-side stage session.

// waitUntil waits until t, or returns ctx's error if ctx ends first.
func waitUntil(ctx context.Context, t time.Time) error {
	timer := time.NewTimer(max(time.Until(t), 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

// sendBestEffort sends msg even if ctx has ended, waiting at most two
// seconds, and ignores the result: used to tell the peer why we stop.
func sendBestEffort(ctx context.Context, link Link, msg *sharedproto.Message) {
	_ = sendDetached(ctx, link, msg)
}

// sendDetached sends msg without letting ctx's cancellation interrupt it,
// waiting at most two seconds.
func sendDetached(ctx context.Context, link Link, msg *sharedproto.Message) error {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return link.SendMessage(sctx, msg)
}

// worstCaseOutputSize is the encoded size msg would have if every token
// and top-k value took its widest encoding and every step carried k
// top-k alternatives (when k > 0). Padding each frame to at least this
// size keeps the wire size independent of how much of a frame is real.
func worstCaseOutputSize(msg *sharedproto.Message, k int) (int, error) {
	w := *msg
	w.Tokens = make([]uint64, len(msg.Tokens))
	for i := range w.Tokens {
		w.Tokens[i] = math.MaxUint32
	}
	w.TopK = nil
	if k > 0 {
		for s := msg.StepRange.From; s < msg.StepRange.To; s++ {
			e := sharedproto.TopKEntry{Step: s, Tokens: make([]uint64, k), Logprobs: make([]int64, k)}
			for j := 0; j < k; j++ {
				e.Tokens[j] = math.MaxUint32 - uint64(j)
				e.Logprobs[j] = minLogprob
			}
			w.TopK = append(w.TopK, e)
		}
	}
	if w.Done {
		w.OutLen = w.StepRange.To
	}
	raw, err := sharedproto.Encode(&w)
	return len(raw), err
}
