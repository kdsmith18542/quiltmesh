package infer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
)

func encodeFakeTokens(text string) []uint64 {
	raw := []byte(text)
	out := make([]uint64, len(raw))
	for i, b := range raw {
		out[i] = uint64(b) + 1
	}
	return out
}

func decodeFakeTokens(t *testing.T, tokens []uint64) string {
	t.Helper()
	raw := make([]byte, len(tokens))
	for i, tok := range tokens {
		if tok == 0 || tok > 256 {
			t.Fatalf("fake token out of range: %d", tok)
		}
		raw[i] = byte(tok - 1)
	}
	return string(raw)
}

func TestChatSharedTokensGovernedExecutorAndPrivacy(t *testing.T) {
	f := newSharedFixture(t, "3", nil)
	f.spec.Request.MaxOutputTokens = 64
	promptCanary := "QM-TOKEN-CANARY-PROMPT-4a9c"
	inputTokens := encodeFakeTokens(promptCanary)
	outTokens, err := f.manager.ChatSharedTokens(context.Background(), "m", f.modelPath, f.spec, inputTokens)
	if err != nil {
		t.Fatalf("ChatSharedTokens: %v", err)
	}
	if reply := decodeFakeTokens(t, outTokens); reply != "Hello from fake llama" {
		t.Fatalf("tokenized reply = %q", reply)
	}
	snap := f.gov.Snapshot(time.Now())
	if snap.GPU.WindowSpent <= 0 {
		t.Fatalf("ChatSharedTokens did not debit GPU duty bucket: %+v", snap.GPU)
	}
	// Prompt/reply content must not be written into state or logs.
	if err := filepath.Walk(f.stateDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), promptCanary) || strings.Contains(string(raw), "Hello from fake llama") {
			t.Fatalf("shared token content persisted in %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Missing governor/guards fails closed.
	m2, err := New(Config{
		StateDir: t.TempDir(), LlamaServerPath: os.Args[0], ContextSize: 1024, StartTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	if _, err := m2.ChatSharedTokens(context.Background(), "m", f.modelPath, f.spec, inputTokens); err == nil || !strings.Contains(err.Error(), "governor or guard state unavailable") {
		t.Fatalf("missing governor error = %v", err)
	}
	// Foreground guard denial fails closed before executing tokens.
	f2 := newSharedFixture(t, "0", nil)
	f2.guards.set(func(g *governor.GuardState) { g.Foreground = true })
	if _, err := f2.manager.ChatSharedTokens(context.Background(), "m", f2.modelPath, f2.spec, inputTokens); err == nil || !strings.Contains(err.Error(), "foreground") {
		t.Fatalf("foreground denial error = %v", err)
	}
	// Invalid input tokens fail closed without touching the executor.
	if _, err := f.manager.ChatSharedTokens(context.Background(), "m", f.modelPath, f.spec, nil); err == nil {
		t.Fatal("empty input tokens accepted")
	}
}

func TestChatSharedTokensLogprobsTopKAndPrivacy(t *testing.T) {
	f := newSharedFixture(t, "0", nil)
	f.spec.Request.MaxOutputTokens = 64
	promptCanary := "QM-TOPK-PROMPT-9d1a"
	inputTokens := encodeFakeTokens(promptCanary)
	out, err := f.manager.ChatSharedTokensLogprobs(context.Background(), "m", f.modelPath, f.spec, inputTokens)
	if err != nil {
		t.Fatalf("ChatSharedTokensLogprobs: %v", err)
	}
	if reply := decodeFakeTokens(t, out.Tokens); reply != "Hello from fake llama" {
		t.Fatalf("tokenized reply = %q", reply)
	}
	if len(out.TopK) != len(out.Tokens) || len(out.TopK) == 0 {
		t.Fatalf("topk count=%d tokens=%d", len(out.TopK), len(out.Tokens))
	}
	for i, entry := range out.TopK {
		if entry.Step != uint64(i) || len(entry.Tokens) < 2 || len(entry.Tokens) != len(entry.Logprobs) {
			t.Fatalf("topk[%d] = %+v", i, entry)
		}
		if entry.Tokens[0] != out.Tokens[i] {
			t.Fatalf("topk[%d] top token=%d want=%d", i, entry.Tokens[0], out.Tokens[i])
		}
		wantLP := int64(-10000 * (i + 1))
		if entry.Logprobs[0] != wantLP {
			t.Fatalf("topk[%d] top logprob=%d want=%d", i, entry.Logprobs[0], wantLP)
		}
		for _, lp := range entry.Logprobs {
			if lp < -1_000_000 || lp > 1_000_000 {
				t.Fatalf("topk[%d] logprob out of range: %d", i, lp)
			}
		}
	}
	if err := filepath.Walk(f.stateDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), promptCanary) || strings.Contains(string(raw), "Hello from fake llama") {
			t.Fatalf("topk shared token content persisted in %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// P4 finding 2: prompt processing that fits the burst must not pause a donor
// at the 10% ceiling. (Maintainer nodes are CPU-only and capped at 25%, so
// the earlier 100%-duty maintainer GPU case no longer exists.)
func TestChatSharedTokensSlowPrefillWithinBurst(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA_PREFILL_MS", "450")
	f := newSharedFixture(t, "0", func(env *governor.Envelope) {
		env.Resources.GPU.DutyPct = governor.MaxDutyPct
		env.Resources.GPU.BurstMs = 2000
	})
	f.spec.Request.MaxOutputTokens = 64
	out, err := f.manager.ChatSharedTokens(context.Background(), "m", f.modelPath, f.spec, encodeFakeTokens("hi"))
	if err != nil {
		t.Fatalf("ChatSharedTokens after slow prefill: %v", err)
	}
	if reply := decodeFakeTokens(t, out); reply != "Hello from fake llama" {
		t.Fatalf("reply = %q", reply)
	}
}

// P4 finding 1: a reasoning model that spends its budget thinking must still
// return its generated tokens, not an empty reply.
func TestChatSharedTokensKeepsReasoningOutput(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA_REASONING", "1")
	f := newSharedFixture(t, "0", nil)
	f.spec.Request.MaxOutputTokens = 64
	out, err := f.manager.ChatSharedTokensLogprobs(context.Background(), "m", f.modelPath, f.spec, encodeFakeTokens("hi"))
	if err != nil {
		t.Fatalf("ChatSharedTokensLogprobs with reasoning: %v", err)
	}
	if reply := decodeFakeTokens(t, out.Tokens); reply != "<think>plan</think>" {
		t.Fatalf("reply = %q", reply)
	}
	if len(out.TopK) == 0 {
		t.Fatal("top-k logprobs dropped for reasoning output")
	}
}

// Reasoning deltas are governed work even when only visible text is kept:
// they pass the duty/preemption gate, so thinking is debited and can be
// paused.
func TestChatSharedGatesReasoningDeltas(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA_REASONING", "1")
	f := newSharedFixture(t, "5", nil)
	f.spec.Request.MaxOutputTokens = 64
	var visible strings.Builder
	err := f.manager.ChatShared(context.Background(), "m", f.modelPath, f.spec, []Message{{Role: "user", Content: "hi"}}, func(d string) error {
		visible.WriteString(d)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatShared with reasoning: %v", err)
	}
	if visible.Len() != 0 {
		t.Fatalf("reasoning leaked into visible text: %q", visible.String())
	}
	if snap := f.gov.Snapshot(time.Now()); snap.GPU.WindowSpent <= 0 {
		t.Fatalf("reasoning deltas were not debited: %+v", snap.GPU)
	}
}

// fullDutyFixture gives streaming tests a burst large enough that duty
// pacing never pauses them, at the volunteer 10% ceiling.
func fullDutyFixture(t *testing.T, delayMS string) *sharedFixture {
	f := newSharedFixture(t, delayMS, func(env *governor.Envelope) {
		env.Resources.GPU.DutyPct = governor.MaxDutyPct
		env.Resources.GPU.BurstMs = 5000
	})
	f.spec.Request.MaxOutputTokens = 64
	return f
}

// The steady stream needs each token id as it is generated, not after the
// whole reply.
func TestChatSharedTokensStreamEmitsAsGenerated(t *testing.T) {
	f := fullDutyFixture(t, "100")
	var ids []uint64
	var firstEmit time.Time
	err := f.manager.ChatSharedTokensStream(context.Background(), "m", f.modelPath, f.spec, encodeFakeTokens("hi"),
		func(id uint64, top []SharedTopToken) error {
			if firstEmit.IsZero() {
				firstEmit = time.Now()
			}
			if len(top) != 8 {
				t.Errorf("token %d: %d top alternatives, want 8", len(ids), len(top))
			} else if top[0].ID != id {
				t.Errorf("token %d: top[0] = %d, want chosen %d", len(ids), top[0].ID, id)
			}
			ids = append(ids, id)
			return nil
		})
	returned := time.Now()
	if err != nil {
		t.Fatalf("ChatSharedTokensStream: %v", err)
	}
	if firstEmit.IsZero() || firstEmit.Add(150*time.Millisecond).After(returned) {
		t.Fatalf("first emit %v before return, want at least 150ms", returned.Sub(firstEmit))
	}
	if got := decodeFakeTokens(t, ids); got != "Hello from fake llama" {
		t.Fatalf("emitted ids decode to %q", got)
	}
}

func TestChatSharedTokensStreamMissingIDFails(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA_DROP_ID", "2")
	f := fullDutyFixture(t, "0")
	emitted := 0
	err := f.manager.ChatSharedTokensStream(context.Background(), "m", f.modelPath, f.spec, encodeFakeTokens("hi"),
		func(id uint64, top []SharedTopToken) error {
			emitted++
			return nil
		})
	if err == nil {
		t.Fatal("token without id accepted")
	}
	if emitted != 2 {
		t.Fatalf("emitted %d tokens, want the 2 before the bad one", emitted)
	}
}

func TestChatSharedTokensStreamHonoursCancel(t *testing.T) {
	f := fullDutyFixture(t, "100")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cancelled time.Time
	err := f.manager.ChatSharedTokensStream(ctx, "m", f.modelPath, f.spec, encodeFakeTokens("hi"),
		func(id uint64, top []SharedTopToken) error {
			if cancelled.IsZero() {
				cancelled = time.Now()
				cancel()
			}
			return nil
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if d := time.Since(cancelled); d > 500*time.Millisecond {
		t.Fatalf("returned %v after cancel", d)
	}
}

// A generated token whose logprob entry is missing must fail the request:
// the final chunk's predicted count tells the executor one was skipped.
func TestChatSharedTokensStreamCountMismatchFails(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA_SKIP_LP", "2")
	f := fullDutyFixture(t, "0")
	err := f.manager.ChatSharedTokensStream(context.Background(), "m", f.modelPath, f.spec, encodeFakeTokens("hi"),
		func(uint64, []SharedTopToken) error { return nil })
	if err == nil {
		t.Fatal("stream with a skipped token id accepted")
	}
}

// Without a predicted count, a content chunk without logprob entries fails.
func TestChatSharedTokensStreamContentWithoutLogprobsFails(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA_NO_TIMINGS", "1")
	t.Setenv("QM_FAKE_LLAMA_SKIP_LP_CHUNK", "1")
	f := fullDutyFixture(t, "0")
	err := f.manager.ChatSharedTokensStream(context.Background(), "m", f.modelPath, f.spec, encodeFakeTokens("hi"),
		func(uint64, []SharedTopToken) error { return nil })
	if err == nil {
		t.Fatal("content chunk without logprob entries accepted")
	}
}
