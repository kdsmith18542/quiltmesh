package stageexec

import (
	"os"
	"path/filepath"
)

// sandboxPaths returns the absolute read-only allowlist for the helper: the
// ONNX Runtime directory (if pinned), the verified stage graph/weight files
// and the executor path.
func (s *Stage) sandboxPaths() (runtimeDirs, stageFiles []string, executor string, err error) {
	if s.cfg.OnnxRuntimePath != "" {
		abs, err := filepath.Abs(s.cfg.OnnxRuntimePath)
		if err != nil {
			return nil, nil, "", ErrInvalidConfig
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, nil, "", ErrInvalidConfig
		}
		if info.IsDir() {
			runtimeDirs = append(runtimeDirs, abs)
		} else {
			runtimeDirs = append(runtimeDirs, filepath.Dir(abs))
		}
	}
	seen := map[string]bool{}
	add := func(path string) error {
		if path == "" {
			return nil
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return ErrInvalidConfig
		}
		if !seen[abs] {
			seen[abs] = true
			stageFiles = append(stageFiles, abs)
		}
		return nil
	}
	if err := add(s.graph.Path); err != nil {
		return nil, nil, "", err
	}
	for _, w := range s.weights {
		if err := add(w.Path); err != nil {
			return nil, nil, "", err
		}
	}
	if s.cfg.ExecutorPath != "" {
		if executor, err = filepath.Abs(s.cfg.ExecutorPath); err != nil {
			return nil, nil, "", ErrInvalidConfig
		}
	}
	return runtimeDirs, stageFiles, executor, nil
}
