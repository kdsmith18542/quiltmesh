//go:build linux

package main

import (
	"fmt"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
)

func applyStageHelperSandbox(enabled, allowGPU bool, dirs, files []string) error {
	if !enabled {
		return nil
	}
	_, err := supervisor.ApplyStageSandbox(supervisor.StageSandboxOptions{
		ReadOnlyDirs:  dirs,
		ReadOnlyFiles: files,
		AllowGPU:      allowGPU,
	})
	if err != nil {
		return fmt.Errorf("stage sandbox unavailable")
	}
	return nil
}
