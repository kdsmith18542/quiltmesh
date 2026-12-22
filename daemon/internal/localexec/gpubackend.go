package localexec

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// GPUBackendEnv names the llama.cpp variable that loads one extra backend
// library. The GPU backend ships in a gpu/ folder beside llama-server, not in
// its own folder, so it loads only when asked for: a CPU retry after a GPU
// failure never touches the GPU driver.
const GPUBackendEnv = "GGML_BACKEND_PATH"

// GPUBackendBeside returns the GPU backend library shipped beside the
// llama-server executable (gpu/ggml-vulkan.dll on Windows,
// gpu/libggml-vulkan.so elsewhere), or "" when none is shipped.
func GPUBackendBeside(execPath string) string {
	if execPath == "" {
		return ""
	}
	name := "libggml-vulkan.so"
	if runtime.GOOS == "windows" {
		name = "ggml-vulkan.dll"
	}
	p := filepath.Join(filepath.Dir(execPath), "gpu", name)
	if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
		return p
	}
	return ""
}

// WithGPUBackend returns env with any inherited GPU backend setting removed
// and, when gpu is true and a backend is shipped beside execPath, set to it.
func WithGPUBackend(env []string, execPath string, gpu bool) []string {
	prefix := GPUBackendEnv + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	if gpu {
		if backend := GPUBackendBeside(execPath); backend != "" {
			out = append(out, prefix+backend)
		}
	}
	return out
}
