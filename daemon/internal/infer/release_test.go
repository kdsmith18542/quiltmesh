package infer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newFakeManager(t *testing.T, cfg Config) *Manager {
	t.Helper()
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	t.Setenv("QM_FAKE_LLAMA", "1")
	cfg.StateDir, cfg.ContextSize, cfg.StartTimeout = t.TempDir(), 1024, 5*time.Second
	if cfg.LlamaServerPath == "" {
		cfg.LlamaServerPath = os.Args[0]
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func (m *Manager) activeForTest() *serverProc {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

func exited(p *serverProc, within time.Duration) bool {
	select {
	case <-p.done:
		return true
	case <-time.After(within):
		return false
	}
}

// A stopped reply must not leave a second copy of the model in memory.
func TestStoppedReplyKeepsOneExecutor(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA_DELAY_MS", "50")
	m := newFakeManager(t, Config{})
	model := fakeModel(t)
	if err := chatOnce(t, m, model); err != nil {
		t.Fatal(err)
	}
	first := m.activeForTest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := m.Chat(ctx, "m1", model, []Message{{Role: "user", Content: "hi"}}, nil, Notices{}, func(string) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	if err := chatOnce(t, m, model); err != nil {
		t.Fatal(err)
	}
	if second := m.activeForTest(); second != first && !exited(first, 0) {
		first.stop()
		t.Fatal("two executors hold the model after a stopped reply")
	} else if second != first {
		t.Fatal("a stopped reply reloaded the model")
	}
}

func TestIdleExecutorIsUnloaded(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA_DELAY_MS", "150")
	m := newFakeManager(t, Config{IdleUnload: 300 * time.Millisecond})
	model := fakeModel(t)
	// One reply takes about twice the idle time, so a loaded executor must
	// survive a reply in progress.
	for range 2 {
		if err := chatOnce(t, m, model); err != nil {
			t.Fatal(err)
		}
	}
	proc := m.activeForTest()
	if proc == nil {
		t.Fatal("the executor was unloaded while in use")
	}
	if !exited(proc, 5*time.Second) {
		t.Fatal("the idle executor is still loaded")
	}
	if err := chatOnce(t, m, model); err != nil {
		t.Fatalf("chat after an idle unload: %v", err)
	}
}

func TestEmbeddingStaysOffTheGPU(t *testing.T) {
	exe, _ := fakeLlamaWithBackend(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("QM_FAKE_LLAMA_ARGS_OUT", argsLog)
	m := newFakeManager(t, Config{LlamaServerPath: exe, GPUAuto: true})
	if _, err := m.Embed(context.Background(), EmbedRequest{ModelID: "e1", ModelPath: fakeModel(t), Texts: []string{"hi"}}); err != nil {
		t.Fatal(err)
	}
	if lines := readArgsLog(t, argsLog); len(lines) != 1 || lines[0] != "ngl=0 backend=" {
		t.Fatalf("executor launches = %q", lines)
	}
}
