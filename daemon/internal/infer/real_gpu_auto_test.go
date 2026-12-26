package infer

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

// TestRealGPUAutoLocalInference runs Local inference through the executor with
// -local-gpu auto against a real llama-server folder that ships the GPU
// backend in gpu/, and checks the process actually holds GPU memory.
// Opt-in: QM_REAL_GPU_AUTO_LLAMA (llama-server path), QM_REAL_GPU_AUTO_MODEL
// (GGUF path); NVIDIA only for the GPU-memory check.
func TestRealGPUAutoLocalInference(t *testing.T) {
	llama, model := os.Getenv("QM_REAL_GPU_AUTO_LLAMA"), os.Getenv("QM_REAL_GPU_AUTO_MODEL")
	if llama == "" || model == "" {
		t.Skip("set QM_REAL_GPU_AUTO_LLAMA and QM_REAL_GPU_AUTO_MODEL")
	}
	m, err := New(Config{StateDir: t.TempDir(), LlamaServerPath: llama, ContextSize: 2048, GPUAuto: true, StartTimeout: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var reply strings.Builder
	start := time.Now()
	if err := m.Chat(context.Background(), "real", model, []Message{{Role: "user", Content: "Say hello in five words."}}, nil, Notices{}, func(d string) error {
		reply.WriteString(d)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := m.GPUStatus(); got != "auto" {
		t.Fatalf("GPU status = %q, want auto (no CPU fallback)", got)
	}
	m.mu.Lock()
	pid := m.active.pid()
	m.mu.Unlock()
	sample, err := (&hardware.NVIDIASampler{}).Sample(context.Background())
	if err != nil {
		t.Fatalf("nvidia sample: %v", err)
	}
	var used uint64
	for _, p := range sample.Processes {
		if p.PID == pid {
			used = p.VRAMBytes
		}
	}
	if used == 0 {
		t.Fatalf("llama-server pid %d holds no GPU memory", pid)
	}
	t.Logf("reply %q in %s; llama-server holds %d MiB VRAM", reply.String(), time.Since(start).Round(time.Millisecond), used>>20)
}
