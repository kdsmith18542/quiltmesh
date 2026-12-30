// Package skippy runs one stage of a Skippy chain as a confined child of the
// daemon. Skippy's planner writes the stage configuration; this package points
// it at loopback ports, checks it against what was offered and drives it.
package skippy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/gguf"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
)

// Ports is how many loopback ports a stage uses, counted up from PortBase:
// the stage's own listener, the daemon's bridge to the next stage, and on
// stage 0 the completion API.
const Ports = 3

const (
	stagePort = iota
	bridgePort
	apiPort
)

// Options is what a donor's configuration fixes for every chain it serves.
type Options struct {
	Binary     string // the fork's skippy binary
	RuntimeDir string // its native runtime bundle
	Selection  string // runtime selection, such as "vulkan" or "cpu"
	Model      string // the GGUF file
	ModelID    string // the same on every donor, or their plans differ
	// ModelSHA256 is the signed digest of the whole model file. With it the
	// planner does not read the file through. Empty if unknown.
	ModelSHA256 string
	GPULayers   int
	GPU         bool
	Threads     int
	WorkDir     string // holds a private directory for each chain
	PortBase    uint16
	// NoGuess turns guessing off. Every donor of a model sets it alike, or
	// their messages are padded to different sizes.
	NoGuess bool
	// Draft is a small model the first stage guesses with, empty to guess from
	// the conversation. It changes no message, so donors need not agree on it.
	Draft string
	// Keeps is whether Binary can keep prompts between replies and forget them.
	Keeps bool

	// confine replaces supervisor.ConfinedCommand in tests.
	confine func(supervisor.Config) ([]string, error)
}

// Job is the stage one chain offer asks for.
type Job struct {
	Chain                string
	Stage, Count         int
	Splits               []uint64
	LayerStart, LayerEnd uint64
	Context, MaxTokens   uint64
	// Places is how many chats the stage has room for at once, each with a context
	// of its own; 0 is one.
	Places           int
	TemperatureMilli uint64
	TopPMilli, TopK  uint64
	Seed             uint64
	// Keep leaves the prompt's state in the stage's memory for the chat's next
	// reply, until KeepIdle has passed without one. All stages of a chain agree
	// on it.
	Keep bool
	// ChatKey is the chat's key, known to stage 0 alone. A prompt is found again
	// only under the key it was computed with.
	ChatKey []byte
	// Started is told the serving process's ID so it can be metered; the
	// returned function is called once the process has gone.
	Started func(pid int) (func(), error)
	// Loaded is told whether the stage loaded its model, unless it was closed
	// before that. What goes wrong afterwards, such as a next donor that never
	// answers, is not reported. The error is ErrGPU if the graphics driver failed
	// twice in a row.
	Loaded func(error)
}

func (j Job) places() int { return max(1, j.Places) }

// ErrGPU reports a stage that the graphics card could not load.
var ErrGPU = errors.New("skippy: the graphics card could not load the stage")

// completionRequest is what stage 0 asks Skippy for. Every filter is named,
// because Skippy has its own values for those left out. Jobs carry no min-p, so
// it is off. A top-p of 0 means none was set.
func completionRequest(model string, job Job, tokens []uint64) map[string]any {
	body := samplingRequest(model, job, tokens)
	if job.Keep {
		// Without a key a stage that keeps prompts would send the next one the
		// text, so a request that has none gets one that is never used again.
		key := job.ChatKey
		if len(key) == 0 {
			key = make([]byte, 32)
			_, _ = rand.Read(key) // never fails
		}
		body["prompt_cache_key"] = hex.EncodeToString(key)
	}
	return body
}

func samplingRequest(model string, job Job, tokens []uint64) map[string]any {
	topP := 1.0
	if job.TopPMilli > 0 {
		topP = float64(job.TopPMilli) / 1000
	}
	return map[string]any{"model": model, "prompt": tokens, "max_tokens": job.MaxTokens,
		"temperature": float64(job.TemperatureMilli) / 1000, "seed": job.Seed,
		"top_p": topP, "top_k": job.TopK, "min_p": 0,
		"stream": true, "return_token_ids": true}
}

// KeepIdle is how long a stage keeps a chat's state after its last use, and a
// loaded stage waits for the next chain.
const KeepIdle = 5 * time.Minute

// While one chat's prompt is computed in slices of so many tokens, the others wait
// for the slice in work before their next word. A graphics card uses smaller
// slices: a Qwen3 8B activation is 8 KiB a token, so 16 tokens fit the 256 KiB
// padded wire bucket while 32 tokens cross into the 1 MiB bucket. On a two-card
// 8B chain, 32/64/128-token slices stalled other chats for about 6 s; 16-token
// slices limited the stall to 0.3-0.5 s and finished the long prompt faster.
const (
	cpuPromptSlice = 32
	gpuPromptSlice = 16
)

// keepFlag is the Skippy option that a stage needs to be allowed to keep
// anything.
const keepFlag = "--prefix-cache-idle-secs"

const (
	// maxWindow is the most tokens one pass checks: the current one and what
	// stage 0 guessed after it from text already in the conversation.
	maxWindow = 3
	// maxWidth is the most values a token's hidden state may have for guessing.
	maxWidth = 1 << 16
	// passGather is how long stage 0 collects tokens before sending them on.
	// Skippy streams a pass's tokens one by one within a millisecond or so,
	// and the relay could count separate messages. The time is the same
	// however many tokens there are, so it says nothing about them.
	passGather = 10 * time.Millisecond
	// frameOverhead is more than a stage message holds besides activations.
	frameOverhead = 2048
	// activationCodec is how stages send activations: 16-bit floats with
	// the exponent range of 32-bit ones, two bytes a value. The
	// rounding is not lossless, but Skippy's 8-bit formats change more.
	activationCodec = "bf16-rne-v1"
	activationBytes = 2
)

// passShape returns how many tokens a pass may check on a model whose stages
// pass on width values a token, and the size every message between stages is padded
// as, whether or not it holds guesses, so the relay sees one size (06 #54).
// The window is the largest that at most doubles what one token is padded to.
// A window of 1 means no guessing, which guess can ask for.
func passShape(width uint64, guess bool) (window, floor int) {
	if width == 0 || width > maxWidth {
		return 1, 0
	}
	frame := func(tokens int) int { return tokens*int(width)*activationBytes + frameOverhead }
	one, err := sharedflow.PadWireBytes(uint64(frame(1)))
	if err != nil {
		return 1, 0
	}
	if !guess {
		return 1, frame(1)
	}
	for window = maxWindow; window > 1; window-- {
		if size, err := sharedflow.PadWireBytes(uint64(frame(window))); err == nil && size <= 2*one {
			break
		}
	}
	return window, frame(window)
}

// modelWidth reads how many values a stage passes on for each token from the
// model's header.
func modelWidth(path string) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	header, err := gguf.Parse(f, uint64(st.Size()))
	if err != nil {
		return 0, err
	}
	return headerWidth(header)
}

func headerWidth(header *gguf.File) (uint64, error) {
	streams := max(1, header.ResidualStreams)
	for _, t := range header.Tensors {
		if t.Name != "token_embd.weight" || len(t.Dims) == 0 {
			continue
		}
		if t.Dims[0] > maxWidth || streams > maxWidth {
			return 0, errors.New("skippy: the model's width is out of range")
		}
		return t.Dims[0] * streams, nil
	}
	return 0, errors.New("skippy: the model names no embedding")
}

var errPlan = errors.New("skippy: the plan does not match the offered stage")

func loopback(base uint16, offset int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(int(base)+offset))
}

// planArgs returns the planner's arguments. The nominal worker addresses are
// the same on every donor, so that all of them plan the same split; localize
// replaces them.
func planArgs(o Options, j Job, out string) []string {
	args := []string{"--runtime-bundle", o.RuntimeDir, "--runtime-selection", o.Selection,
		"plan-split", "--model-path", o.Model, "--model-id", o.ModelID, "--run-id", j.Chain,
		"--ctx-size", strconv.FormatUint(j.Context, 10), "--n-gpu-layers", strconv.Itoa(o.GPULayers),
		"--lanes", strconv.Itoa(j.places()), "--output-dir", out}
	if o.ModelSHA256 != "" {
		args = append(args, "--source-sha256", o.ModelSHA256)
	}
	for i := range j.Count {
		args = append(args, "--worker", loopback(9700, i))
	}
	for _, s := range j.Splits {
		args = append(args, "--split-at", strconv.FormatUint(s, 10))
	}
	return args
}

func decodeObject(raw []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var out map[string]any
	if err := d.Decode(&out); err != nil {
		return nil, fmt.Errorf("skippy: planner output: %w", err)
	}
	return out, nil
}

func numberIs(v any, want uint64) bool {
	n, ok := v.(json.Number)
	return ok && n.String() == strconv.FormatUint(want, 10)
}

// rangeJob describes a layer range of a model as one stage of the shortest chain
// that has it. The planner needs a run ID and a context size, neither of which
// changes which tensors a stage holds.
func rangeJob(layers, start, end uint64) (Job, error) {
	if start >= end || end > layers || (start == 0 && end == layers) {
		return Job{}, fmt.Errorf("skippy: layers %d-%d are not a part of %d", start, end, layers)
	}
	j := Job{Chain: "slice", LayerStart: start, LayerEnd: end, Context: 512}
	if start > 0 {
		j.Stage, j.Splits = 1, []uint64{start}
	}
	if end < layers {
		j.Splits = append(j.Splits, end)
	}
	j.Count = len(j.Splits) + 1
	return j, nil
}

// residentTensors checks a stage config against the range and returns the
// tensors the stage loads.
func residentTensors(raw []byte, j Job) ([]string, error) {
	var cfg struct {
		Stage json.Number `json:"stage_index"`
		Start json.Number `json:"layer_start"`
		End   json.Number `json:"layer_end"`
		Names []string    `json:"resident_tensor_names"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("skippy: planner output: %w", err)
	}
	if !numberIs(cfg.Stage, uint64(j.Stage)) || !numberIs(cfg.Start, j.LayerStart) ||
		!numberIs(cfg.End, j.LayerEnd) || len(cfg.Names) == 0 {
		return nil, errPlan
	}
	return cfg.Names, nil
}

// localize checks the planner's stage configs against the job and returns this
// stage's config and the topology, with every address rewritten: the stage
// listens on its own port and reaches each neighbour through the daemon's
// bridge.
func localize(configs [][]byte, j Job, base uint16) ([]byte, []byte, error) {
	if len(configs) != j.Count || j.Stage >= len(configs) {
		return nil, nil, errPlan
	}
	stages := make([]map[string]any, len(configs))
	var own map[string]any
	for i, raw := range configs {
		cfg, err := decodeObject(raw)
		if err != nil {
			return nil, nil, err
		}
		if !numberIs(cfg["stage_index"], uint64(i)) {
			return nil, nil, errPlan
		}
		endpoint := loopback(base, bridgePort)
		if i == j.Stage {
			own, endpoint = cfg, loopback(base, stagePort)
		}
		stages[i] = map[string]any{"host": nil, "endpoint": endpoint}
		for _, key := range []string{"stage_id", "stage_index", "layer_start", "layer_end", "load_mode"} {
			stages[i][key] = cfg[key]
		}
	}
	if !numberIs(own["layer_start"], j.LayerStart) || !numberIs(own["layer_end"], j.LayerEnd) {
		return nil, nil, errPlan
	}
	own["bind_addr"] = loopback(base, stagePort)
	// The first stage guesses from the conversation or with Draft. A model's own
	// next-token blocks would run after every pass and their guesses be dropped.
	own["native_mtp_enabled"] = false
	for _, side := range []string{"upstream", "downstream"} {
		if peer, ok := own[side].(map[string]any); ok {
			peer["endpoint"] = loopback(base, bridgePort)
		}
	}
	// A stage connects to the next one before it computes the prompt. Without the
	// marker the next one hangs up after 30 s, less than a long prompt can take.
	if peer, ok := own["downstream"].(map[string]any); ok {
		peer["persistent_lane_marker"] = true
	}
	outCfg, err := json.Marshal(own)
	if err != nil {
		return nil, nil, err
	}
	topology, err := json.Marshal(map[string]any{
		"topology_id": own["topology_id"], "model_id": own["model_id"], "stages": stages})
	return outCfg, topology, err
}

// Skippy's stage protocol, as far as it takes to see where a message ends. All
// numbers are little-endian; anything unknown counts as not complete.
const (
	stageVersion      = 19 // of the message layout
	stageHeader       = 80 // up to the optional sampling settings
	kindDecode        = 2
	kindStop          = 3
	kindVerify        = 21
	flagSampling      = 1 << 3
	flagChatMetadata  = 1 << 5
	flagTrace         = 1 << 20
	traceContext      = 25
	replyAck          = 1
	replyToken        = 2
	replyTokens       = 3
	replyFixed        = 5*4 + 34*8 // all but the tokens
	maxReplyTokens    = 64
	maxDecodeSideband = 1 << 16
)

// wholeDecode reports whether b holds a complete message for the next stage
// about one generated token or a pass with guesses. The size of a prompt
// message must not show in how it is split, so those are never recognised.
func wholeDecode(b []byte) bool {
	if len(b) < stageHeader {
		return false
	}
	field := func(i int) uint64 { return uint64(binary.LittleEndian.Uint32(b[4*i:])) }
	kind, tokens, positions, activation := field(0), field(3), field(4), field(15)
	if kind != kindDecode && kind != kindVerify || field(5) != stageVersion ||
		tokens > maxDecodeSideband || positions > maxDecodeSideband || activation == 0 {
		return false
	}
	at, ok := stageHeader, true
	flags := field(8)
	if flags&flagSampling != 0 {
		at, ok = skipSampling(b, at)
	}
	if ok && flags&flagChatMetadata != 0 {
		at, ok = skipCounted(b, at, 1)
	}
	if flags&flagTrace != 0 {
		at += traceContext
	}
	return ok && uint64(len(b)) >= uint64(at)+4*(tokens+positions)+activation
}

// stopAnswer returns what the next stage answers to b if that ends a reply, an
// acknowledgement without statistics, and nil for any other message.
func stopAnswer(b []byte) []byte {
	if len(b) != stageHeader || binary.LittleEndian.Uint32(b) != kindStop ||
		binary.LittleEndian.Uint32(b[4*5:]) != stageVersion {
		return nil
	}
	answer := make([]byte, replyFixed)
	binary.LittleEndian.PutUint32(answer, replyAck)
	return answer
}

// skipSampling returns where the sampling settings that start at b[at] end, or
// false if b holds too little to tell.
func skipSampling(b []byte, at int) (int, bool) {
	at, ok := skipCounted(b, at+10*4, 8) // numbers, then a bias for some tokens
	if ok {
		at, ok = skipStrings(b, at+8*4)
	}
	if ok {
		at, ok = skipStrings(b, at+5*4)
	}
	return at + 2*4, ok
}

// skipCounted skips a count at b[at] and that many items of size bytes.
func skipCounted(b []byte, at, size int) (int, bool) {
	if at+4 > len(b) {
		return at, false
	}
	n := binary.LittleEndian.Uint32(b[at:])
	if uint64(n)*uint64(size) > uint64(len(b)) {
		return at, false
	}
	return at + 4 + int(n)*size, true
}

// skipStrings skips a count at b[at] and that many strings with their lengths.
func skipStrings(b []byte, at int) (int, bool) {
	if at+4 > len(b) {
		return at, false
	}
	n := binary.LittleEndian.Uint32(b[at:])
	at += 4
	for ok := true; n > 0; n-- {
		if at, ok = skipCounted(b, at, 1); !ok {
			return at, false
		}
	}
	return at, true
}

// wholeReply reports whether b holds a complete reply with generated tokens. One
// with a draft from the model's own guessing blocks, which stages are told not
// to use, is not recognised.
func wholeReply(b []byte) bool {
	if len(b) < replyFixed {
		return false
	}
	kind, tokens := binary.LittleEndian.Uint32(b), binary.LittleEndian.Uint32(b[8:])
	if kind != replyToken && kind != replyTokens || tokens > maxReplyTokens ||
		len(b) < replyFixed+4*int(tokens) {
		return false
	}
	draft := binary.LittleEndian.Uint32(b[4*(4+tokens):])
	return draft == 0
}

// gatherPasses runs read and passes what it sends to emit in batches, each
// holding everything sent within window of the batch's first tokens. Only the
// calling goroutine uses emit.
func gatherPasses(ctx context.Context, window time.Duration, emit func([]uint64) error,
	read func(send func([]uint64) error) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tokens := make(chan []uint64)
	done := make(chan error, 1)
	go func() {
		done <- read(func(t []uint64) error {
			select {
			case tokens <- t:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	for {
		var batch []uint64
		select {
		case t := <-tokens:
			batch = append(batch, t...)
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
		timer := time.NewTimer(window)
		for full := false; !full; {
			select {
			case t := <-tokens:
				batch = append(batch, t...)
			case <-timer.C:
				full = true
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
		if err := emit(batch); err != nil {
			return err
		}
	}
}
