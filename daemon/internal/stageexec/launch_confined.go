//go:build windows || darwin

package stageexec

import (
	"os"
	"path/filepath"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
)

const brokerSpawnTimeout = 30 * time.Second

// launchHelper starts qm-stage-exec confined from outside. Under the
// governor (stage broker endpoint inherited) the unconfined supervisor
// launches it, because Seatbelt cannot nest and an AppContainer process
// cannot start a tighter container. An unsupervised daemon launches it
// itself. There is no unconfined fallback: any failure refuses the stage.
func (s *Stage) launchHelper() (*launchedHelper, error) {
	runtimeDirs, stageFiles, executor, err := s.sandboxPaths()
	if err != nil {
		return nil, ErrInvalidConfig
	}
	gpu := IsAcceleratorProvider(s.cfg.ExecutionProvider)
	if client, ok, err := stagebroker.FromEnv(); ok {
		if err != nil {
			return nil, ErrExecutor
		}
		ort := ""
		if s.cfg.OnnxRuntimePath != "" {
			if ort, err = filepath.Abs(s.cfg.OnnxRuntimePath); err != nil {
				return nil, ErrInvalidConfig
			}
		}
		rh, err := client.Spawn(stagebroker.SpawnRequest{OnnxRuntime: ort, ReadOnlyFiles: stageFiles, GPU: gpu}, brokerSpawnTimeout)
		if err != nil {
			return nil, ErrExecutor
		}
		return &launchedHelper{stdin: rh.Stdin, stdout: rh.Stdout, pid: rh.PID, done: rh.Done(), kill: rh.Kill}, nil
	}
	args := []string{"-sandbox"}
	if gpu {
		args = append(args, "-sandbox-gpu")
	}
	if s.cfg.OnnxRuntimePath != "" {
		args = append(args, "-onnxruntime", s.cfg.OnnxRuntimePath)
	}
	h, err := supervisor.StartStageHelper(supervisor.StageHelperSpec{
		Executor:      executor,
		Args:          args,
		ReadOnlyDirs:  runtimeDirs,
		ReadOnlyFiles: stageFiles,
		AllowGPU:      gpu,
		Env:           os.Environ(),
	})
	if err != nil {
		return nil, ErrExecutor
	}
	return &launchedHelper{
		stdin: h.Stdin, stdout: h.Stdout, pid: h.PID(), done: h.Done(),
		kill: func() {
			h.Kill()
			h.CloseFiles()
		},
		cpu: h.CPUTime,
	}, nil
}
