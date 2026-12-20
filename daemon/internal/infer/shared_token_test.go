package infer

import (
	"context"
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
