//go:build !windows

package supervisor

import "github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"

// chainStageLauncher is only needed on Windows: elsewhere the daemon starts a
// chain stage itself (Linux Landlock/seccomp, or unsupported on macOS).
func chainStageLauncher() func(stagebroker.ChainSpec) (stagebroker.Helper, error) {
	return nil
}

// EnsureChainStageObjectNamespace is only needed on Windows.
func EnsureChainStageObjectNamespace() error { return nil }
