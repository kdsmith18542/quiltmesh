//go:build linux

package stageexec

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestHelperSandboxArgsGatesGPUDeviceAccess(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	graph := write("stage.onnx")
	weight := write("stage.weights.bin")
	executor := write("qm-stage-exec")
	runtime := write("libonnxruntime.so")
	stage := &Stage{
		cfg:     Config{ExecutorPath: executor, OnnxRuntimePath: runtime},
		graph:   File{Path: graph},
		weights: []File{{Path: weight}},
	}
	for _, tc := range []struct {
		provider string
		hasGPU   bool
	}{
		{"", false},
		{ProviderCPU, false},
		{ProviderCUDA, true},
		{ProviderTensorRT, true},
		{ProviderOpenVINO, true},
	} {
		stage.cfg.ExecutionProvider = tc.provider
		args, err := stage.helperSandboxArgs()
		if err != nil {
			t.Fatalf("provider %q: %v", tc.provider, err)
		}
		if got := slices.Contains(args, "-sandbox-gpu"); got != tc.hasGPU {
			t.Fatalf("provider %q: -sandbox-gpu=%v, want %v (args %v)", tc.provider, got, tc.hasGPU, args)
		}
	}
}
