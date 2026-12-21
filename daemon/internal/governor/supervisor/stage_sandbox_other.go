//go:build !linux

package supervisor

import "fmt"

// ApplyStageSandbox is implemented as a tighter self-sandbox on Linux. On
// other platforms qm-stage-exec runs as a child of the already-supervised
// daemon (Windows AppContainer / macOS Seatbelt) and a separate tighter
// wrapper is not implemented yet; callers requesting it fail closed.
func ApplyStageSandbox(StageSandboxOptions) (Report, error) {
	return Report{}, fmt.Errorf("%w: tighter stage helper sandbox is only implemented on Linux", ErrStageSandboxUnavailable)
}

// StageSandboxSupported reports whether the tighter stage sandbox exists.
func StageSandboxSupported() bool { return false }
