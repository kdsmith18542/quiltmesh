package infer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeModel(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(p, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeLlamaWithBackend copies nothing: it points the executor at the test
// binary and ships a fake GPU backend beside a symlinked copy of it.
func fakeLlamaWithBackend(t *testing.T) (exe, backend string) {
	t.Helper()
	dir := t.TempDir()
	exe = filepath.Join(dir, "llama-server")
	if err := os.Symlink(os.Args[0], exe); err != nil {
		t.Skipf("symlink: %v", err)
	}
	backend = filepath.Join(dir, "gpu", "libggml-vulkan.so")
	if err := os.MkdirAll(filepath.Dir(backend), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backend, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return exe, backend
}

func readArgsLog(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func chatOnce(t *testing.T, m *Manager, model string) error {
	t.Helper()
	return m.Chat(context.Background(), "m1", model, []Message{{Role: "user", Content: "hi"}}, nil, Notices{}, func(string) error { return nil })
}

func TestGPUAutoOffloadsLocalWithBackend(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	exe, backend := fakeLlamaWithBackend(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("QM_FAKE_LLAMA", "1")
	t.Setenv("QM_FAKE_LLAMA_ARGS_OUT", argsLog)
	m, err := New(Config{StateDir: t.TempDir(), LlamaServerPath: exe, ContextSize: 1024, GPUAuto: true, StartTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := chatOnce(t, m, fakeModel(t)); err != nil {
		t.Fatal(err)
	}
	lines := readArgsLog(t, argsLog)
	if len(lines) != 1 || lines[0] != "ngl=auto free=2048 think=1024 backend="+backend {
		t.Fatalf("executor launches = %q", lines)
	}
	if got := m.GPUStatus(); got != "auto" {
		t.Fatalf("GPU status = %q", got)
	}
}

func TestGPUAutoFallsBackToCPUOnce(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	exe, backend := fakeLlamaWithBackend(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("QM_FAKE_LLAMA", "1")
	t.Setenv("QM_FAKE_LLAMA_ARGS_OUT", argsLog)
	t.Setenv("QM_FAKE_LLAMA_GPU_CRASH", "1")
	m, err := New(Config{StateDir: t.TempDir(), LlamaServerPath: exe, ContextSize: 1024, GPUAuto: true, StartTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	model := fakeModel(t)
	if err := chatOnce(t, m, model); err != nil {
		t.Fatalf("CPU fallback chat: %v", err)
	}
	if got := m.GPUStatus(); got != "cpu-fallback" {
		t.Fatalf("GPU status = %q", got)
	}
	// A later model load goes straight to CPU instead of crashing again.
	if err := m.Chat(context.Background(), "m2", model, []Message{{Role: "user", Content: "hi"}}, nil, Notices{}, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	lines := readArgsLog(t, argsLog)
	want := []string{"ngl=auto free=2048 think=1024 backend=" + backend, "ngl=0 think=1024 backend=", "ngl=0 think=1024 backend="}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("executor launches = %q, want %q", lines, want)
	}
}

func TestGPUOffNeverLoadsBackend(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	exe, _ := fakeLlamaWithBackend(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	t.Setenv("QM_FAKE_LLAMA", "1")
	t.Setenv("QM_FAKE_LLAMA_ARGS_OUT", argsLog)
	t.Setenv("GGML_BACKEND_PATH", "/inherited/backend")
	m, err := New(Config{StateDir: t.TempDir(), LlamaServerPath: exe, ContextSize: 1024, StartTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := chatOnce(t, m, fakeModel(t)); err != nil {
		t.Fatal(err)
	}
	if lines := readArgsLog(t, argsLog); len(lines) != 1 || lines[0] != "ngl=0 think=1024 backend=" {
		t.Fatalf("executor launches = %q", lines)
	}
	if got := m.GPUStatus(); got != "off" {
		t.Fatalf("GPU status = %q", got)
	}
}
