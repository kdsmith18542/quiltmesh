// Package sharedrun is an in-process two-party harness for the Phase 3 Shared
// protocol primitives from 09-shared-inference-routing.md. It wires
// warmroute route entries to relaywire encrypted relay-only transports,
// sharedflow state machines, sharedproto strict CBOR messages, padding/frame
// integrity and optional dual-signed receipt production. It deliberately does
// not provide a production network transport or llama-server/ONNX execution;
// it gives executor and relay integration a deterministic, testable contract.
package sharedrun

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedsession"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

const (
	DefaultMaxBatchTokens = 16
	DefaultMaxTokens      = 32
	DefaultMaxContext     = 1024
	DefaultDeadlineMs     = 1000
	DefaultLeaseTTLMs     = 2000
	MaxRelayedFrames      = 2048
	maxRelayedBytes       = 32 << 20
)

var (
	ErrInvalidConfig = errors.New("sharedrun: invalid config")
	ErrDeclined      = errors.New("sharedrun: request declined")
	ErrProtocol      = errors.New("sharedrun: protocol failure")
)

var (
	manRE  = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	idRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
	hashRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	stagRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

// RelayRecord is metadata recorded by the simulated relay for one opaque
// frame. The relay never inspects/decrypts frame bytes.
type RelayRecord struct {
	Direction string `json:"direction"` // requester_to_donor | donor_to_requester
	Bytes     int    `json:"bytes"`
}

type memoryEndpoint struct {
	ctx  context.Context
	pair *MemoryPair
	dir  string
	out  chan []byte
	in   chan []byte
}

func (e *memoryEndpoint) Send(ctx context.Context, frame []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.ctx.Done():
		return e.ctx.Err()
	default:
	}
	e.pair.record(e.dir, frame)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.ctx.Done():
		return e.ctx.Err()
	case e.out <- append([]byte(nil), frame...):
		return nil
	}
}

func (e *memoryEndpoint) Recv(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.ctx.Done():
		return nil, e.ctx.Err()
	case frame := <-e.in:
		return frame, nil
	}
}

// MemoryPair is a two-endpoint in-memory byte courier with an opaque relay
// transcript. It is only for local tests/harnesses; frames are never inspected
// or decrypted by the relay.
type MemoryPair struct {
	toDonor chan []byte
	toReq   chan []byte
	req     *memoryEndpoint
	donor   *memoryEndpoint
	ctx     context.Context
	cancel  context.CancelFunc

	mu         sync.Mutex
	records    []RelayRecord
	frames     [][]byte
	totalBytes int
}

// NewMemoryPair creates a paired requester/donor courier. buffer sets each
// direction's buffered frame count (minimum 16).
func NewMemoryPair(buffer int) *MemoryPair {
	if buffer < 16 {
		buffer = 16
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &MemoryPair{
		toDonor: make(chan []byte, buffer),
		toReq:   make(chan []byte, buffer),
		ctx:     ctx,
		cancel:  cancel,
	}
	p.req = &memoryEndpoint{ctx: ctx, pair: p, dir: "requester_to_donor", out: p.toDonor, in: p.toReq}
	p.donor = &memoryEndpoint{ctx: ctx, pair: p, dir: "donor_to_requester", out: p.toReq, in: p.toDonor}
	return p
}

func (p *MemoryPair) Requester() Courier { return p.req }
func (p *MemoryPair) Donor() Courier     { return p.donor }
func (p *MemoryPair) Close() {
	if p != nil && p.cancel != nil {
		p.cancel()
	}
}

func (p *MemoryPair) record(direction string, frame []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records = append(p.records, RelayRecord{Direction: direction, Bytes: len(frame)})
	if len(p.frames) < MaxRelayedFrames && p.totalBytes+len(frame) <= maxRelayedBytes {
		p.frames = append(p.frames, append([]byte(nil), frame...))
		p.totalBytes += len(frame)
	}
}

// Transcript returns relay-visible frame metadata in order.
func (p *MemoryPair) Transcript() []RelayRecord {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]RelayRecord(nil), p.records...)
}

// RelayedFrames returns copies of bounded opaque ciphertext frames the relay
// observed (test inspection only).
func (p *MemoryPair) RelayedFrames() [][]byte {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]byte, len(p.frames))
	for i, frame := range p.frames {
		out[i] = append([]byte(nil), frame...)
	}
	return out
}

// Courier carries one direction's opaque encrypted frames.
type Courier interface {
	Send(ctx context.Context, frame []byte) error
	Recv(ctx context.Context) ([]byte, error)
}

type sessionPair struct {
	req       *sharedsession.Session
	donor     *sharedsession.Session
	reqWire   Courier
	donorWire Courier
	mem       *MemoryPair
	path      relaywire.Path
	now       func() time.Time
	sessionID string
}

func newSessionPair(route warmroute.RouteEntry, mode sharedflow.Mode, sessionID string, now func() time.Time) (*sessionPair, error) {
	if now == nil {
		now = time.Now
	}
	if !idRE.MatchString(sessionID) {
		return nil, ErrInvalidConfig
	}
	path := relaywire.Path{RelayURL: route.RelayURL, RelayTicket: route.RelayTicket, Direct: route.Direct}
	if err := relaywire.RequireRelayOnly(path); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	nowTime := now().UTC()
	if !route.LeaseExpires.IsZero() && !route.LeaseExpires.After(nowTime) {
		return nil, fmt.Errorf("%w: route lease expired", ErrInvalidConfig)
	}
	if !route.ExpiresAt.IsZero() && !route.ExpiresAt.After(nowTime) {
		return nil, fmt.Errorf("%w: route hint expired", ErrInvalidConfig)
	}
	rk, err := relaywire.GenerateKey()
	if err != nil {
		return nil, err
	}
	dk, err := relaywire.GenerateKey()
	if err != nil {
		return nil, err
	}
	ri, err := relaywire.NewIntroduce(sessionID, route.RelayTicket, rk, nowTime)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	di, err := relaywire.NewIntroduce(sessionID, route.RelayTicket, dk, nowTime)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	rt, err := relaywire.Establish(relaywire.EstablishConfig{
		Role: relaywire.RoleRequester, OwnKey: rk, OwnIntroduce: ri, PeerIntroduce: di,
		Path: path, Now: now, TTL: time.Hour,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	dt, err := relaywire.Establish(relaywire.EstablishConfig{
		Role: relaywire.RoleDonor, OwnKey: dk, OwnIntroduce: di, PeerIntroduce: ri,
		Path: path, Now: now, TTL: time.Hour,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	rm, err := sharedflow.New(sharedflow.Config{Role: sharedflow.RoleRequester, Mode: mode, Now: now})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	dm, err := sharedflow.New(sharedflow.Config{Role: sharedflow.RoleDonor, Mode: mode, Now: now})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	rs, err := sharedsession.New(sharedsession.Config{Role: sharedflow.RoleRequester, Mode: mode, Machine: rm, Transport: rt, Now: now})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	ds, err := sharedsession.New(sharedsession.Config{Role: sharedflow.RoleDonor, Mode: mode, Machine: dm, Transport: dt, Now: now})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	mem := NewMemoryPair(64)
	return &sessionPair{
		req: rs, donor: ds, reqWire: mem.Requester(), donorWire: mem.Donor(), mem: mem,
		path: path, now: now, sessionID: sessionID,
	}, nil
}

func (p *sessionPair) close() {
	if p == nil {
		return
	}
	if p.req != nil {
		p.req.Close()
	}
	if p.donor != nil {
		p.donor.Close()
	}
	if p.mem != nil {
		p.mem.Close()
	}
}

func (p *sessionPair) sendRecv(ctx context.Context, from *sharedsession.Session, fromWire Courier, to *sharedsession.Session, toWire Courier, msg *sharedproto.Message) (*sharedproto.Message, error) {
	frame, err := from.Send(msg)
	if err != nil {
		return nil, fmt.Errorf("%w: send %s: %v", ErrProtocol, msg.Type, err)
	}
	if err := fromWire.Send(ctx, frame); err != nil {
		return nil, fmt.Errorf("%w: relay send: %v", ErrProtocol, err)
	}
	raw, err := toWire.Recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: relay recv: %v", ErrProtocol, err)
	}
	got, err := to.Receive(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: receive: %v", ErrProtocol, err)
	}
	if got.Type != msg.Type {
		return nil, fmt.Errorf("%w: unexpected message type %s", ErrProtocol, got.Type)
	}
	return got, nil
}

func randomID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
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

func resolveKeys(requesterKey, donorKey ed25519.PrivateKey) (ed25519.PrivateKey, ed25519.PrivateKey, bool, error) {
	r := len(requesterKey) == ed25519.PrivateKeySize
	d := len(donorKey) == ed25519.PrivateKeySize
	if r != d {
		return nil, nil, false, fmt.Errorf("%w: both requester and donor signing keys are required for receipts", ErrInvalidConfig)
	}
	if r && d {
		return requesterKey, donorKey, true, nil
	}
	return nil, nil, false, nil
}

// TokenDigest hashes a token sequence for metadata-only receipt in/out hashes.
func TokenDigest(tokens []uint64) string {
	h := sha256.New()
	var buf [8]byte
	for _, tok := range tokens {
		binary.BigEndian.PutUint64(buf[:], tok)
		_, _ = h.Write(buf[:])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// TokenDigestBytes hashes tensor/output bytes for metadata-only receipts.
func TokenDigestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// WholeDonorConfig are the donor-side hooks for a whole-model session.
type WholeDonorConfig struct {
	Admit func(offer *sharedproto.Message) (bool, sharedproto.ErrorCode)
	// Generate returns output tokens for the accepted input. A non-empty
	// ErrCode makes the donor send a content-free gen_error instead of output.
	Generate func(input *sharedproto.Message, maxTokens uint64) (tokens []uint64, errCode sharedproto.ErrorCode)
}

// WholeConfig configures one whole-model encrypted protocol session.
type WholeConfig struct {
	Route          warmroute.RouteEntry
	Manifest       string
	TemplateHash   string
	PromptTokens   []uint64
	MaxTokens      uint64
	MaxContext     uint64
	DeadlineMs     uint64
	Sampling       sharedproto.Sampling
	Budget         sharedproto.Budget
	DonorCapsClass string
	LeaseTTLMs     uint64
	MaxBatchTokens int
	RequesterKey   ed25519.PrivateKey
	DonorKey       ed25519.PrivateKey
	Now            func() time.Time
	Donor          WholeDonorConfig
}

// WholeResult is the requester-visible result plus metadata-only relay
// transcript and harness ciphertext frame copies.
type WholeResult struct {
	Manifest           string
	RequestID          string
	SessionID          string
	LeaseID            string
	OutputTokens       []uint64
	Batches            int
	PaddedPromptTokens uint64
	Receipt            *reciprocity.SignedReceipt
	Transcript         []RelayRecord
	RelayedFrames      [][]byte
}

// RunWholeModel executes a full encrypted relay-only whole-model session
// between an in-process requester and donor using warmroute route metadata.
func RunWholeModel(ctx context.Context, cfg WholeConfig) (*WholeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if !manRE.MatchString(cfg.Manifest) || !hashRE.MatchString(cfg.TemplateHash) ||
		len(cfg.PromptTokens) == 0 || len(cfg.PromptTokens) > sharedproto.MaxTokensPerFrame {
		return nil, ErrInvalidConfig
	}
	if cfg.Route.Manifest != cfg.Manifest || cfg.Route.Direct || cfg.Route.RelayURL == "" || cfg.Route.RelayTicket == "" {
		return nil, ErrInvalidConfig
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = DefaultMaxTokens
	}
	if cfg.MaxContext == 0 {
		cfg.MaxContext = DefaultMaxContext
	}
	if cfg.DeadlineMs == 0 {
		cfg.DeadlineMs = DefaultDeadlineMs
	}
	if cfg.Budget.WindowMs == 0 {
		cfg.Budget = sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}
	}
	if cfg.DonorCapsClass == "" {
		cfg.DonorCapsClass = "cpu-small"
	}
	if cfg.LeaseTTLMs == 0 {
		cfg.LeaseTTLMs = DefaultLeaseTTLMs
	}
	if cfg.MaxBatchTokens <= 0 {
		cfg.MaxBatchTokens = DefaultMaxBatchTokens
	}
	if cfg.Donor.Generate == nil {
		return nil, fmt.Errorf("%w: donor generator required", ErrInvalidConfig)
	}
	reqKey, donorKey, withReceipt, err := resolveKeys(cfg.RequesterKey, cfg.DonorKey)
	if err != nil {
		return nil, err
	}
	requestID, err := randomID("req-")
	if err != nil {
		return nil, err
	}
	sessionID, err := randomID("session-")
	if err != nil {
		return nil, err
	}
	leaseID, err := randomID("lease-")
	if err != nil {
		return nil, err
	}
	pair, err := newSessionPair(cfg.Route, sharedflow.ModeWhole, sessionID, cfg.Now)
	if err != nil {
		return nil, err
	}
	defer pair.close()
	start := cfg.Now().UTC()
	offer := &sharedproto.Message{
		Type: sharedproto.TypeGenOffer, Man: cfg.Manifest, Req: requestID,
		MaxTokens: cfg.MaxTokens, MaxContext: cfg.MaxContext, DeadlineMs: cfg.DeadlineMs,
		Session: sessionID, RelayTicket: cfg.Route.RelayTicket, Sampling: cfg.Sampling,
	}
	gotOffer, err := pair.sendRecv(ctx, pair.req, pair.reqWire, pair.donor, pair.donorWire, offer)
	if err != nil {
		return nil, err
	}
	if cfg.Donor.Admit != nil {
		if ok, code := cfg.Donor.Admit(gotOffer); !ok {
			if code == "" {
				code = sharedproto.ErrCodeBusy
			}
			decline := &sharedproto.Message{Type: sharedproto.TypeGenDecline, Reason: string(code)}
			if _, err := pair.sendRecv(ctx, pair.donor, pair.donorWire, pair.req, pair.reqWire, decline); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %s", ErrDeclined, code)
		}
	}
	accept := &sharedproto.Message{
		Type: sharedproto.TypeGenAccept, Lease: leaseID, MaxTokens: offer.MaxTokens, ContextLen: cfg.MaxContext,
		Budget: cfg.Budget, DonorCapsClass: cfg.DonorCapsClass, ExpiresMs: cfg.LeaseTTLMs, SamplingEcho: offer.Sampling,
	}
	if _, err := pair.sendRecv(ctx, pair.donor, pair.donorWire, pair.req, pair.reqWire, accept); err != nil {
		return nil, err
	}
	input := &sharedproto.Message{
		Type: sharedproto.TypeGenInput, Lease: leaseID, Tokens: append([]uint64(nil), cfg.PromptTokens...),
		TemplateHash: cfg.TemplateHash, Sampling: sharedproto.Sampling{Seed: cfg.Sampling.Seed},
	}
	gotInput, err := pair.sendRecv(ctx, pair.req, pair.reqWire, pair.donor, pair.donorWire, input)
	if err != nil {
		return nil, err
	}
	outputTokens, code := cfg.Donor.Generate(gotInput, cfg.MaxTokens)
	if code != "" {
		gerr := &sharedproto.Message{Type: sharedproto.TypeGenError, Lease: leaseID, Code: code}
		if _, err := pair.sendRecv(ctx, pair.donor, pair.donorWire, pair.req, pair.reqWire, gerr); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: donor error %s", ErrProtocol, code)
	}
	if len(outputTokens) == 0 {
		return nil, fmt.Errorf("%w: donor returned no output tokens", ErrProtocol)
	}
	batches, err := sharedflow.SplitTokenBatches(outputTokens, cfg.MaxBatchTokens)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	var receipt *reciprocity.SignedReceipt
	var receiptDigest string
	if withReceipt {
		end := cfg.Now().UTC()
		if end.Before(start) {
			end = start
		}
		sr, err := reciprocity.MakeSignedReceipt(reciprocity.Receipt{
			Version: reciprocity.ReceiptVersion, Kind: reciprocity.KindGenSteps, Manifest: cfg.Manifest,
			Lease: leaseID, Units: uint64(len(outputTokens)),
			Start: start.UnixMilli(), End: end.UnixMilli(),
			InHash: TokenDigest(cfg.PromptTokens), OutHash: TokenDigest(outputTokens),
			Steps: &[2]uint64{0, uint64(len(outputTokens))},
		}, donorKey, reqKey)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
		raw, err := sr.MarshalCBOR()
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
		receipt = &sr
		receiptDigest = sharedproto.HashBytes(raw)
	}
	var collected []uint64
	var step uint64
	for i, batch := range batches {
		done := i == len(batches)-1
		out := &sharedproto.Message{
			Type: sharedproto.TypeGenOutput, Lease: leaseID,
			StepRange: sharedproto.StepRange{From: step, To: step + uint64(len(batch))},
			Tokens:    batch, Done: done,
		}
		if done {
			out.ReceiptDigest = receiptDigest
			out.OutLen = out.StepRange.To // this harness sends no padding
		}
		got, err := pair.sendRecv(ctx, pair.donor, pair.donorWire, pair.req, pair.reqWire, out)
		if err != nil {
			return nil, err
		}
		collected = append(collected, got.Tokens...)
		step += uint64(len(batch))
	}
	if len(collected) != len(outputTokens) {
		return nil, fmt.Errorf("%w: output token count mismatch", ErrProtocol)
	}
	paddedPrompt, err := sharedflow.PadPromptTokens(uint64(len(cfg.PromptTokens)))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	return &WholeResult{
		Manifest: cfg.Manifest, RequestID: requestID, SessionID: sessionID, LeaseID: leaseID,
		OutputTokens: collected, Batches: len(batches), PaddedPromptTokens: paddedPrompt,
		Receipt: receipt, Transcript: pair.mem.Transcript(), RelayedFrames: pair.mem.RelayedFrames(),
	}, nil
}

// StageConfig configures one encrypted pipeline-stage session.
type StageConfig struct {
	Route            warmroute.RouteEntry
	Manifest         string
	Stage            string
	Input            sharedproto.TensorSpec
	InputData        []byte
	OutputTensor     *sharedproto.TensorSpec
	InputSpecDigest  string
	OutputSpecDigest string
	MaxSteps         uint64
	DeadlineMs       uint64
	ContextLen       uint64
	Batch            uint64
	Budget           sharedproto.Budget
	LeaseTTLMs       uint64
	RequestID        string
	SessionID        string
	LeaseID          string
	RequesterKey     ed25519.PrivateKey
	DonorKey         ed25519.PrivateKey
	Now              func() time.Time
	Transform        func(input []byte) ([]byte, sharedproto.ErrorCode)
}

// StageResult is the requester-visible result of one pipeline stage.
type StageResult struct {
	Manifest      string
	Stage         string
	RequestID     string
	SessionID     string
	LeaseID       string
	OutputTensor  sharedproto.TensorSpec
	OutputData    []byte
	Receipt       *reciprocity.SignedReceipt
	Transcript    []RelayRecord
	RelayedFrames [][]byte
}

// RunStage executes one encrypted relay-only pipeline-stage session.
func RunStage(ctx context.Context, cfg StageConfig) (*StageResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if !manRE.MatchString(cfg.Manifest) || !stagRE.MatchString(cfg.Stage) ||
		!hashRE.MatchString(cfg.InputSpecDigest) || !hashRE.MatchString(cfg.OutputSpecDigest) ||
		len(cfg.InputData) == 0 || cfg.Input.Name == "" || cfg.Route.Manifest != cfg.Manifest || cfg.Route.Direct ||
		(cfg.Route.Stage != "" && cfg.Route.Stage != cfg.Stage) {
		return nil, ErrInvalidConfig
	}
	if cfg.MaxSteps == 0 {
		cfg.MaxSteps = 4
	}
	if cfg.DeadlineMs == 0 {
		cfg.DeadlineMs = DefaultDeadlineMs
	}
	if cfg.ContextLen == 0 {
		cfg.ContextLen = 64
	}
	if cfg.Batch == 0 {
		cfg.Batch = 1
	}
	if cfg.Budget.WindowMs == 0 {
		cfg.Budget = sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250}
	}
	if cfg.LeaseTTLMs == 0 {
		cfg.LeaseTTLMs = DefaultLeaseTTLMs
	}
	if cfg.Transform == nil {
		return nil, fmt.Errorf("%w: stage transform required", ErrInvalidConfig)
	}
	reqKey, donorKey, withReceipt, err := resolveKeys(cfg.RequesterKey, cfg.DonorKey)
	if err != nil {
		return nil, err
	}
	requestID := cfg.RequestID
	if requestID == "" {
		requestID, err = randomID("req-")
		if err != nil {
			return nil, err
		}
	}
	sessionID := cfg.SessionID
	if sessionID == "" {
		sessionID, err = randomID("session-")
		if err != nil {
			return nil, err
		}
	}
	leaseID := cfg.LeaseID
	if leaseID == "" {
		leaseID, err = randomID("lease-")
		if err != nil {
			return nil, err
		}
	}
	if !idRE.MatchString(requestID) || !idRE.MatchString(sessionID) || !idRE.MatchString(leaseID) {
		return nil, ErrInvalidConfig
	}
	pair, err := newSessionPair(cfg.Route, sharedflow.ModePipeline, sessionID, cfg.Now)
	if err != nil {
		return nil, err
	}
	defer pair.close()
	start := cfg.Now().UTC()
	offer := &sharedproto.Message{
		Type: sharedproto.TypeStageOffer, Man: cfg.Manifest, Stage: cfg.Stage, Req: requestID,
		MaxSteps: cfg.MaxSteps, DeadlineMs: cfg.DeadlineMs,
		InputSpecDigest: cfg.InputSpecDigest, OutputSpecDigest: cfg.OutputSpecDigest,
		ContextLen: cfg.ContextLen, Batch: cfg.Batch, Session: sessionID, RelayTicket: cfg.Route.RelayTicket,
	}
	if _, err := pair.sendRecv(ctx, pair.req, pair.reqWire, pair.donor, pair.donorWire, offer); err != nil {
		return nil, err
	}
	accept := &sharedproto.Message{
		Type: sharedproto.TypeStageAccept, Lease: leaseID, Stage: cfg.Stage, MaxBatch: cfg.Batch,
		DeadlineMs: cfg.DeadlineMs, Budget: cfg.Budget, Tensor: cfg.Input, ExpiresMs: cfg.LeaseTTLMs,
	}
	if _, err := pair.sendRecv(ctx, pair.donor, pair.donorWire, pair.req, pair.reqWire, accept); err != nil {
		return nil, err
	}
	inputMsg := &sharedproto.Message{
		Type: sharedproto.TypeStageInput, Lease: leaseID, Step: 0, Tensor: cfg.Input,
		Data: append([]byte(nil), cfg.InputData...), SHA256: sharedproto.HashBytes(cfg.InputData),
	}
	gotInput, err := pair.sendRecv(ctx, pair.req, pair.reqWire, pair.donor, pair.donorWire, inputMsg)
	if err != nil {
		return nil, err
	}
	outData, code := cfg.Transform(gotInput.Data)
	if code != "" {
		gerr := &sharedproto.Message{Type: sharedproto.TypeStageError, Lease: leaseID, Code: code}
		if _, err := pair.sendRecv(ctx, pair.donor, pair.donorWire, pair.req, pair.reqWire, gerr); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: stage error %s", ErrProtocol, code)
	}
	if len(outData) == 0 {
		return nil, fmt.Errorf("%w: stage transform returned no output", ErrProtocol)
	}
	outTensor := cfg.Input
	if cfg.OutputTensor != nil {
		outTensor = *cfg.OutputTensor
	}
	outputMsg := &sharedproto.Message{
		Type: sharedproto.TypeStageOutput, Lease: leaseID, Step: 0, Tensor: outTensor,
		Data: append([]byte(nil), outData...), SHA256: sharedproto.HashBytes(outData), Done: true,
	}
	gotOutput, err := pair.sendRecv(ctx, pair.donor, pair.donorWire, pair.req, pair.reqWire, outputMsg)
	if err != nil {
		return nil, err
	}
	if gotOutput.SHA256 != sharedproto.HashBytes(gotOutput.Data) || !sameTensor(gotOutput.Tensor, outTensor) {
		return nil, fmt.Errorf("%w: stage output mismatch", ErrProtocol)
	}
	var receipt *reciprocity.SignedReceipt
	if withReceipt {
		end := cfg.Now().UTC()
		if end.Before(start) {
			end = start
		}
		sr, err := reciprocity.MakeSignedReceipt(reciprocity.Receipt{
			Version: reciprocity.ReceiptVersion, Kind: reciprocity.KindStageSteps,
			Manifest: cfg.Manifest, Stage: cfg.Stage, Lease: leaseID, Units: 1,
			Start: start.UnixMilli(), End: end.UnixMilli(),
			InHash: TokenDigestBytes(cfg.InputData), OutHash: TokenDigestBytes(gotOutput.Data),
			Steps: &[2]uint64{0, 1},
		}, donorKey, reqKey)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
		receipt = &sr
	}
	return &StageResult{
		Manifest: cfg.Manifest, Stage: cfg.Stage, RequestID: requestID, SessionID: sessionID, LeaseID: leaseID,
		OutputTensor: outTensor, OutputData: append([]byte(nil), gotOutput.Data...), Receipt: receipt,
		Transcript: pair.mem.Transcript(), RelayedFrames: pair.mem.RelayedFrames(),
	}, nil
}

// PipelineResult chains stage results in order.
type PipelineResult struct {
	Stages     []*StageResult
	Output     []byte
	Receipts   []*reciprocity.SignedReceipt
	Transcript []RelayRecord
}

// RunPipeline runs stages sequentially, feeding each stage's output bytes and
// tensor spec into the next stage. Warmroute planning/placement is the
// caller's responsibility; each stage establishes its own relay-only session.
func RunPipeline(ctx context.Context, stages []StageConfig) (*PipelineResult, error) {
	if len(stages) == 0 {
		return nil, ErrInvalidConfig
	}
	res := &PipelineResult{}
	var prev *StageResult
	for i := range stages {
		cfg := stages[i]
		if i > 0 && cfg.Route.DonorID != "" && cfg.Route.DonorID == stages[i-1].Route.DonorID {
			return nil, fmt.Errorf("%w: adjacent stages reuse donor", ErrInvalidConfig)
		}
		if prev != nil {
			cfg.Input = prev.OutputTensor
			cfg.InputData = append([]byte(nil), prev.OutputData...)
		}
		out, err := RunStage(ctx, cfg)
		if err != nil {
			return nil, err
		}
		res.Stages = append(res.Stages, out)
		res.Output = append([]byte(nil), out.OutputData...)
		if out.Receipt != nil {
			res.Receipts = append(res.Receipts, out.Receipt)
		}
		res.Transcript = append(res.Transcript, out.Transcript...)
		prev = out
	}
	return res, nil
}
