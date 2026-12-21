//go:build linux

package stageexec

import (
	"os"
	"path/filepath"
)

// helperSandboxArgs returns the flags that make qm-stage-exec confine itself
// to read-only access for its stage files, ONNX Runtime library and system
// runtime, with no network, writes or child process execution.
func (s *Stage) helperSandboxArgs() ([]string, error) {
	args := []string{"-sandbox"}
	dirs := make([]string, 0, 2)
	if s.cfg.OnnxRuntimePath != "" {
		abs, err := filepath.Abs(s.cfg.OnnxRuntimePath)
		if err != nil {
			return nil, ErrInvalidConfig
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, ErrInvalidConfig
		}
		if info.IsDir() {
			dirs = append(dirs, abs)
		} else {
			dirs = append(dirs, filepath.Dir(abs))
		}
	}
	files := make([]string, 0, 2+len(s.weights))
	seen := map[string]bool{}
	addFile := func(path string) error {
		if path == "" {
			return nil
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return ErrInvalidConfig
		}
		if !seen[abs] {
			seen[abs] = true
			files = append(files, abs)
		}
		return nil
	}
	if err := addFile(s.graph.Path); err != nil {
		return nil, err
	}
	for _, w := range s.weights {
		if err := addFile(w.Path); err != nil {
			return nil, err
		}
	}
	if err := addFile(s.cfg.ExecutorPath); err != nil {
		return nil, err
	}
	for _, d := range dirs {
		args = append(args, "-sandbox-ro-dir", d)
	}
	for _, f := range files {
		args = append(args, "-sandbox-ro-file", f)
	}
	switch s.cfg.ExecutionProvider {
	case ProviderCUDA, ProviderTensorRT, ProviderOpenVINO:
		// Accelerator provider libraries open host GPU device nodes; keep
		// the device allowlist gated on the explicitly requested provider.
		args = append(args, "-sandbox-gpu")
	}
	return args, nil
}
