package sharedflow

import (
	"errors"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

type Role string

const (
	RoleRequester Role = "requester"
	RoleDonor     Role = "donor"
)

type Mode string

const (
	ModeWhole    Mode = "whole"
	ModePipeline Mode = "pipeline"
)

type Phase string

const (
	PhaseIdle      Phase = "idle"
	PhaseQueued    Phase = "queued"
	PhaseOffered   Phase = "offered"
	PhaseAccepted  Phase = "accepted"
	PhaseLinking   Phase = "linking" // a chain donor opening links and loading
	PhaseInput     Phase = "input"
	PhaseStreaming Phase = "streaming"
	PhaseCompleted Phase = "completed"
	PhaseDeclined  Phase = "declined"
	PhaseCancelled Phase = "cancelled"
	PhaseFailed    Phase = "failed"
)

// Errors are fixed sentinel strings and never contain prompt/answer/tensor
// values or other peer-supplied content.
var (
	ErrNilMessage      = errors.New("sharedflow: nil message")
	ErrWrongRole       = errors.New("sharedflow: message direction not allowed for role")
	ErrWrongMode       = errors.New("sharedflow: message type not allowed for mode")
	ErrInvalidState    = errors.New("sharedflow: invalid state transition")
	ErrOfferMismatch   = errors.New("sharedflow: message does not match the active offer")
	ErrLeaseMismatch   = errors.New("sharedflow: lease does not match the active lease")
	ErrLeaseExpired    = errors.New("sharedflow: lease expired")
	ErrStepGap         = errors.New("sharedflow: output step gap or duplicate")
	ErrChunkGap        = errors.New("sharedflow: chunk sequence gap or duplicate")
	ErrCancelled       = errors.New("sharedflow: session cancelled")
	ErrAlreadyTerminal = errors.New("sharedflow: session already terminal")
)

// Config configures one per-conversation protocol state machine.
type Config struct {
	Role Role
	Mode Mode
	Now  func() time.Time
	// MaxLeaseTTL caps accepted lease lifetimes; 0 uses 90s, enough for a
	// whole-model output stream of up to 1024 beats.
	MaxLeaseTTL time.Duration
}

// Snapshot is metadata-only session state (no tokens, prompts, tensors).
type Snapshot struct {
	Role          Role
	Mode          Mode
	Phase         Phase
	Manifest      string
	RequestID     string
	Lease         string
	Stage         string
	LeaseExpires  time.Time
	NextOutStep   uint64
	NextInStep    uint64
	InputTokens   uint64
	OutputTokens  uint64
	QueuePosition uint64
	QueueETAMs    uint64
}

// Machine validates protocol transitions for one requester or donor session.
type Machine struct {
	role        Role
	mode        Mode
	now         func() time.Time
	maxLeaseTTL time.Duration

	phase          Phase
	man            string
	req            string
	lease          string
	stage          string
	leaseExpires   time.Time
	nextOutStep    uint64
	nextInStep     uint64
	outChunk       uint64
	inChunk        uint64
	inTensor       uint64
	inTensorCount  uint64
	outTensor      uint64
	outTensorCount uint64
	inputTokens    uint64
	outputTokens   uint64
	queuePos       uint64
	queueETAMs     uint64
	receiptMsgs    int
	closeCrossed   bool // a chain_close came after chain_closed

	chain    string
	linked   bool
	chainTTL uint64 // accepted expires_ms, restarted at chain_ready
}

// ChainSetupTimeout is how long a donor has to open its links and load its
// layers, which outlasts an ordinary lease.
const ChainSetupTimeout = 3 * time.Minute

// ChainSetupTTL is how long a session waits for chain_ready. It is longer than
// the donor's own limit, so that a donor which used all of that can still stop
// its worker and report the failure.
const ChainSetupTTL = ChainSetupTimeout + 30*time.Second

// New validates cfg and returns an idle session machine.
func New(cfg Config) (*Machine, error) {
	if cfg.Role != RoleRequester && cfg.Role != RoleDonor {
		return nil, ErrWrongRole
	}
	if cfg.Mode != ModeWhole && cfg.Mode != ModePipeline {
		return nil, ErrWrongMode
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	maxTTL := cfg.MaxLeaseTTL
	if maxTTL <= 0 {
		maxTTL = 90 * time.Second
	}
	return &Machine{role: cfg.Role, mode: cfg.Mode, now: now, maxLeaseTTL: maxTTL, phase: PhaseIdle}, nil
}

// State returns the metadata-only snapshot.
func (m *Machine) State() Snapshot {
	return Snapshot{
		Role: m.role, Mode: m.mode, Phase: m.phase, Manifest: m.man, RequestID: m.req,
		Lease: m.lease, Stage: m.stage, LeaseExpires: m.leaseExpires,
		NextOutStep: m.nextOutStep, NextInStep: m.nextInStep,
		InputTokens: m.inputTokens, OutputTokens: m.outputTokens,
		QueuePosition: m.queuePos, QueueETAMs: m.queueETAMs,
	}
}

func (m *Machine) terminal() bool {
	return m.phase == PhaseCompleted || m.phase == PhaseDeclined || m.phase == PhaseCancelled || m.phase == PhaseFailed
}

func (m *Machine) activeLease() bool {
	return m.phase == PhaseAccepted || m.phase == PhaseLinking || m.phase == PhaseInput || m.phase == PhaseStreaming
}

func (m *Machine) checkLease(msg *sharedproto.Message) error {
	if !m.activeLease() {
		return nil
	}
	if !m.leaseExpires.IsZero() && !m.now().Before(m.leaseExpires) {
		m.phase = PhaseFailed
		m.lease = ""
		return ErrLeaseExpired
	}
	if msg.Lease != "" && m.lease != "" && msg.Lease != m.lease {
		return ErrLeaseMismatch
	}
	return nil
}

func (m *Machine) checkOfferMatch(msg *sharedproto.Message) error {
	if msg.Man != "" && m.man != "" && msg.Man != m.man {
		return ErrOfferMismatch
	}
	if msg.Req != "" && m.req != "" && msg.Req != m.req {
		return ErrOfferMismatch
	}
	if msg.Stage != "" && m.stage != "" && msg.Stage != m.stage {
		return ErrOfferMismatch
	}
	if msg.Chain != "" && msg.Chain != m.chain {
		return ErrOfferMismatch
	}
	return nil
}

func (m *Machine) leaseDeadline(expiresMs uint64) time.Time {
	if expiresMs == 0 {
		return time.Time{}
	}
	d := time.Duration(expiresMs) * time.Millisecond
	if d > m.maxLeaseTTL {
		d = m.maxLeaseTTL
	}
	return m.now().Add(d)
}

func isRequesterSend(t sharedproto.Type) bool {
	switch t {
	case sharedproto.TypeGenOffer, sharedproto.TypeGenInput, sharedproto.TypeGenInputChunk,
		sharedproto.TypeGenCancel, sharedproto.TypeEmbedOffer, sharedproto.TypeEmbedInput,
		sharedproto.TypeStageOffer, sharedproto.TypeStageInput,
		sharedproto.TypeStageInputChunk, sharedproto.TypeStageCancel,
		sharedproto.TypeQueueJoin, sharedproto.TypeQueueLeave, sharedproto.TypeReceipt:
		return true
	}
	return false
}

func isDonorSend(t sharedproto.Type) bool {
	switch t {
	case sharedproto.TypeGenAccept, sharedproto.TypeGenDecline, sharedproto.TypeGenOutput,
		sharedproto.TypeGenError, sharedproto.TypeEmbedOutput,
		sharedproto.TypeStageAccept, sharedproto.TypeStageDecline,
		sharedproto.TypeStageOutput, sharedproto.TypeStageOutputChunk, sharedproto.TypeStageError,
		sharedproto.TypeQueuePos, sharedproto.TypeReceipt:
		return true
	}
	return false
}

func (m *Machine) typeAllowed(t sharedproto.Type) error {
	switch t {
	case sharedproto.TypeChainLink, sharedproto.TypeChainReady, sharedproto.TypeChainClose, sharedproto.TypeChainClosed:
		if m.mode != ModePipeline {
			return ErrWrongMode
		}
		return nil
	}
	if m.role == RoleRequester {
		if isRequesterSend(t) {
			if m.mode == ModeWhole && (t == sharedproto.TypeStageOffer || t == sharedproto.TypeStageInput ||
				t == sharedproto.TypeStageInputChunk || t == sharedproto.TypeStageCancel) {
				return ErrWrongMode
			}
			if m.mode == ModePipeline && (t == sharedproto.TypeGenOffer || t == sharedproto.TypeGenInput ||
				t == sharedproto.TypeGenInputChunk || t == sharedproto.TypeGenCancel) {
				return ErrWrongMode
			}
			return nil
		}
		switch t {
		case sharedproto.TypeGenAccept, sharedproto.TypeGenDecline, sharedproto.TypeGenOutput, sharedproto.TypeGenError,
			sharedproto.TypeEmbedOutput,
			sharedproto.TypeStageAccept, sharedproto.TypeStageDecline, sharedproto.TypeStageOutput,
			sharedproto.TypeStageOutputChunk, sharedproto.TypeStageError, sharedproto.TypeQueuePos:
			if m.mode == ModeWhole && (t == sharedproto.TypeStageAccept || t == sharedproto.TypeStageDecline ||
				t == sharedproto.TypeStageOutput || t == sharedproto.TypeStageOutputChunk || t == sharedproto.TypeStageError) {
				return ErrWrongMode
			}
			if m.mode == ModePipeline && (t == sharedproto.TypeGenAccept || t == sharedproto.TypeGenDecline ||
				t == sharedproto.TypeGenOutput || t == sharedproto.TypeGenError || t == sharedproto.TypeEmbedOutput) {
				return ErrWrongMode
			}
			return nil
		}
		return ErrWrongRole
	}
	if isDonorSend(t) {
		if m.mode == ModeWhole && (t == sharedproto.TypeStageAccept || t == sharedproto.TypeStageDecline ||
			t == sharedproto.TypeStageOutput || t == sharedproto.TypeStageOutputChunk || t == sharedproto.TypeStageError) {
			return ErrWrongMode
		}
		if m.mode == ModePipeline && (t == sharedproto.TypeGenAccept || t == sharedproto.TypeGenDecline ||
			t == sharedproto.TypeGenOutput || t == sharedproto.TypeGenError) {
			return ErrWrongMode
		}
		return nil
	}
	switch t {
	case sharedproto.TypeGenOffer, sharedproto.TypeGenInput, sharedproto.TypeGenInputChunk, sharedproto.TypeGenCancel,
		sharedproto.TypeEmbedOffer, sharedproto.TypeEmbedInput,
		sharedproto.TypeStageOffer, sharedproto.TypeStageInput, sharedproto.TypeStageInputChunk, sharedproto.TypeStageCancel,
		sharedproto.TypeQueueJoin, sharedproto.TypeQueueLeave:
		if m.mode == ModeWhole && (t == sharedproto.TypeStageOffer || t == sharedproto.TypeStageInput ||
			t == sharedproto.TypeStageInputChunk || t == sharedproto.TypeStageCancel) {
			return ErrWrongMode
		}
		if m.mode == ModePipeline && (t == sharedproto.TypeGenOffer || t == sharedproto.TypeGenInput ||
			t == sharedproto.TypeGenInputChunk || t == sharedproto.TypeGenCancel ||
			t == sharedproto.TypeEmbedOffer || t == sharedproto.TypeEmbedInput) {
			return ErrWrongMode
		}
		return nil
	}
	return ErrWrongRole
}

// Handle validates and applies one incoming/outgoing wire message.
func (m *Machine) Handle(msg *sharedproto.Message) error {
	if m == nil || msg == nil {
		return ErrNilMessage
	}
	if err := sharedproto.Validate(msg); err != nil {
		return err
	}
	if err := m.typeAllowed(msg.Type); err != nil {
		return err
	}
	if msg.Type == sharedproto.TypeReceipt {
		if m.phase != PhaseCompleted {
			return ErrInvalidState
		}
		if m.receiptMsgs >= 2 {
			return ErrAlreadyTerminal
		}
		m.receiptMsgs++
		return nil
	}
	if msg.Type == sharedproto.TypeChainClose && m.linked && m.phase == PhaseCompleted &&
		!m.closeCrossed && m.receiptMsgs == 0 {
		// The requester may end the filler of a chain just as the donor says
		// that it has closed.
		m.closeCrossed = true
		return nil
	}
	if m.terminal() {
		if m.phase == PhaseCancelled {
			return ErrCancelled
		}
		return ErrAlreadyTerminal
	}
	if err := m.checkLease(msg); err != nil {
		return err
	}
	if m.activeLease() || m.phase == PhaseOffered {
		if err := m.checkOfferMatch(msg); err != nil {
			return err
		}
	}
	switch msg.Type {
	case sharedproto.TypeQueueJoin:
		if m.phase != PhaseIdle {
			return ErrInvalidState
		}
		m.phase, m.man, m.req, m.stage = PhaseQueued, msg.Man, msg.Req, msg.Stage
		return nil
	case sharedproto.TypeQueuePos:
		if m.phase != PhaseQueued {
			return ErrInvalidState
		}
		if msg.Req != m.req {
			return ErrOfferMismatch
		}
		m.queuePos, m.queueETAMs = msg.Position, msg.ETAMs
		return nil
	case sharedproto.TypeQueueLeave:
		if m.phase != PhaseQueued {
			return ErrInvalidState
		}
		if msg.Req != m.req {
			return ErrOfferMismatch
		}
		m.phase, m.man, m.req, m.stage = PhaseIdle, "", "", ""
		m.queuePos, m.queueETAMs = 0, 0
		return nil
	case sharedproto.TypeGenOffer, sharedproto.TypeStageOffer, sharedproto.TypeEmbedOffer:
		if m.phase != PhaseIdle && m.phase != PhaseQueued {
			return ErrInvalidState
		}
		m.phase, m.man, m.req = PhaseOffered, msg.Man, msg.Req
		m.stage, m.chain, m.linked = msg.Stage, msg.Chain, false
		return nil
	case sharedproto.TypeGenAccept, sharedproto.TypeStageAccept:
		if m.phase != PhaseOffered {
			return ErrInvalidState
		}
		if msg.Type == sharedproto.TypeStageAccept && msg.Stage != m.stage {
			return ErrOfferMismatch
		}
		m.phase, m.lease = PhaseAccepted, msg.Lease
		m.leaseExpires, m.chainTTL = m.leaseDeadline(msg.ExpiresMs), msg.ExpiresMs
		m.nextInStep, m.nextOutStep, m.inChunk, m.outChunk = 0, 0, 0, 0
		m.inTensor, m.inTensorCount, m.outTensor, m.outTensorCount = 0, 0, 0, 0
		return nil
	case sharedproto.TypeGenDecline, sharedproto.TypeStageDecline:
		if m.phase != PhaseOffered {
			return ErrInvalidState
		}
		m.phase = PhaseDeclined
		return nil
	case sharedproto.TypeGenError, sharedproto.TypeStageError:
		if m.phase == PhaseOffered || m.activeLease() {
			m.phase = PhaseFailed
			m.lease = ""
			return nil
		}
		return ErrInvalidState
	case sharedproto.TypeChainLink:
		if m.phase != PhaseAccepted || m.chain == "" || m.linked {
			return ErrInvalidState
		}
		m.phase, m.leaseExpires = PhaseLinking, m.now().Add(ChainSetupTTL)
		return nil
	case sharedproto.TypeChainReady:
		if m.phase != PhaseLinking {
			return ErrInvalidState
		}
		// A chain lease covers a whole reply, so MaxLeaseTTL does not cap it;
		// the message codec bounds it at MaxDeadlineMs.
		m.phase, m.linked = PhaseAccepted, true
		m.leaseExpires = m.now().Add(time.Duration(m.chainTTL) * time.Millisecond)
		return nil
	case sharedproto.TypeChainClose:
		if !m.linked || !m.activeLease() {
			return ErrInvalidState
		}
		return nil
	case sharedproto.TypeChainClosed:
		if !m.linked || !m.activeLease() {
			return ErrInvalidState
		}
		m.phase, m.lease = PhaseCompleted, ""
		return nil
	case sharedproto.TypeGenInput:
		if m.phase != PhaseAccepted && m.phase != PhaseInput {
			return ErrInvalidState
		}
		m.phase = PhaseInput
		m.inputTokens += uint64(len(msg.Tokens))
		m.inChunk = 0
		return nil
	case sharedproto.TypeEmbedInput:
		if m.phase != PhaseAccepted && m.phase != PhaseInput {
			return ErrInvalidState
		}
		m.phase = PhaseInput
		m.inputTokens += uint64(len(msg.Tokens))
		return nil
	case sharedproto.TypeGenInputChunk:
		if m.phase != PhaseAccepted && m.phase != PhaseInput {
			return ErrInvalidState
		}
		if msg.ChunkIndex != m.inChunk {
			return ErrChunkGap
		}
		m.inChunk++
		if msg.Final {
			m.inChunk = 0
		}
		m.phase = PhaseInput
		m.inputTokens += uint64(len(msg.Tokens))
		return nil
	case sharedproto.TypeStageInput, sharedproto.TypeStageInputChunk:
		if (m.phase != PhaseAccepted && m.phase != PhaseInput) || (m.chain != "" && !m.linked) {
			return ErrInvalidState
		}
		if msg.Step != m.nextInStep {
			return ErrStepGap
		}
		idx, count := sharedproto.StageTensorPosition(msg)
		if m.inTensorCount != 0 && m.inTensorCount != count {
			return ErrInvalidState
		}
		if idx != m.inTensor {
			return ErrStepGap
		}
		if m.inTensorCount == 0 {
			m.inTensorCount = count
		}
		if msg.Type == sharedproto.TypeStageInputChunk {
			if msg.ChunkIndex != m.inChunk {
				return ErrChunkGap
			}
			m.inChunk++
			if msg.Final {
				m.inChunk = 0
				m.inTensor++
				if m.inTensor == count {
					m.nextInStep++
					m.inTensor, m.inTensorCount = 0, 0
				}
			}
		} else {
			if m.inChunk != 0 {
				return ErrChunkGap
			}
			m.inTensor++
			if m.inTensor == count {
				m.nextInStep++
				m.inTensor, m.inTensorCount = 0, 0
			}
		}
		m.phase = PhaseInput
		m.inputTokens++
		return nil
	case sharedproto.TypeGenOutput:
		if m.role == RoleRequester {
			if m.phase != PhaseInput && m.phase != PhaseStreaming {
				return ErrInvalidState
			}
			if msg.StepRange.From != m.nextOutStep {
				return ErrStepGap
			}
			m.nextOutStep = msg.StepRange.To
			m.outputTokens += msg.StepRange.To - msg.StepRange.From
			m.phase = PhaseStreaming
			if msg.Done {
				m.phase = PhaseCompleted
				m.lease = ""
			}
			return nil
		}
		if m.phase != PhaseInput && m.phase != PhaseStreaming {
			return ErrInvalidState
		}
		if msg.StepRange.From != m.nextOutStep {
			return ErrStepGap
		}
		m.nextOutStep = msg.StepRange.To
		m.outputTokens += msg.StepRange.To - msg.StepRange.From
		m.phase = PhaseStreaming
		if msg.Done {
			m.phase = PhaseCompleted
			m.lease = ""
		}
		return nil
	case sharedproto.TypeEmbedOutput:
		if m.phase != PhaseInput && m.phase != PhaseStreaming {
			return ErrInvalidState
		}
		m.phase = PhaseStreaming
		if msg.Done {
			m.outputTokens += msg.OutLen
			m.phase = PhaseCompleted
			m.lease = ""
		}
		return nil
	case sharedproto.TypeStageOutput, sharedproto.TypeStageOutputChunk:
		if m.phase != PhaseInput && m.phase != PhaseStreaming {
			return ErrInvalidState
		}
		if msg.Done && msg.Type == sharedproto.TypeStageOutputChunk && !msg.Final {
			return ErrInvalidState
		}
		if msg.Step != m.nextOutStep {
			return ErrStepGap
		}
		idx, count := sharedproto.StageTensorPosition(msg)
		if m.outTensorCount != 0 && m.outTensorCount != count {
			return ErrInvalidState
		}
		if idx != m.outTensor {
			return ErrStepGap
		}
		if msg.Done && idx != count-1 {
			return ErrInvalidState
		}
		if m.outTensorCount == 0 {
			m.outTensorCount = count
		}
		if msg.Type == sharedproto.TypeStageOutputChunk {
			if msg.ChunkIndex != m.outChunk {
				return ErrChunkGap
			}
			m.outChunk++
			if msg.Final {
				m.outChunk = 0
				m.outTensor++
				if m.outTensor == count {
					m.nextOutStep++
					m.outTensor, m.outTensorCount = 0, 0
				}
			}
		} else {
			if m.outChunk != 0 {
				return ErrChunkGap
			}
			m.outTensor++
			if m.outTensor == count {
				m.nextOutStep++
				m.outTensor, m.outTensorCount = 0, 0
			}
		}
		m.outputTokens++
		m.phase = PhaseStreaming
		if msg.Done {
			m.phase = PhaseCompleted
			m.lease = ""
		}
		return nil
	case sharedproto.TypeGenCancel, sharedproto.TypeStageCancel:
		if !m.activeLease() && m.phase != PhaseOffered {
			return ErrInvalidState
		}
		m.phase = PhaseCancelled
		m.lease = ""
		return nil
	}
	return ErrInvalidState
}

// SenderBatches is a small helper for output streaming: it splits tokens into
// bounded batches and returns fixed-cadence send times.
func SenderBatches(tokens []uint64, start time.Time, maxTokens int, cadence time.Duration) ([][]uint64, []time.Time, error) {
	batches, err := SplitTokenBatches(tokens, maxTokens)
	if err != nil {
		return nil, nil, err
	}
	if start.IsZero() {
		return nil, nil, ErrCadence
	}
	times, err := CadenceTimes(start, len(batches), cadence)
	if err != nil {
		return nil, nil, err
	}
	return batches, times, nil
}
