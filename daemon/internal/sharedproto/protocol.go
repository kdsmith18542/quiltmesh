// Package sharedproto implements the Phase 3 Shared-mode inference wire
// message schemas from 09-shared-inference-routing.md §5: deterministic CBOR
// framing ({v:0,t:<type>,...}), bounded control/data frames, strict field
// validation and content-free errors. It is a protocol primitive; the
// executor and transport are in the sharednode, sharednet and stagelink packages.
package sharedproto

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"regexp"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
)

const (
	Version = 0

	MaxControlFrameBytes = 64 << 10
	MaxDataFrameBytes    = 1 << 20
	// MaxStageTensorBytes bounds one complete stage tensor reassembled from
	// bounded chunk frames (single-frame stage tensors stay <= 1 MiB). The
	// hard cap is 256 MiB; outputs larger than 64 MiB can continue across
	// preempted attempts via resume_tensor/resume_offset offers.
	MaxStageTensorBytes = 256 << 20
	// MaxStageChunkBytes leaves room for CBOR headers and encrypted-frame
	// overhead inside the 1 MiB data-frame bucket.
	MaxStageChunkBytes = MaxDataFrameBytes - 8192
	// MaxStageChunks bounds the number of frames used to stream one tensor.
	MaxStageChunks = 4096
	// MaxStageTensors bounds named input/output tensors in one stage step.
	MaxStageTensors        = 64
	MaxTokensPerFrame      = 8192
	MaxReceiptMessageBytes = 32 << 10
	MaxDeadlineMs          = 10 * 60 * 1000
	MaxBudgetWindowMs      = 24 * 60 * 60 * 1000
	maxTensorDims          = 8
	maxTensorElements      = uint64(1) << 40
	maxTopKEntries         = 64
	maxDiscoveryItems      = 256
	maxDetailMetaEntries   = 8
)

type Type string

const (
	TypeGenOffer      Type = "gen_offer"
	TypeGenAccept     Type = "gen_accept"
	TypeGenDecline    Type = "gen_decline"
	TypeGenInput      Type = "gen_input"
	TypeGenInputChunk Type = "gen_input_chunk"
	TypeGenOutput     Type = "gen_output"
	TypeGenCancel     Type = "gen_cancel"
	TypeGenError      Type = "gen_error"
	// Embedding class (SPEC §10.4, 06 #44). One forward, no sampling.
	TypeEmbedOffer       Type = "embed_offer"
	TypeEmbedInput       Type = "embed_input"
	TypeEmbedOutput      Type = "embed_output"
	TypeStageOffer       Type = "stage_offer"
	TypeStageAccept      Type = "stage_accept"
	TypeStageDecline     Type = "stage_decline"
	TypeStageInput       Type = "stage_input"
	TypeStageInputChunk  Type = "stage_input_chunk"
	TypeStageOutput      Type = "stage_output"
	TypeStageOutputChunk Type = "stage_output_chunk"
	TypeStageCancel      Type = "stage_cancel"
	TypeStageError       Type = "stage_error"
	TypeQueueJoin        Type = "queue_join"
	TypeQueuePos         Type = "queue_pos"
	TypeQueueLeave       Type = "queue_leave"
	TypeHave             Type = "have"
	TypeStageHave        Type = "stage_have"
	TypeReceipt          Type = "receipt"
)

type ErrorCode string

const (
	ErrCodeBusy             ErrorCode = "busy"
	ErrCodeCap              ErrorCode = "cap"
	ErrCodeNotShared        ErrorCode = "not_shared"
	ErrCodeUnsupportedModel ErrorCode = "unsupported_model"
	ErrCodeUnsupportedOp    ErrorCode = "unsupported_op"
	ErrCodePrivacyMismatch  ErrorCode = "privacy_mismatch"
	ErrCodeMemoryExceeded   ErrorCode = "memory_exceeded"
	ErrCodeContextExceeded  ErrorCode = "context_exceeded"
	ErrCodeRateLimited      ErrorCode = "rate_limited"
	ErrCodeLeaseExpired     ErrorCode = "lease_expired"
	ErrCodeTimeout          ErrorCode = "timeout"
	ErrCodeCancelled        ErrorCode = "cancelled"
	ErrCodeBadTensor        ErrorCode = "bad_tensor"
	ErrCodeBadProof         ErrorCode = "bad_proof"
	ErrCodeRelayRequired    ErrorCode = "relay_required"
	ErrCodeLinkLost         ErrorCode = "link_lost"
	ErrCodeStageFailed      ErrorCode = "stage_failed"
)

var validErrorCodes = map[ErrorCode]bool{
	ErrCodeBusy: true, ErrCodeCap: true, ErrCodeNotShared: true,
	ErrCodeUnsupportedModel: true, ErrCodeUnsupportedOp: true,
	ErrCodePrivacyMismatch: true, ErrCodeMemoryExceeded: true,
	ErrCodeContextExceeded: true, ErrCodeRateLimited: true,
	ErrCodeLeaseExpired: true, ErrCodeTimeout: true, ErrCodeCancelled: true,
	ErrCodeBadTensor: true, ErrCodeBadProof: true, ErrCodeRelayRequired: true,
	ErrCodeLinkLost: true, ErrCodeStageFailed: true,
}

var validCancelReasons = map[string]bool{
	"user_cancel": true, "timeout": true, "foreground": true, "cap": true, "relay_lost": true,
}

var (
	manRE     = regexp.MustCompile(`^man:[0-9a-f]{64}$`)
	reqRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
	leaseRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
	stageRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	sessionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)
	refRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/#-]{0,127}$`)
	hashRE    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	capsRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)
	tensorRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,127}$`)
	tileRE    = regexp.MustCompile(`^tile:[0-9a-f]{64}$`)
)

var validTensorDTypes = map[string]uint64{
	"f32": 4, "f16": 2, "bf16": 2, "i8": 1, "u8": 1,
	"i16": 2, "u16": 2, "i32": 4, "u32": 4, "i64": 8, "u64": 8,
	"q8_0": 1, "q4_0": 1,
}

var validCompression = map[string]bool{"": true, "none": true, "zstd": true, "lz4": true}

var validDetailKeys = map[string]bool{
	"retry_after_ms": true, "queue_position": true, "window_ms": true,
	"max_burst_ms": true, "limit": true, "cap_ms": true,
}

var validTypes = map[Type]bool{
	TypeGenOffer: true, TypeGenAccept: true, TypeGenDecline: true,
	TypeGenInput: true, TypeGenInputChunk: true, TypeGenOutput: true,
	TypeGenCancel: true, TypeGenError: true,
	TypeEmbedOffer: true, TypeEmbedInput: true, TypeEmbedOutput: true,
	TypeStageOffer: true, TypeStageAccept: true, TypeStageDecline: true,
	TypeStageInput: true, TypeStageInputChunk: true, TypeStageOutput: true,
	TypeStageOutputChunk: true, TypeStageCancel: true, TypeStageError: true,
	TypeQueueJoin: true, TypeQueuePos: true, TypeQueueLeave: true,
	TypeHave: true, TypeStageHave: true, TypeReceipt: true,
	TypeChainLink: true, TypeChainReady: true, TypeChainClose: true, TypeChainClosed: true,
}

// Sampling carries fixed sampling parameters in integer milli/fixed units.
type Sampling struct {
	TemperatureMilli uint64 `json:"temperature_milli"`
	TopPMilli        uint64 `json:"top_p_milli"`
	TopK             uint64 `json:"top_k"`
	Seed             uint64 `json:"seed"`
}

// Budget is the donor's coarse schedule hint; no hardware fingerprint.
type Budget struct {
	WindowMs   uint64 `json:"window_ms"`
	MaxBurstMs uint64 `json:"max_burst_ms"`
}

// StepRange is the half-open output step range [From, To).
type StepRange struct {
	From uint64 `json:"from"`
	To   uint64 `json:"to"`
}

// TensorSpec describes fixed-shape tensor data in stage messages.
type TensorSpec struct {
	Name  string   `json:"name"`
	DType string   `json:"dtype"`
	Shape []uint64 `json:"shape"`
}

// TopKEntry carries optional sampled top-k logprob metadata for spot checks.
// Logprobs are fixed-point (scale 1e6, range -1..1 -> -1000000..1000000).
type TopKEntry struct {
	Step     uint64   `json:"step"`
	Tokens   []uint64 `json:"tokens"`
	Logprobs []int64  `json:"logprobs"`
}

// StageTensor pairs one concrete tensor specification with its raw data for
// multi-tensor stage execution and chunk reassembly.
type StageTensor struct {
	Tensor TensorSpec
	Data   []byte
}

// Message is the strict union of Phase 3 wire message fields. Only fields
// allowed for Type are encoded/decoded; unknown keys/fields are rejected.
type Message struct {
	// PadTo is local to the sender and never encoded: the minimum plaintext
	// size its encrypted frame is padded to, so frames of one kind can be
	// made one wire size whatever they carry. Zero means no floor.
	PadTo int

	Type Type
	Man  string
	Req  string

	Lease            string
	Stage            string
	Session          string
	RelayTicket      string
	TemplateHash     string
	GrammarDigest    string
	InputDigest      string
	InputSpecDigest  string
	OutputSpecDigest string
	CheckpointRef    string
	DonorCapsClass   string
	Reason           string
	Code             ErrorCode
	DetailMeta       map[string]uint64

	MaxTokens  uint64
	MaxContext uint64
	DeadlineMs uint64
	MaxSteps   uint64
	MaxBatch   uint64
	ContextLen uint64
	Batch      uint64
	ExpiresMs  uint64
	// ResumeTensor/ResumeOffset continue a previously interrupted stage output
	// at a tensor-index/byte-offset boundary without resending completed
	// bytes (optional stage_offer fields).
	ResumeTensor uint64
	ResumeOffset uint64

	Sampling     Sampling
	SamplingEcho Sampling
	Budget       Budget

	Tokens     []uint64
	StepRange  StepRange
	Step       uint64
	ChunkIndex uint64
	Final      bool
	Done       bool

	// TensorIndex/TensorCount identify one named tensor within a multi-tensor
	// stage step. Zero values mean the legacy single-tensor position (0/1).
	TensorIndex uint64
	TensorCount uint64

	ReceiptDigest string
	// OutLen is the real output token count, carried only on the done
	// gen_output frame. Frames are padded with token 0 to
	// sharedflow.PadOutputTokens(OutLen) so their count reveals only the
	// output bucket (SPEC §10.2).
	OutLen      uint64
	Tensor      TensorSpec
	Data        []byte
	SHA256      string
	Compression string
	Routing     []uint64
	TopK        []TopKEntry

	Position      uint64
	ETAMs         uint64
	PriorityProof []byte

	// Chain names a stage chain; the fields below it apply only to one.
	Chain                  string
	StageIndex, StageCount uint64 // stage_offer
	LayerStart, LayerEnd   uint64 // stage_offer, half open
	// ChainSplits is the first layer of every stage after the first, so each
	// donor can plan the same split (stage_offer).
	ChainSplits []uint64
	// Keep asks the donor to keep the prompt's state for the chat's next reply.
	// Only donors that announce WarmCaps know the field (stage_offer).
	Keep bool
	// ChatKey is the chat's key for prompt labels. Only the first donor, which
	// reads the prompt anyway, is given it (stage_offer).
	ChatKey      []byte
	LinkKeys     []ChainKey // stage_accept
	Links        []ChainEnd // chain_link
	OutputDigest string     // chain_closed, with InputDigest

	Stages []string
	Tiles  []string
	Caps   []string
}

// HashBytes returns the canonical sha256:<hex> digest form.
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func validSafeText(s string, max int) bool {
	if len(s) == 0 || len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func validSampling(s Sampling) bool {
	return s.TemperatureMilli <= 10000 && s.TopPMilli <= 1000 && s.TopK <= 10000
}

func validBudget(b Budget) bool {
	return b.WindowMs > 0 && b.WindowMs <= MaxBudgetWindowMs && b.MaxBurstMs <= b.WindowMs
}

func validStepRange(r StepRange) bool {
	return r.From < r.To && r.To-r.From <= MaxTokensPerFrame
}

func validSHA(s string) bool { return hashRE.MatchString(s) }

func validateTensorSpec(t TensorSpec, requireName bool) (uint64, error) {
	if requireName && !tensorRE.MatchString(t.Name) {
		return 0, errors.New("invalid tensor name")
	}
	esize, ok := validTensorDTypes[t.DType]
	if !ok {
		return 0, errors.New("unsupported tensor dtype")
	}
	if len(t.Shape) == 0 || len(t.Shape) > maxTensorDims {
		return 0, errors.New("invalid tensor rank")
	}
	elems := uint64(1)
	for _, d := range t.Shape {
		if d == 0 || d > math.MaxUint32 {
			return 0, errors.New("invalid tensor dimension")
		}
		if elems > maxTensorElements/d {
			return 0, errors.New("tensor size overflow")
		}
		elems *= d
	}
	if elems > maxTensorElements/esize {
		return 0, errors.New("tensor size exceeds limit")
	}
	return elems * esize, nil
}

// ValidateTensorSpec validates a tensor name/dtype/shape and returns its byte
// size.
func ValidateTensorSpec(spec TensorSpec) (uint64, error) {
	return validateTensorSpec(spec, true)
}

// ValidateTensorData checks uncompressed tensor data length against spec and
// the single data-frame bound.
func ValidateTensorData(spec TensorSpec, data []byte) error {
	return validTensorDataBound(data, "", spec, MaxDataFrameBytes)
}

// ValidateStageTensorData checks a complete uncompressed stage tensor after
// chunk reassembly, up to MaxStageTensorBytes.
func ValidateStageTensorData(spec TensorSpec, data []byte) error {
	return validTensorDataBound(data, "", spec, MaxStageTensorBytes)
}

// StageTensorPosition returns the normalized (index,count) position for a
// stage data message, treating absent legacy fields as (0,1).
func StageTensorPosition(m *Message) (uint64, uint64) {
	if m == nil {
		return 0, 1
	}
	count := m.TensorCount
	if count == 0 {
		count = 1
	}
	return m.TensorIndex, count
}

func validStageTensorPosition(m *Message) error {
	if m.TensorCount > MaxStageTensors {
		return errors.New("invalid stage tensor count")
	}
	idx, count := StageTensorPosition(m)
	if count == 0 || count > MaxStageTensors || idx >= count {
		return errors.New("invalid stage tensor index")
	}
	return nil
}

func validTensorData(data []byte, compression string, spec TensorSpec) error {
	return validTensorDataBound(data, compression, spec, MaxDataFrameBytes)
}

func validTensorDataBound(data []byte, compression string, spec TensorSpec, maxBytes uint64) error {
	if !validCompression[compression] {
		return errors.New("unsupported compression")
	}
	if len(data) == 0 || uint64(len(data)) > maxBytes {
		return errors.New("invalid tensor data length")
	}
	expected, err := validateTensorSpec(spec, true)
	if err != nil {
		return err
	}
	if compression == "" || compression == "none" {
		if uint64(len(data)) != expected {
			return errors.New("tensor data length mismatch")
		}
	} else if uint64(len(data)) > expected {
		// Compressed payloads must stay bounded by the declared uncompressed
		// tensor size; senders fall back to raw frames if compression grows.
		return errors.New("compressed tensor data exceeds declared size")
	}
	return nil
}

func validateTopK(entries []TopKEntry, maxStep uint64) error {
	if len(entries) > maxTopKEntries {
		return errors.New("too many top-k entries")
	}
	for _, e := range entries {
		if e.Step >= maxStep {
			return errors.New("top-k step out of range")
		}
		if len(e.Tokens) == 0 || len(e.Tokens) != len(e.Logprobs) || len(e.Tokens) > 64 {
			return errors.New("invalid top-k entry")
		}
		for _, lp := range e.Logprobs {
			if lp < -1000000 || lp > 1000000 {
				return errors.New("top-k logprob out of range")
			}
		}
	}
	return nil
}

func validateTokens(tokens []uint64) error {
	if len(tokens) == 0 || len(tokens) > MaxTokensPerFrame {
		return errors.New("invalid token count")
	}
	for _, t := range tokens {
		if t > math.MaxUint32 {
			return errors.New("token id out of range")
		}
	}
	return nil
}

func validateDetailMeta(meta map[string]uint64) error {
	if len(meta) > maxDetailMetaEntries {
		return errors.New("detail_meta too large")
	}
	for k, v := range meta {
		if !validDetailKeys[k] || v > (uint64(1)<<40) {
			return errors.New("invalid detail_meta field")
		}
	}
	return nil
}

func validateCaps(caps []string) error {
	if len(caps) > 32 {
		return errors.New("too many capability classes")
	}
	for _, c := range caps {
		if !capsRE.MatchString(c) {
			return errors.New("invalid capability class")
		}
	}
	return nil
}

// Validate checks structural and privacy bounds for a message.
func Validate(m *Message) error {
	if m == nil {
		return errors.New("nil message")
	}
	if !validTypes[m.Type] {
		return errors.New("unknown message type")
	}
	switch m.Type {
	case TypeGenOffer:
		if !manRE.MatchString(m.Man) || !reqRE.MatchString(m.Req) || !sessionRE.MatchString(m.Session) ||
			!validSafeText(m.RelayTicket, 1024) || m.MaxTokens == 0 || m.MaxTokens > MaxTokensPerFrame ||
			m.MaxContext == 0 || m.MaxContext > (1<<24) || m.DeadlineMs == 0 || m.DeadlineMs > MaxDeadlineMs ||
			!validSampling(m.Sampling) {
			return errors.New("invalid gen_offer fields")
		}
		if m.InputDigest != "" && !validSHA(m.InputDigest) {
			return errors.New("invalid gen_offer input_digest")
		}
	case TypeGenAccept:
		if !leaseRE.MatchString(m.Lease) || m.MaxTokens == 0 || m.MaxTokens > MaxTokensPerFrame ||
			m.ContextLen == 0 || m.ContextLen > (1<<24) || !validBudget(m.Budget) ||
			!capsRE.MatchString(m.DonorCapsClass) || m.ExpiresMs == 0 || m.ExpiresMs > MaxDeadlineMs ||
			!validSampling(m.SamplingEcho) {
			return errors.New("invalid gen_accept fields")
		}
	case TypeGenDecline, TypeStageDecline:
		if !validErrorCodes[ErrorCode(m.Reason)] {
			return errors.New("invalid decline reason code")
		}
	case TypeGenInput:
		if !leaseRE.MatchString(m.Lease) || !validSHA(m.TemplateHash) || validateTokens(m.Tokens) != nil {
			return errors.New("invalid gen_input fields")
		}
		if m.GrammarDigest != "" && !validSHA(m.GrammarDigest) {
			return errors.New("invalid gen_input grammar_digest")
		}
	case TypeGenInputChunk:
		if !leaseRE.MatchString(m.Lease) || !validSHA(m.TemplateHash) || validateTokens(m.Tokens) != nil ||
			m.ChunkIndex > (1<<20) {
			return errors.New("invalid gen_input_chunk fields")
		}
		if m.GrammarDigest != "" && !validSHA(m.GrammarDigest) {
			return errors.New("invalid gen_input_chunk grammar_digest")
		}
	case TypeGenOutput:
		// A gen_output frame carries a fixed number of token slots. The real
		// tokens are the first to-from slots; the rest are filler and must be
		// 0. An empty step range (from == to) is an all-filler frame.
		if !leaseRE.MatchString(m.Lease) || m.StepRange.From > m.StepRange.To ||
			m.StepRange.To-m.StepRange.From > MaxTokensPerFrame ||
			uint64(len(m.Tokens)) < m.StepRange.To-m.StepRange.From || len(m.Tokens) > MaxTokensPerFrame {
			return errors.New("invalid gen_output fields")
		}
		real := m.StepRange.To - m.StepRange.From
		for i, t := range m.Tokens {
			if t > math.MaxUint32 {
				return errors.New("token id out of range")
			}
			if uint64(i) >= real && t != 0 {
				return errors.New("non-zero gen_output filler slot")
			}
		}
		if err := validateTopK(m.TopK, m.StepRange.To); err != nil {
			return err
		}
		if m.Done && m.ReceiptDigest != "" && !validSHA(m.ReceiptDigest) {
			return errors.New("invalid gen_output receipt_digest")
		}
		if m.Done != (m.OutLen != 0) || m.OutLen > m.StepRange.To {
			return errors.New("invalid gen_output out_len")
		}
		if m.ReceiptDigest != "" && !validSHA(m.ReceiptDigest) {
			return errors.New("invalid gen_output receipt_digest")
		}
	case TypeGenCancel, TypeStageCancel:
		if !leaseRE.MatchString(m.Lease) || !validCancelReasons[m.Reason] {
			return errors.New("invalid cancel fields")
		}
	case TypeGenError, TypeStageError:
		if m.Lease != "" && !leaseRE.MatchString(m.Lease) {
			return errors.New("invalid error lease")
		}
		if !validErrorCodes[m.Code] {
			return errors.New("invalid error code")
		}
		if err := validateDetailMeta(m.DetailMeta); err != nil {
			return err
		}
	case TypeEmbedOffer:
		// Embedding offers are a single forward: no sampling, no token
		// stream, no top-k (SPEC §10.4 / 06 #44).
		if !manRE.MatchString(m.Man) || !reqRE.MatchString(m.Req) || !sessionRE.MatchString(m.Session) ||
			!validSafeText(m.RelayTicket, 1024) || m.MaxContext == 0 || m.MaxContext > (1<<24) ||
			m.DeadlineMs == 0 || m.DeadlineMs > MaxDeadlineMs {
			return errors.New("invalid embed_offer fields")
		}
		if m.Sampling != (Sampling{}) || m.SamplingEcho != (Sampling{}) {
			return errors.New("embed_offer must not carry sampling")
		}
		if m.MaxTokens != 0 || m.StepRange != (StepRange{}) || len(m.Tokens) != 0 || len(m.TopK) != 0 {
			return errors.New("embed_offer must not carry token stream fields")
		}
		if m.InputDigest != "" && !validSHA(m.InputDigest) {
			return errors.New("invalid embed_offer input_digest")
		}
	case TypeEmbedInput:
		if !leaseRE.MatchString(m.Lease) || !validSHA(m.TemplateHash) || validateTokens(m.Tokens) != nil {
			return errors.New("invalid embed_input fields")
		}
		if m.Sampling != (Sampling{}) {
			return errors.New("embed_input must not carry sampling")
		}
	case TypeEmbedOutput:
		if !leaseRE.MatchString(m.Lease) {
			return errors.New("invalid embed_output lease")
		}
		if m.Sampling != (Sampling{}) || len(m.Tokens) != 0 || m.StepRange != (StepRange{}) {
			return errors.New("embed_output must not carry token stream fields")
		}
		// out_len is the vector dimension on the done frame; the vector
		// itself rides in the sealed tensor payload (stage-style).
		if m.Done && m.OutLen == 0 {
			return errors.New("embed_output done requires out_len")
		}
		if m.Done && m.ReceiptDigest != "" && !validSHA(m.ReceiptDigest) {
			return errors.New("invalid embed_output receipt_digest")
		}
		if m.Data != nil || m.SHA256 != "" {
			if m.Data == nil || m.SHA256 == "" || !validSHA(m.SHA256) || m.SHA256 != HashBytes(m.Data) {
				return errors.New("invalid embed_output tensor payload")
			}
			if _, err := ValidateTensorSpec(m.Tensor); err != nil {
				return err
			}
			if err := ValidateTensorData(m.Tensor, m.Data); err != nil {
				return err
			}
		}
	case TypeStageOffer:
		if !manRE.MatchString(m.Man) || !stageRE.MatchString(m.Stage) || !reqRE.MatchString(m.Req) ||
			m.MaxSteps == 0 || m.MaxSteps > (1<<40) || m.DeadlineMs == 0 || m.DeadlineMs > MaxDeadlineMs ||
			!validSHA(m.InputSpecDigest) || !validSHA(m.OutputSpecDigest) ||
			m.ContextLen == 0 || m.ContextLen > (1<<24) || m.Batch == 0 || m.Batch > 4096 ||
			!sessionRE.MatchString(m.Session) || !validSafeText(m.RelayTicket, 1024) {
			return errors.New("invalid stage_offer fields")
		}
		if m.CheckpointRef != "" && (!refRE.MatchString(m.CheckpointRef) || strings.Contains(m.CheckpointRef, "..")) {
			return errors.New("invalid stage_offer checkpoint_ref")
		}
		if !validCompression[m.Compression] {
			return errors.New("invalid stage_offer compression")
		}
		if m.ResumeTensor >= MaxStageTensors || m.ResumeOffset > MaxStageTensorBytes ||
			(m.ResumeOffset > 0 && m.ResumeOffset%MaxStageChunkBytes != 0) {
			return errors.New("invalid stage_offer resume boundary")
		}
		return validateChainOffer(m)
	case TypeStageAccept:
		if !leaseRE.MatchString(m.Lease) || !stageRE.MatchString(m.Stage) || m.MaxBatch == 0 || m.MaxBatch > 4096 ||
			m.DeadlineMs == 0 || m.DeadlineMs > MaxDeadlineMs || !validBudget(m.Budget) ||
			m.ExpiresMs == 0 || m.ExpiresMs > MaxDeadlineMs {
			return errors.New("invalid stage_accept fields")
		}
		if err := validateLinkKeys(m.LinkKeys); err != nil {
			return err
		}
		if _, err := validateTensorSpec(m.Tensor, false); err != nil {
			return err
		}
	case TypeStageInput, TypeStageInputChunk, TypeStageOutput, TypeStageOutputChunk:
		if !leaseRE.MatchString(m.Lease) || m.Step > (1<<40) {
			return errors.New("invalid stage data message fields")
		}
		if err := validStageTensorPosition(m); err != nil {
			return err
		}
		if !validCompression[m.Compression] {
			return errors.New("unsupported compression")
		}
		isChunk := m.Type == TypeStageInputChunk || m.Type == TypeStageOutputChunk
		if isChunk {
			if m.ChunkIndex > (1 << 20) {
				return errors.New("invalid chunk_index")
			}
			expected, err := validateTensorSpec(m.Tensor, true)
			if err != nil {
				return err
			}
			if expected == 0 || expected > MaxStageTensorBytes {
				return errors.New("stage tensor exceeds chunked limit")
			}
			if len(m.Data) == 0 || len(m.Data) > MaxStageChunkBytes || uint64(len(m.Data)) > expected {
				return errors.New("invalid stage chunk data length")
			}
		} else if err := validTensorData(m.Data, m.Compression, m.Tensor); err != nil {
			return err
		}
		if !validSHA(m.SHA256) || m.SHA256 != HashBytes(m.Data) {
			return errors.New("stage data hash mismatch")
		}
		if len(m.Routing) > MaxTokensPerFrame {
			return errors.New("too many routing entries")
		}
		if len(m.TopK) > 0 {
			if err := validateTopK(m.TopK, m.Step+1); err != nil {
				return err
			}
		}
	case TypeChainLink, TypeChainReady, TypeChainClose, TypeChainClosed:
		return validateChain(m)
	case TypeReceipt:
		if len(m.Data) == 0 || len(m.Data) > MaxReceiptMessageBytes {
			return errors.New("invalid receipt message payload")
		}
	case TypeQueueJoin:
		if !manRE.MatchString(m.Man) || !reqRE.MatchString(m.Req) || !sessionRE.MatchString(m.Session) ||
			m.DeadlineMs == 0 || m.DeadlineMs > MaxDeadlineMs || m.MaxTokens == 0 || m.MaxTokens > MaxTokensPerFrame {
			return errors.New("invalid queue_join fields")
		}
		if m.Stage != "" && !stageRE.MatchString(m.Stage) {
			return errors.New("invalid queue_join stage")
		}
		if len(m.PriorityProof) > 512 {
			return errors.New("queue_join priority proof too large")
		}
	case TypeQueuePos:
		if !reqRE.MatchString(m.Req) || m.ExpiresMs == 0 || m.ExpiresMs > MaxDeadlineMs || m.Position > (1<<32) {
			return errors.New("invalid queue_pos fields")
		}
	case TypeQueueLeave:
		if !reqRE.MatchString(m.Req) {
			return errors.New("invalid queue_leave fields")
		}
	case TypeHave:
		if !manRE.MatchString(m.Man) || len(m.Tiles) == 0 || len(m.Tiles) > maxDiscoveryItems ||
			!validSafeText(m.RelayTicket, 1024) {
			return errors.New("invalid have fields")
		}
		for _, t := range m.Tiles {
			if !tileRE.MatchString(t) {
				return errors.New("invalid tile id")
			}
		}
		if err := validateCaps(m.Caps); err != nil {
			return err
		}
	case TypeStageHave:
		if !manRE.MatchString(m.Man) || len(m.Stages) == 0 || len(m.Stages) > maxDiscoveryItems ||
			!validSafeText(m.RelayTicket, 1024) {
			return errors.New("invalid stage_have fields")
		}
		for _, s := range m.Stages {
			if !stageRE.MatchString(s) {
				return errors.New("invalid stage id")
			}
		}
		if err := validateCaps(m.Caps); err != nil {
			return err
		}
	}
	return nil
}

func samplingMap(s Sampling) map[string]any {
	return map[string]any{
		"temperature_milli": s.TemperatureMilli, "top_p_milli": s.TopPMilli,
		"top_k": s.TopK, "seed": s.Seed,
	}
}

func budgetMap(b Budget) map[string]any {
	return map[string]any{"window_ms": b.WindowMs, "max_burst_ms": b.MaxBurstMs}
}

func stepRangeArray(r StepRange) []any { return []any{r.From, r.To} }

func tensorMap(t TensorSpec) map[string]any {
	shape := make([]any, len(t.Shape))
	for i, d := range t.Shape {
		shape[i] = d
	}
	return map[string]any{"name": t.Name, "dtype": t.DType, "shape": shape}
}

func topKArray(entries []TopKEntry) []any {
	out := make([]any, len(entries))
	for i, e := range entries {
		toks := make([]any, len(e.Tokens))
		for j, t := range e.Tokens {
			toks[j] = t
		}
		lps := make([]any, len(e.Logprobs))
		for j, lp := range e.Logprobs {
			lps[j] = lp
		}
		out[i] = map[string]any{"step": e.Step, "tokens": toks, "logprobs": lps}
	}
	return out
}

func stringArray(items []string) []any {
	out := make([]any, len(items))
	for i, s := range items {
		out[i] = s
	}
	return out
}

func tokenArray(tokens []uint64) []any {
	out := make([]any, len(tokens))
	for i, t := range tokens {
		out[i] = t
	}
	return out
}

func uintArray(items []uint64) []any {
	out := make([]any, len(items))
	for i, v := range items {
		out[i] = v
	}
	return out
}

func detailMap(meta map[string]uint64) map[string]any {
	out := make(map[string]any, len(meta))
	for k, v := range meta {
		out[k] = v
	}
	return out
}

func (m *Message) toMap() map[string]any {
	out := map[string]any{"v": uint64(Version), "t": string(m.Type)}
	setStr := func(k, v string) {
		if v != "" {
			out[k] = v
		}
	}
	switch m.Type {
	case TypeGenOffer:
		out["man"], out["req"] = m.Man, m.Req
		out["max_tokens"], out["max_context"], out["deadline"] = m.MaxTokens, m.MaxContext, m.DeadlineMs
		out["sampling"] = samplingMap(m.Sampling)
		out["session"], out["relay_ticket"] = m.Session, m.RelayTicket
		setStr("input_digest", m.InputDigest)
	case TypeGenAccept:
		out["lease"], out["max_tokens"], out["context_limit"] = m.Lease, m.MaxTokens, m.ContextLen
		out["budget"] = budgetMap(m.Budget)
		out["donor_caps_class"] = m.DonorCapsClass
		out["expires_ms"] = m.ExpiresMs
		out["sampling_echo"] = samplingMap(m.SamplingEcho)
	case TypeGenDecline, TypeStageDecline:
		out["reason"] = m.Reason
	case TypeGenInput:
		out["lease"], out["tokens"] = m.Lease, tokenArray(m.Tokens)
		out["template_hash"] = m.TemplateHash
		setStr("grammar_digest", m.GrammarDigest)
		out["sampling_seed"] = m.Sampling.Seed
	case TypeGenInputChunk:
		out["lease"], out["tokens"] = m.Lease, tokenArray(m.Tokens)
		out["template_hash"] = m.TemplateHash
		setStr("grammar_digest", m.GrammarDigest)
		out["sampling_seed"] = m.Sampling.Seed
		out["chunk_index"], out["final"] = m.ChunkIndex, m.Final
	case TypeGenOutput:
		out["lease"], out["step_range"] = m.Lease, stepRangeArray(m.StepRange)
		out["tokens"], out["done"] = tokenArray(m.Tokens), m.Done
		if m.Done {
			out["out_len"] = m.OutLen
		}
		if len(m.TopK) > 0 {
			out["topk"] = topKArray(m.TopK)
		}
		setStr("receipt_digest", m.ReceiptDigest)
	case TypeGenCancel, TypeStageCancel:
		out["lease"], out["reason"] = m.Lease, m.Reason
	case TypeGenError, TypeStageError:
		setStr("lease", m.Lease)
		out["code"] = string(m.Code)
		if len(m.DetailMeta) > 0 {
			out["detail_meta"] = detailMap(m.DetailMeta)
		}
	case TypeEmbedOffer:
		out["man"], out["req"] = m.Man, m.Req
		out["max_context"], out["deadline"] = m.MaxContext, m.DeadlineMs
		out["session"], out["relay_ticket"] = m.Session, m.RelayTicket
		setStr("input_digest", m.InputDigest)
	case TypeEmbedInput:
		out["lease"], out["tokens"] = m.Lease, tokenArray(m.Tokens)
		out["template_hash"] = m.TemplateHash
	case TypeEmbedOutput:
		out["lease"], out["done"] = m.Lease, m.Done
		if m.Done {
			out["out_len"] = m.OutLen
		}
		setStr("receipt_digest", m.ReceiptDigest)
		if len(m.Data) > 0 {
			out["tensor_spec"] = tensorMap(m.Tensor)
			out["data"] = m.Data
			out["sha256"] = m.SHA256
		}
	case TypeStageOffer:
		out["man"], out["stage"], out["req"] = m.Man, m.Stage, m.Req
		out["max_steps"], out["deadline"] = m.MaxSteps, m.DeadlineMs
		out["input_spec_digest"], out["output_spec_digest"] = m.InputSpecDigest, m.OutputSpecDigest
		out["context_len"], out["batch"] = m.ContextLen, m.Batch
		out["session"], out["relay_ticket"] = m.Session, m.RelayTicket
		setStr("checkpoint_ref", m.CheckpointRef)
		if m.ResumeTensor > 0 {
			out["resume_tensor"] = m.ResumeTensor
		}
		if m.ResumeOffset > 0 {
			out["resume_offset"] = m.ResumeOffset
		}
		if m.Compression != "" {
			out["compression"] = m.Compression
		}
		if m.Chain != "" {
			out["chain"], out["stage_index"], out["stage_count"] = m.Chain, m.StageIndex, m.StageCount
			out["layer_start"], out["layer_end"] = m.LayerStart, m.LayerEnd
			out["sampling"] = samplingMap(m.Sampling)
			out["splits"] = uintArray(m.ChainSplits)
			if m.Keep {
				out["keep"] = true
			}
			if len(m.ChatKey) > 0 {
				out["chat_key"] = m.ChatKey
			}
		}
	case TypeChainLink, TypeChainReady, TypeChainClose, TypeChainClosed:
		out["lease"], out["chain"] = m.Lease, m.Chain
		if m.Type == TypeChainLink {
			out["links"] = linkArray(m.Links)
		}
		if m.Type == TypeChainClosed {
			out["in_digest"], out["out_digest"] = m.InputDigest, m.OutputDigest
		}
	case TypeStageAccept:
		out["lease"], out["stage"], out["max_batch"] = m.Lease, m.Stage, m.MaxBatch
		out["deadline"], out["budget"] = m.DeadlineMs, budgetMap(m.Budget)
		out["tensor_spec_echo"] = tensorMap(m.Tensor)
		out["expires_ms"] = m.ExpiresMs
		if len(m.LinkKeys) > 0 {
			out["link_keys"] = linkKeyArray(m.LinkKeys)
		}
	case TypeStageInput, TypeStageInputChunk, TypeStageOutput, TypeStageOutputChunk:
		out["lease"], out["step"] = m.Lease, m.Step
		out["tensor_spec"] = tensorMap(m.Tensor)
		out["data"] = m.Data
		out["sha256"] = m.SHA256
		if m.Compression != "" {
			out["compression"] = m.Compression
		}
		if m.Type == TypeStageInputChunk || m.Type == TypeStageOutputChunk {
			out["chunk_index"], out["final"] = m.ChunkIndex, m.Final
		}
		if m.TensorCount > 1 || m.TensorIndex > 0 {
			out["tensor_count"], out["tensor_index"] = m.TensorCount, m.TensorIndex
		}
		if len(m.Routing) > 0 {
			out["routing"] = uintArray(m.Routing)
		}
		if len(m.TopK) > 0 {
			out["topk"] = topKArray(m.TopK)
		}
		if m.Type == TypeStageOutput || m.Type == TypeStageOutputChunk {
			out["done"] = m.Done
		}
	case TypeReceipt:
		out["data"] = m.Data
	case TypeQueueJoin:
		out["man"], out["req"] = m.Man, m.Req
		setStr("stage", m.Stage)
		out["deadline"], out["max_tokens"], out["session"] = m.DeadlineMs, m.MaxTokens, m.Session
		if len(m.PriorityProof) > 0 {
			out["priority_proof"] = m.PriorityProof
		}
	case TypeQueuePos:
		out["req"], out["position"], out["eta_ms"], out["expires_ms"] = m.Req, m.Position, m.ETAMs, m.ExpiresMs
	case TypeQueueLeave:
		out["req"] = m.Req
	case TypeHave:
		out["man"], out["tiles"] = m.Man, stringArray(m.Tiles)
		if len(m.Caps) > 0 {
			out["caps"] = stringArray(m.Caps)
		}
		out["relay_ticket"] = m.RelayTicket
	case TypeStageHave:
		out["man"], out["stages"] = m.Man, stringArray(m.Stages)
		if len(m.Caps) > 0 {
			out["caps"] = stringArray(m.Caps)
		}
		out["relay_ticket"] = m.RelayTicket
	}
	return out
}

func isDataMessage(t Type) bool {
	switch t {
	case TypeGenInput, TypeGenInputChunk, TypeGenOutput, TypeStageInput,
		TypeStageInputChunk, TypeStageOutput, TypeStageOutputChunk:
		return true
	}
	return false
}

// IsDataMessage reports whether t uses the larger data-frame cap (1 MiB)
// rather than the 64 KiB control-frame cap.
func IsDataMessage(t Type) bool { return isDataMessage(t) }

// Encode validates and encodes one canonical deterministic CBOR frame.
func Encode(m *Message) ([]byte, error) {
	if err := Validate(m); err != nil {
		return nil, err
	}
	raw, err := cbor.Encode(m.toMap())
	if err != nil {
		return nil, errors.New("message encode failed")
	}
	limit := MaxControlFrameBytes
	if isDataMessage(m.Type) {
		limit = MaxDataFrameBytes
	}
	if len(raw) > limit {
		return nil, errors.New("message exceeds frame limit")
	}
	return raw, nil
}

func getText(m map[string]any, key string, optional bool) (string, error) {
	v, ok := m[key]
	if !ok {
		if optional {
			return "", nil
		}
		return "", errors.New("missing " + key)
	}
	s, ok := v.(string)
	if !ok {
		return "", errors.New("invalid " + key)
	}
	return s, nil
}

func getUint(m map[string]any, key string, optional bool) (uint64, error) {
	v, ok := m[key]
	if !ok {
		if optional {
			return 0, nil
		}
		return 0, errors.New("missing " + key)
	}
	n, ok := v.(uint64)
	if !ok {
		return 0, errors.New("invalid " + key)
	}
	return n, nil
}

func getBool(m map[string]any, key string, optional bool) (bool, error) {
	v, ok := m[key]
	if !ok {
		if optional {
			return false, nil
		}
		return false, errors.New("missing " + key)
	}
	b, ok := v.(bool)
	if !ok {
		return false, errors.New("invalid " + key)
	}
	return b, nil
}

func getBytes(m map[string]any, key string, optional bool) ([]byte, error) {
	v, ok := m[key]
	if !ok {
		if optional {
			return nil, nil
		}
		return nil, errors.New("missing " + key)
	}
	b, ok := v.([]byte)
	if !ok {
		return nil, errors.New("invalid " + key)
	}
	return append([]byte(nil), b...), nil
}

func getUintArray(v any, optional bool) ([]uint64, error) {
	if v == nil {
		if optional {
			return nil, nil
		}
		return nil, errors.New("missing array")
	}
	arr, ok := v.([]any)
	if !ok || len(arr) > MaxTokensPerFrame {
		return nil, errors.New("invalid array")
	}
	out := make([]uint64, len(arr))
	for i, item := range arr {
		n, ok := item.(uint64)
		if !ok {
			return nil, errors.New("invalid array item")
		}
		out[i] = n
	}
	return out, nil
}

func getStringArray(m map[string]any, key string, optional bool) ([]string, error) {
	v, ok := m[key]
	if !ok {
		if optional {
			return nil, nil
		}
		return nil, errors.New("missing " + key)
	}
	arr, ok := v.([]any)
	if !ok || len(arr) > maxDiscoveryItems {
		return nil, errors.New("invalid " + key)
	}
	out := make([]string, len(arr))
	for i, item := range arr {
		s, ok := item.(string)
		if !ok {
			return nil, errors.New("invalid " + key)
		}
		out[i] = s
	}
	return out, nil
}

func checkKeys(m map[string]any, allowed ...string) error {
	set := map[string]bool{"v": true, "t": true}
	for _, k := range allowed {
		set[k] = true
	}
	for k := range m {
		if !set[k] {
			return errors.New("unknown field")
		}
	}
	return nil
}

func decodeSampling(v any, key string) (Sampling, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return Sampling{}, errors.New("invalid " + key)
	}
	if err := checkKeysMap(m, "temperature_milli", "top_p_milli", "top_k", "seed"); err != nil {
		return Sampling{}, errors.New("invalid " + key)
	}
	t, err := getUint(m, "temperature_milli", false)
	if err != nil {
		return Sampling{}, errors.New("invalid " + key)
	}
	p, err := getUint(m, "top_p_milli", false)
	if err != nil {
		return Sampling{}, errors.New("invalid " + key)
	}
	k, err := getUint(m, "top_k", false)
	if err != nil {
		return Sampling{}, errors.New("invalid " + key)
	}
	seed, err := getUint(m, "seed", false)
	if err != nil {
		return Sampling{}, errors.New("invalid " + key)
	}
	return Sampling{TemperatureMilli: t, TopPMilli: p, TopK: k, Seed: seed}, nil
}

func checkKeysMap(m map[string]any, keys ...string) error {
	set := make(map[string]bool, len(keys))
	for _, k := range keys {
		set[k] = true
	}
	for k := range m {
		if !set[k] {
			return errors.New("unknown nested field")
		}
	}
	return nil
}

func decodeBudget(v any) (Budget, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return Budget{}, errors.New("invalid budget")
	}
	if err := checkKeysMap(m, "window_ms", "max_burst_ms"); err != nil {
		return Budget{}, errors.New("invalid budget")
	}
	w, err := getUint(m, "window_ms", false)
	if err != nil {
		return Budget{}, errors.New("invalid budget")
	}
	b, err := getUint(m, "max_burst_ms", false)
	if err != nil {
		return Budget{}, errors.New("invalid budget")
	}
	return Budget{WindowMs: w, MaxBurstMs: b}, nil
}

func decodeStepRange(v any) (StepRange, error) {
	arr, ok := v.([]any)
	if !ok || len(arr) != 2 {
		return StepRange{}, errors.New("invalid step_range")
	}
	from, ok1 := arr[0].(uint64)
	to, ok2 := arr[1].(uint64)
	if !ok1 || !ok2 {
		return StepRange{}, errors.New("invalid step_range")
	}
	return StepRange{From: from, To: to}, nil
}

func decodeTensor(v any) (TensorSpec, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return TensorSpec{}, errors.New("invalid tensor_spec")
	}
	if err := checkKeysMap(m, "name", "dtype", "shape"); err != nil {
		return TensorSpec{}, errors.New("invalid tensor_spec")
	}
	name, err := getText(m, "name", false)
	if err != nil {
		return TensorSpec{}, errors.New("invalid tensor_spec")
	}
	dtype, err := getText(m, "dtype", false)
	if err != nil {
		return TensorSpec{}, errors.New("invalid tensor_spec")
	}
	shape, err := getUintArray(m["shape"], false)
	if err != nil {
		return TensorSpec{}, errors.New("invalid tensor_spec")
	}
	return TensorSpec{Name: name, DType: dtype, Shape: shape}, nil
}

func decodeTopK(v any) ([]TopKEntry, error) {
	arr, ok := v.([]any)
	if !ok || len(arr) > maxTopKEntries {
		return nil, errors.New("invalid topk")
	}
	out := make([]TopKEntry, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("invalid topk")
		}
		if err := checkKeysMap(m, "step", "tokens", "logprobs"); err != nil {
			return nil, errors.New("invalid topk")
		}
		step, err := getUint(m, "step", false)
		if err != nil {
			return nil, errors.New("invalid topk")
		}
		tokens, err := getUintArray(m["tokens"], false)
		if err != nil {
			return nil, errors.New("invalid topk")
		}
		lpArr, ok := m["logprobs"].([]any)
		if !ok || len(lpArr) > 64 {
			return nil, errors.New("invalid topk")
		}
		lps := make([]int64, len(lpArr))
		for i, x := range lpArr {
			switch n := x.(type) {
			case int64:
				lps[i] = n
			case uint64:
				if n > math.MaxInt64 {
					return nil, errors.New("invalid topk")
				}
				lps[i] = int64(n)
			default:
				return nil, errors.New("invalid topk")
			}
		}
		out = append(out, TopKEntry{Step: step, Tokens: tokens, Logprobs: lps})
	}
	return out, nil
}

func decodeDetailMeta(v any) (map[string]uint64, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("invalid detail_meta")
	}
	if err := validateDetailMetaMap(m); err != nil {
		return nil, err
	}
	out := make(map[string]uint64, len(m))
	for k, raw := range m {
		n, ok := raw.(uint64)
		if !ok {
			return nil, errors.New("invalid detail_meta")
		}
		out[k] = n
	}
	return out, nil
}

func validateDetailMetaMap(m map[string]any) error {
	if len(m) > maxDetailMetaEntries {
		return errors.New("invalid detail_meta")
	}
	for k := range m {
		if !validDetailKeys[k] {
			return errors.New("invalid detail_meta")
		}
	}
	return nil
}

// Decode strict-decodes one frame, rejects unknown fields and returns a
// validated Message. Errors never echo frame values.
func Decode(raw []byte) (*Message, error) {
	if len(raw) == 0 || len(raw) > MaxDataFrameBytes+4096 {
		return nil, errors.New("invalid frame size")
	}
	top, err := cbor.DecodeMap(raw)
	if err != nil {
		return nil, errors.New("invalid message encoding")
	}
	v, err := getUint(top, "v", false)
	if err != nil || v != Version {
		return nil, errors.New("unsupported message version")
	}
	ts, err := getText(top, "t", false)
	if err != nil {
		return nil, errors.New("missing message type")
	}
	m := &Message{Type: Type(ts)}
	if !validTypes[m.Type] {
		return nil, errors.New("unknown message type")
	}
	limit := MaxControlFrameBytes
	if isDataMessage(m.Type) {
		limit = MaxDataFrameBytes
	}
	if len(raw) > limit {
		return nil, errors.New("message exceeds frame limit")
	}
	fail := func() (*Message, error) { return nil, errors.New("invalid message fields") }
	switch m.Type {
	case TypeGenOffer:
		if err := checkKeys(top, "man", "req", "max_tokens", "deadline", "sampling", "max_context", "session", "relay_ticket", "input_digest"); err != nil {
			return fail()
		}
		if m.Man, err = getText(top, "man", false); err != nil {
			return fail()
		}
		if m.Req, err = getText(top, "req", false); err != nil {
			return fail()
		}
		if m.MaxTokens, err = getUint(top, "max_tokens", false); err != nil {
			return fail()
		}
		if m.MaxContext, err = getUint(top, "max_context", false); err != nil {
			return fail()
		}
		if m.DeadlineMs, err = getUint(top, "deadline", false); err != nil {
			return fail()
		}
		if m.Sampling, err = decodeSampling(top["sampling"], "sampling"); err != nil {
			return fail()
		}
		if m.Session, err = getText(top, "session", false); err != nil {
			return fail()
		}
		if m.RelayTicket, err = getText(top, "relay_ticket", false); err != nil {
			return fail()
		}
		if m.InputDigest, err = getText(top, "input_digest", true); err != nil {
			return fail()
		}
	case TypeEmbedOffer:
		if err := checkKeys(top, "man", "req", "max_context", "deadline", "session", "relay_ticket", "input_digest"); err != nil {
			return fail()
		}
		if m.Man, err = getText(top, "man", false); err != nil {
			return fail()
		}
		if m.Req, err = getText(top, "req", false); err != nil {
			return fail()
		}
		if m.MaxContext, err = getUint(top, "max_context", false); err != nil {
			return fail()
		}
		if m.DeadlineMs, err = getUint(top, "deadline", false); err != nil {
			return fail()
		}
		if m.Session, err = getText(top, "session", false); err != nil {
			return fail()
		}
		if m.RelayTicket, err = getText(top, "relay_ticket", false); err != nil {
			return fail()
		}
		if m.InputDigest, err = getText(top, "input_digest", true); err != nil {
			return fail()
		}
	case TypeEmbedInput:
		if err := checkKeys(top, "lease", "tokens", "template_hash"); err != nil {
			return fail()
		}
		if m.Lease, err = getText(top, "lease", false); err != nil {
			return fail()
		}
		if m.Tokens, err = getUintArray(top["tokens"], false); err != nil {
			return fail()
		}
		if m.TemplateHash, err = getText(top, "template_hash", false); err != nil {
			return fail()
		}
	case TypeEmbedOutput:
		if err := checkKeys(top, "lease", "done", "out_len", "receipt_digest", "tensor_spec", "data", "sha256"); err != nil {
			return fail()
		}
		if m.Lease, err = getText(top, "lease", false); err != nil {
			return fail()
		}
		if m.Done, err = getBool(top, "done", false); err != nil {
			return fail()
		}
		if m.OutLen, err = getUint(top, "out_len", true); err != nil {
			return fail()
		}
		if m.ReceiptDigest, err = getText(top, "receipt_digest", true); err != nil {
			return fail()
		}
		if rawSpec, ok := top["tensor_spec"]; ok && rawSpec != nil {
			if m.Tensor, err = decodeTensor(rawSpec); err != nil {
				return fail()
			}
			if m.Data, err = getBytes(top, "data", false); err != nil {
				return fail()
			}
			if m.SHA256, err = getText(top, "sha256", false); err != nil {
				return fail()
			}
		}
	case TypeGenAccept:
		if err := checkKeys(top, "lease", "max_tokens", "context_limit", "budget", "donor_caps_class", "expires_ms", "sampling_echo"); err != nil {
			return fail()
		}
		if m.Lease, err = getText(top, "lease", false); err != nil {
			return fail()
		}
		if m.MaxTokens, err = getUint(top, "max_tokens", false); err != nil {
			return fail()
		}
		if m.ContextLen, err = getUint(top, "context_limit", false); err != nil {
			return fail()
		}
		if m.Budget, err = decodeBudget(top["budget"]); err != nil {
			return fail()
		}
		if m.DonorCapsClass, err = getText(top, "donor_caps_class", false); err != nil {
			return fail()
		}
		if m.ExpiresMs, err = getUint(top, "expires_ms", false); err != nil {
			return fail()
		}
		if m.SamplingEcho, err = decodeSampling(top["sampling_echo"], "sampling_echo"); err != nil {
			return fail()
		}
	case TypeGenDecline, TypeStageDecline:
		if err := checkKeys(top, "reason"); err != nil {
			return fail()
		}
		if m.Reason, err = getText(top, "reason", false); err != nil {
			return fail()
		}
	case TypeGenInput:
		if err := checkKeys(top, "lease", "tokens", "template_hash", "sampling_seed", "grammar_digest"); err != nil {
			return fail()
		}
		if m.Lease, err = getText(top, "lease", false); err != nil {
			return fail()
		}
		if m.Tokens, err = getUintArray(top["tokens"], false); err != nil {
			return fail()
		}
		if m.TemplateHash, err = getText(top, "template_hash", false); err != nil {
			return fail()
		}
		if m.Sampling.Seed, err = getUint(top, "sampling_seed", false); err != nil {
			return fail()
		}
		if m.GrammarDigest, err = getText(top, "grammar_digest", true); err != nil {
			return fail()
		}
	case TypeGenInputChunk:
		if err := checkKeys(top, "lease", "tokens", "template_hash", "sampling_seed", "grammar_digest", "chunk_index", "final"); err != nil {
			return fail()
		}
		if m.Lease, err = getText(top, "lease", false); err != nil {
			return fail()
		}
		if m.Tokens, err = getUintArray(top["tokens"], false); err != nil {
			return fail()
		}
		if m.TemplateHash, err = getText(top, "template_hash", false); err != nil {
			return fail()
		}
		if m.Sampling.Seed, err = getUint(top, "sampling_seed", false); err != nil {
			return fail()
		}
		if m.GrammarDigest, err = getText(top, "grammar_digest", true); err != nil {
			return fail()
		}
		if m.ChunkIndex, err = getUint(top, "chunk_index", false); err != nil {
			return fail()
		}
		if m.Final, err = getBool(top, "final", false); err != nil {
			return fail()
		}
	case TypeGenOutput:
		if err := checkKeys(top, "lease", "step_range", "tokens", "topk", "done", "receipt_digest", "out_len"); err != nil {
			return fail()
		}
		if m.Lease, err = getText(top, "lease", false); err != nil {
			return fail()
		}
		if m.StepRange, err = decodeStepRange(top["step_range"]); err != nil {
			return fail()
		}
		if m.Tokens, err = getUintArray(top["tokens"], false); err != nil {
			return fail()
		}
		if m.Done, err = getBool(top, "done", false); err != nil {
			return fail()
		}
		if m.OutLen, err = getUint(top, "out_len", true); err != nil {
			return fail()
		}
		if v, ok := top["topk"]; ok {
			if m.TopK, err = decodeTopK(v); err != nil {
				return fail()
			}
		}
		if m.ReceiptDigest, err = getText(top, "receipt_digest", true); err != nil {
			return fail()
		}
	case TypeGenCancel, TypeStageCancel:
		if err := checkKeys(top, "lease", "reason"); err != nil {
			return fail()
		}
		if m.Lease, err = getText(top, "lease", false); err != nil {
			return fail()
		}
		if m.Reason, err = getText(top, "reason", false); err != nil {
			return fail()
		}
	case TypeGenError, TypeStageError:
		if err := checkKeys(top, "lease", "code", "detail_meta"); err != nil {
			return fail()
		}
		if m.Lease, err = getText(top, "lease", true); err != nil {
			return fail()
		}
		var code string
		if code, err = getText(top, "code", false); err != nil {
			return fail()
		}
		m.Code = ErrorCode(code)
		if v, ok := top["detail_meta"]; ok {
			if m.DetailMeta, err = decodeDetailMeta(v); err != nil {
				return fail()
			}
		}
	case TypeStageOffer:
		if err := checkKeys(top, "man", "stage", "req", "max_steps", "deadline", "input_spec_digest", "output_spec_digest", "context_len", "batch", "session", "relay_ticket", "checkpoint_ref", "resume_tensor", "resume_offset", "compression", "chain", "stage_index", "stage_count", "layer_start", "layer_end", "sampling", "splits", "keep", "chat_key"); err != nil {
			return fail()
		}
		if err = decodeChainOffer(top, m); err != nil {
			return fail()
		}
		if m.Man, err = getText(top, "man", false); err != nil {
			return fail()
		}
		if m.Stage, err = getText(top, "stage", false); err != nil {
			return fail()
		}
		if m.Req, err = getText(top, "req", false); err != nil {
			return fail()
		}
		if m.MaxSteps, err = getUint(top, "max_steps", false); err != nil {
			return fail()
		}
		if m.DeadlineMs, err = getUint(top, "deadline", false); err != nil {
			return fail()
		}
		if m.InputSpecDigest, err = getText(top, "input_spec_digest", false); err != nil {
			return fail()
		}
		if m.OutputSpecDigest, err = getText(top, "output_spec_digest", false); err != nil {
			return fail()
		}
		if m.ContextLen, err = getUint(top, "context_len", false); err != nil {
			return fail()
		}
		if m.Batch, err = getUint(top, "batch", false); err != nil {
			return fail()
		}
		if m.Session, err = getText(top, "session", false); err != nil {
			return fail()
		}
		if m.RelayTicket, err = getText(top, "relay_ticket", false); err != nil {
			return fail()
		}
		if m.CheckpointRef, err = getText(top, "checkpoint_ref", true); err != nil {
			return fail()
		}
		if m.ResumeTensor, err = getUint(top, "resume_tensor", true); err != nil {
			return fail()
		}
		if m.ResumeOffset, err = getUint(top, "resume_offset", true); err != nil {
			return fail()
		}
		if m.Compression, err = getText(top, "compression", true); err != nil {
			return fail()
		}
	case TypeStageAccept:
		if err := checkKeys(top, "lease", "stage", "max_batch", "deadline", "budget", "tensor_spec_echo", "expires_ms", "link_keys"); err != nil {
			return fail()
		}
		if v, ok := top["link_keys"]; ok {
			if m.LinkKeys, err = decodeLinkKeys(v); err != nil {
				return fail()
			}
		}
		if m.Lease, err = getText(top, "lease", false); err != nil {
			return fail()
		}
		if m.Stage, err = getText(top, "stage", false); err != nil {
			return fail()
		}
		if m.MaxBatch, err = getUint(top, "max_batch", false); err != nil {
			return fail()
		}
		if m.DeadlineMs, err = getUint(top, "deadline", false); err != nil {
			return fail()
		}
		if m.Budget, err = decodeBudget(top["budget"]); err != nil {
			return fail()
		}
		if m.Tensor, err = decodeTensor(top["tensor_spec_echo"]); err != nil {
			return fail()
		}
		if m.ExpiresMs, err = getUint(top, "expires_ms", false); err != nil {
			return fail()
		}
	case TypeStageInput, TypeStageInputChunk, TypeStageOutput, TypeStageOutputChunk:
		if err := checkKeys(top, "lease", "step", "tensor_spec", "data", "sha256", "compression", "chunk_index", "final", "tensor_index", "tensor_count", "routing", "topk", "done"); err != nil {
			return fail()
		}
		if m.Lease, err = getText(top, "lease", false); err != nil {
			return fail()
		}
		if m.Step, err = getUint(top, "step", false); err != nil {
			return fail()
		}
		if m.Tensor, err = decodeTensor(top["tensor_spec"]); err != nil {
			return fail()
		}
		if m.Data, err = getBytes(top, "data", false); err != nil {
			return fail()
		}
		if m.SHA256, err = getText(top, "sha256", false); err != nil {
			return fail()
		}
		if m.Compression, err = getText(top, "compression", true); err != nil {
			return fail()
		}
		if m.Type == TypeStageInputChunk || m.Type == TypeStageOutputChunk {
			if m.ChunkIndex, err = getUint(top, "chunk_index", false); err != nil {
				return fail()
			}
			if m.Final, err = getBool(top, "final", false); err != nil {
				return fail()
			}
		}
		if m.TensorIndex, err = getUint(top, "tensor_index", true); err != nil {
			return fail()
		}
		if m.TensorCount, err = getUint(top, "tensor_count", true); err != nil {
			return fail()
		}
		if v, ok := top["routing"]; ok {
			if m.Routing, err = getUintArray(v, true); err != nil {
				return fail()
			}
		}
		if v, ok := top["topk"]; ok {
			if m.TopK, err = decodeTopK(v); err != nil {
				return fail()
			}
		}
		if m.Type == TypeStageOutput || m.Type == TypeStageOutputChunk {
			if m.Done, err = getBool(top, "done", true); err != nil {
				return fail()
			}
		}
	case TypeQueueJoin:
		if err := checkKeys(top, "man", "req", "stage", "deadline", "priority_proof", "max_tokens", "session"); err != nil {
			return fail()
		}
		if m.Man, err = getText(top, "man", false); err != nil {
			return fail()
		}
		if m.Req, err = getText(top, "req", false); err != nil {
			return fail()
		}
		if m.Stage, err = getText(top, "stage", true); err != nil {
			return fail()
		}
		if m.DeadlineMs, err = getUint(top, "deadline", false); err != nil {
			return fail()
		}
		if m.PriorityProof, err = getBytes(top, "priority_proof", true); err != nil {
			return fail()
		}
		if m.MaxTokens, err = getUint(top, "max_tokens", false); err != nil {
			return fail()
		}
		if m.Session, err = getText(top, "session", false); err != nil {
			return fail()
		}
	case TypeQueuePos:
		if err := checkKeys(top, "req", "position", "eta_ms", "expires_ms"); err != nil {
			return fail()
		}
		if m.Req, err = getText(top, "req", false); err != nil {
			return fail()
		}
		if m.Position, err = getUint(top, "position", false); err != nil {
			return fail()
		}
		if m.ETAMs, err = getUint(top, "eta_ms", false); err != nil {
			return fail()
		}
		if m.ExpiresMs, err = getUint(top, "expires_ms", false); err != nil {
			return fail()
		}
	case TypeReceipt:
		if err := checkKeys(top, "data"); err != nil {
			return fail()
		}
		if m.Data, err = getBytes(top, "data", false); err != nil {
			return fail()
		}
	case TypeChainLink, TypeChainReady, TypeChainClose, TypeChainClosed:
		if err := decodeChain(top, m); err != nil {
			return fail()
		}
	case TypeQueueLeave:
		if err := checkKeys(top, "req"); err != nil {
			return fail()
		}
		if m.Req, err = getText(top, "req", false); err != nil {
			return fail()
		}
	case TypeHave:
		if err := checkKeys(top, "man", "tiles", "caps", "relay_ticket"); err != nil {
			return fail()
		}
		if m.Man, err = getText(top, "man", false); err != nil {
			return fail()
		}
		if m.Tiles, err = getStringArray(top, "tiles", false); err != nil {
			return fail()
		}
		if m.Caps, err = getStringArray(top, "caps", true); err != nil {
			return fail()
		}
		if m.RelayTicket, err = getText(top, "relay_ticket", false); err != nil {
			return fail()
		}
	case TypeStageHave:
		if err := checkKeys(top, "man", "stages", "caps", "relay_ticket"); err != nil {
			return fail()
		}
		if m.Man, err = getText(top, "man", false); err != nil {
			return fail()
		}
		if m.Stages, err = getStringArray(top, "stages", false); err != nil {
			return fail()
		}
		if m.Caps, err = getStringArray(top, "caps", true); err != nil {
			return fail()
		}
		if m.RelayTicket, err = getText(top, "relay_ticket", false); err != nil {
			return fail()
		}
	}
	if err := Validate(m); err != nil {
		return fail()
	}
	return m, nil
}
