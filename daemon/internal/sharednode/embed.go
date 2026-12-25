package sharednode

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// EmbedExecutor runs one admitted embedding forward (SPEC §10.4). The daemon
// wires this to the local/embed path so admission/lease/duty stay enforced
// inside the Shared executor. Returned vectors are the pooled embeddings for
// the input tokens; the donor never logs them.
type EmbedExecutor interface {
	Embed(ctx context.Context, leaseID string, inputTokens []uint64) ([]float32, error)
}

// EmbedExecutorFunc adapts a function to EmbedExecutor.
type EmbedExecutorFunc func(ctx context.Context, leaseID string, inputTokens []uint64) ([]float32, error)

func (f EmbedExecutorFunc) Embed(ctx context.Context, leaseID string, inputTokens []uint64) ([]float32, error) {
	return f(ctx, leaseID, inputTokens)
}

// EmbedDonor configures the donor side of one embedding session. The
// handshake reuses gen_accept/gen_decline for the lease; the one forward is
// embed_offer → embed_input → embed_output (09 §5.3.1).
type EmbedDonor struct {
	Manifest     string
	TemplateHash string
	Admit        func(offer *sharedproto.Message) (*DonorGrant, sharedproto.ErrorCode)
	Execute      EmbedExecutor
	// OutputDim, when >0, fixes the expected vector dimension (manifest
	// output_dim). A mismatch fails closed.
	OutputDim int
	// MaxVectorBytes bounds the sealed vector payload (default 4 MiB).
	MaxVectorBytes int
	// DonorKey enables over-wire receipt exchange (metadata only).
	DonorKey  ed25519.PrivateKey
	OnReceipt func(reciprocity.SignedReceipt)
	ErrorCode func(err error) sharedproto.ErrorCode
	// Queue optionally enables bounded queue_join/queue_pos/queue_leave and
	// per-donor rate/fairness admission before the offer.
	Queue *QueueController
	Now   func() time.Time
}

// EmbedDonorResult is metadata and the pooled vector for one donor session.
type EmbedDonorResult struct {
	Manifest  string
	RequestID string
	LeaseID   string
	Input     []uint64
	Dim       int
	// Vector is the pooled embedding. Callers must zero it after use.
	Vector  []float32
	Receipt *reciprocity.SignedReceipt
}

const defaultMaxEmbedBytes = 4 << 20

// embedGrantWait is how long a requester waits for the donor to answer its
// offer, which a donor does at once.
const embedGrantWait = 10 * time.Second

// ServeEmbedDonor runs the donor side of one embedding session. It sends
// content-free gen_decline/gen_error on admission or execution failures and
// never logs vectors.
func ServeEmbedDonor(ctx context.Context, link Link, cfg EmbedDonor) (*EmbedDonorResult, error) {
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
	if cfg.Queue != nil {
		var queueTicket *QueueTicket
		offer, queueTicket, err = awaitQueuedOffer(ctx, link, cfg.Queue, sharedflow.ModeWhole,
			sharedproto.TypeEmbedOffer, sharedproto.TypeGenDecline, cfg.Manifest, "model")
		if err != nil {
			return nil, err
		}
		defer cfg.Queue.Release(queueTicket)
	} else {
		offer, err = link.RecvMessage(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: receive embed_offer: %v", ErrProtocol, err)
		}
	}
	if offer.Type != sharedproto.TypeEmbedOffer {
		return nil, fmt.Errorf("%w: expected embed_offer, got %s", ErrProtocol, offer.Type)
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
		MaxTokens:      1,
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
	if !idRE.MatchString(grant.LeaseID) || grant.ContextLen == 0 || grant.Budget.WindowMs == 0 || grant.ExpiresMs == 0 {
		return nil, ErrInvalidConfig
	}
	accept := &sharedproto.Message{
		Type: sharedproto.TypeGenAccept, Lease: grant.LeaseID,
		ContextLen: grant.ContextLen, Budget: grant.Budget, DonorCapsClass: grant.DonorCapsClass,
		ExpiresMs: grant.ExpiresMs,
	}
	// MaxTokens is required on gen_accept; embeddings use one step.
	accept.MaxTokens = 1
	if err := link.SendMessage(ctx, accept); err != nil {
		return nil, fmt.Errorf("%w: send gen_accept: %v", ErrProtocol, err)
	}

	input, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive embed_input: %v", ErrProtocol, err)
	}
	if input.Type != sharedproto.TypeEmbedInput || input.Lease != grant.LeaseID ||
		(cfg.TemplateHash != "" && input.TemplateHash != cfg.TemplateHash) {
		code := sharedproto.ErrCodeBadTensor
		sendBestEffort(ctx, link, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: grant.LeaseID, Code: code})
		return nil, fmt.Errorf("%w: invalid embed_input", ErrProtocol)
	}

	vec, err := cfg.Execute.Embed(ctx, grant.LeaseID, input.Tokens)
	if err != nil {
		code := sharedproto.ErrCodeCap
		if cfg.ErrorCode != nil {
			code = cfg.ErrorCode(err)
		} else {
			code = defaultErrorCode(err)
		}
		sendBestEffort(ctx, link, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: grant.LeaseID, Code: code})
		return nil, err
	}
	if len(vec) == 0 {
		sendBestEffort(ctx, link, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: grant.LeaseID, Code: sharedproto.ErrCodeBadTensor})
		return nil, errors.New("embed: empty vector")
	}
	// Fail closed on a dim that does not match the signed output_dim.
	if cfg.OutputDim > 0 && len(vec) != cfg.OutputDim {
		sendBestEffort(ctx, link, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: grant.LeaseID, Code: sharedproto.ErrCodeBadTensor})
		return nil, fmt.Errorf("embed: vector dim %d want %d", len(vec), cfg.OutputDim)
	}
	maxBytes := cfg.MaxVectorBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxEmbedBytes
	}
	// Seal the tensor to the worst-case size for the signed output_dim
	// (09 §5.3.1, 08 §5 P5): one constant-size frame per model, so the
	// payload length never tracks input length or a short vector.
	sealedDim := len(vec)
	if cfg.OutputDim > 0 {
		sealedDim = cfg.OutputDim
	}
	raw := f32le(vec)
	if len(raw) < sealedDim*4 {
		raw = append(raw, make([]byte, sealedDim*4-len(raw))...)
	}
	if len(raw) > maxBytes {
		sendBestEffort(ctx, link, &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: grant.LeaseID, Code: sharedproto.ErrCodeBadTensor})
		return nil, errors.New("embed: vector exceeds max bytes")
	}
	spec := sharedproto.TensorSpec{
		Name:  "embedding",
		DType: "f32",
		Shape: []uint64{uint64(sealedDim)},
	}
	out := &sharedproto.Message{
		Type: sharedproto.TypeEmbedOutput, Lease: grant.LeaseID,
		Done: true, OutLen: uint64(len(vec)),
		Tensor: spec, Data: raw, SHA256: sharedproto.HashBytes(raw),
	}
	if err := link.SendMessage(ctx, out); err != nil {
		return nil, fmt.Errorf("%w: send embed_output: %v", ErrProtocol, err)
	}
	var receipt *reciprocity.SignedReceipt
	if len(cfg.DonorKey) > 0 {
		nowFn := cfg.Now
		if nowFn == nil {
			nowFn = time.Now
		}
		donorID := identity.NodeID(cfg.DonorKey.Public().(ed25519.PublicKey))
		inHash := tokenDigest(input.Tokens)
		outHash := sharedproto.HashBytes(raw)
		now := nowFn().UTC()
		steps := [2]uint64{0, uint64(len(vec))}
		validate := func(r reciprocity.Receipt) error {
			return validateReceiptFields(r, reciprocity.KindGenSteps, offer.Man, "", grant.LeaseID, donorID,
				uint64(len(vec)), &steps, inHash, outHash, now)
		}
		receipt, err = donorReceiveAndCountersign(ctx, link, cfg.DonorKey, validate, cfg.OnReceipt)
		if err != nil {
			return nil, err
		}
	}
	return &EmbedDonorResult{
		Manifest: offer.Man, RequestID: offer.Req, LeaseID: grant.LeaseID,
		Input: append([]uint64(nil), input.Tokens...), Dim: len(vec), Vector: vec, Receipt: receipt,
	}, nil
}

// EmbedRequest is the requester side of one embedding session.
type EmbedRequest struct {
	Manifest     string
	SessionID    string
	RelayTicket  string
	RequestID    string
	Input        []uint64
	TemplateHash string
	MaxContext   uint64
	DeadlineMs   uint64
	OutputDim    int
	RequesterKey ed25519.PrivateKey
	DonorID      string
	// Queue optionally joins the donor's bounded queue before the offer
	// (required when the selected donor enforces queue/rate admission).
	Queue *QueueRequest
	Now   func() time.Time
}

// EmbedResponse is the requester-visible embedding result.
type EmbedResponse struct {
	Manifest  string
	RequestID string
	LeaseID   string
	Dim       int
	// Vector is the pooled embedding; caller must zero after use.
	Vector  []float32
	Receipt *reciprocity.SignedReceipt
}

// RequestEmbed runs the requester side of one embedding session (one
// forward, no sampling). The vector is verified against the sealed tensor
// hash before it is returned.
func RequestEmbed(ctx context.Context, link Link, req EmbedRequest) (*EmbedResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if link == nil || req.OutputDim < 0 {
		return nil, ErrInvalidConfig
	}
	if len(req.Input) == 0 {
		return nil, ErrInvalidConfig
	}
	deadline := req.DeadlineMs
	if deadline == 0 {
		deadline = DefaultDeadlineMs
	}
	maxContext := req.MaxContext
	if maxContext == 0 {
		maxContext = uint64(1 << 20)
	}
	offer := &sharedproto.Message{
		Type: sharedproto.TypeEmbedOffer,
		Man:  req.Manifest, Req: req.RequestID,
		Session: req.SessionID, RelayTicket: req.RelayTicket,
		MaxContext: maxContext, DeadlineMs: deadline,
	}
	if offer.Req == "" {
		id, err := randomID("req-")
		if err != nil {
			return nil, err
		}
		offer.Req = id
	}
	if offer.Session == "" {
		id, err := randomID("session-")
		if err != nil {
			return nil, err
		}
		offer.Session = id
	}
	if req.Queue != nil {
		// One forward per embed request (maxTokens 1) joins the donor queue
		// before the offer, matching the whole-model requester.
		if err := waitInQueue(ctx, link, req.Manifest, "model", offer.Req, offer.Session, 1, deadline, req.Queue); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNotStarted, err)
		}
	}
	if err := link.SendMessage(ctx, offer); err != nil {
		return nil, fmt.Errorf("%w: %w: send embed_offer: %v", ErrNotStarted, ErrProtocol, err)
	}
	grantCtx, cancel := context.WithTimeout(ctx, embedGrantWait)
	defer cancel()
	grant, err := link.RecvMessage(grantCtx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: receive embed grant: %v", ErrNotStarted, ErrProtocol, err)
	}
	switch grant.Type {
	case sharedproto.TypeGenDecline:
		if grant.Reason == string(sharedproto.ErrCodeBusy) {
			return nil, fmt.Errorf("%w: %w: %s", ErrNotStarted, ErrDeclined, grant.Reason)
		}
		return nil, fmt.Errorf("%w: %s", ErrDeclined, grant.Reason)
	case sharedproto.TypeGenAccept:
	default:
		return nil, fmt.Errorf("%w: expected gen_accept, got %s", ErrProtocol, grant.Type)
	}
	if err := link.SendMessage(ctx, &sharedproto.Message{
		Type: sharedproto.TypeEmbedInput, Lease: grant.Lease,
		TemplateHash: req.TemplateHash, Tokens: append([]uint64(nil), req.Input...),
	}); err != nil {
		return nil, fmt.Errorf("%w: send embed_input: %v", ErrProtocol, err)
	}
	out, err := link.RecvMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: receive embed_output: %v", ErrProtocol, err)
	}
	if out.Type == sharedproto.TypeGenError {
		return nil, fmt.Errorf("%w: %s", ErrProtocol, out.Code)
	}
	if out.Type != sharedproto.TypeEmbedOutput || out.Lease != grant.Lease || !out.Done {
		return nil, fmt.Errorf("%w: invalid embed_output", ErrProtocol)
	}
	if out.SHA256 == "" || out.SHA256 != sharedproto.HashBytes(out.Data) {
		return nil, fmt.Errorf("%w: embed_output payload hash", ErrProtocol)
	}
	if req.OutputDim > 0 {
		// Sealed tensor is exactly the signed output_dim (09 §5.3.1).
		if int(out.OutLen) != req.OutputDim || len(out.Data) != req.OutputDim*4 {
			return nil, fmt.Errorf("%w: embed_output dim %d want %d", ErrProtocol, out.OutLen, req.OutputDim)
		}
	} else if int(out.OutLen)*4 != len(out.Data) {
		return nil, fmt.Errorf("%w: embed_output data length", ErrProtocol)
	}
	vec := f32leDecode(out.Data)
	if uint64(len(vec)) != out.OutLen {
		return nil, fmt.Errorf("%w: embed_output dim mismatch", ErrProtocol)
	}
	var receipt *reciprocity.SignedReceipt
	if len(req.RequesterKey) > 0 {
		nowFn := req.Now
		if nowFn == nil {
			nowFn = time.Now
		}
		requester, err := requesterID(req.RequesterKey)
		if err != nil {
			return nil, ErrInvalidConfig
		}
		start := nowFn().UTC()
		end := start
		steps := [2]uint64{0, uint64(len(vec))}
		rc := reciprocity.Receipt{
			Version: reciprocity.ReceiptVersion, Kind: reciprocity.KindGenSteps,
			Manifest: req.Manifest, Donor: req.DonorID, Requester: requester,
			Units: uint64(len(vec)), Lease: grant.Lease,
			Start: start.UnixMilli(), End: end.UnixMilli(),
			InHash: tokenDigest(req.Input), OutHash: sharedproto.HashBytes(out.Data),
			Steps: &steps,
		}
		receipt, err = exchangeRequesterReceipt(ctx, link, rc, req.RequesterKey)
		if err != nil {
			return nil, err
		}
	}
	return &EmbedResponse{
		Manifest: req.Manifest, RequestID: offer.Req, LeaseID: grant.Lease,
		Dim: len(vec), Vector: vec, Receipt: receipt,
	}, nil
}

func f32le(v []float32) []byte {
	out := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(x))
	}
	return out
}

func f32leDecode(b []byte) []float32 {
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

// ZeroEmbedVector clears a pooled embedding after use.
func ZeroEmbedVector(v []float32) {
	for i := range v {
		v[i] = 0
	}
}
