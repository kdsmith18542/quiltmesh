package supervisor

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
)

// stageBrokerConfig derives the governor's stage broker policy from the
// daemon launch config: the broker runs only the configured qm-stage-exec
// and grants helpers only paths the sandboxed daemon itself may read (its
// state directory and read-only dirs/files) plus the stage ONNX Runtime.
// ok is false when no stage executor is configured.
func stageBrokerConfig(cfg Config) (stagebroker.ServerConfig, bool) {
	exe := strings.TrimSpace(cfg.StageExecutorPath)
	if exe == "" {
		return stagebroker.ServerConfig{}, false
	}
	if st, err := os.Stat(exe); err != nil || !st.Mode().IsRegular() {
		return stagebroker.ServerConfig{}, false
	}
	roots := []string{cfg.DaemonStateDir}
	roots = append(roots, cfg.ExtraReadOnly...)
	roots = append(roots, cfg.ExecDirs...)
	files := append([]string(nil), cfg.ExtraROFiles...)
	if rt := strings.TrimSpace(cfg.StageOnnxRuntime); rt != "" {
		if st, err := os.Stat(rt); err == nil && st.IsDir() {
			roots = append(roots, rt)
		} else {
			files = append(files, rt)
			roots = append(roots, filepath.Dir(rt))
		}
	}
	return stagebroker.ServerConfig{
		Executor:     exe,
		AllowedRoots: uniqueStrings(roots),
		AllowedFiles: uniqueStrings(files),
		Launch: func(spec stagebroker.Spec) (stagebroker.Helper, error) {
			h, err := StartStageHelper(StageHelperSpec{
				Executor:      spec.Executor,
				Args:          spec.Args,
				ReadOnlyDirs:  spec.ReadOnlyDirs,
				ReadOnlyFiles: spec.ReadOnlyFiles,
				AllowGPU:      spec.AllowGPU,
				MemoryBytes:   spec.MemoryBytes,
				ParentJob:     spec.ParentJob,
				Env:           spec.Env,
			})
			if err != nil {
				return nil, err
			}
			return h, nil
		},
	}, true
}

// pidSet collects broker-launched helper PIDs for the macOS watchdog.
type pidSet struct {
	mu   sync.Mutex
	pids []int
}

func (s *pidSet) add(pid int) {
	if s == nil || pid <= 0 {
		return
	}
	s.mu.Lock()
	s.pids = append(s.pids, pid)
	s.mu.Unlock()
}

func (s *pidSet) drain() []int {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.pids
	s.pids = nil
	return out
}
