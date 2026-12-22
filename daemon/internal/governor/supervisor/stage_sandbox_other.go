//go:build !linux

package supervisor

import "fmt"

// ApplyStageSandbox is the Linux self-sandbox. On Windows and macOS the
// parent confines qm-stage-exec from outside (StartStageHelper) and the
// helper only checks the result (VerifyStageConfinement).
func ApplyStageSandbox(StageSandboxOptions) (Report, error) {
	return Report{}, fmt.Errorf("%w: self-applied stage sandbox is Linux-only", ErrStageSandboxUnavailable)
}

// StageSandboxSupported reports whether the Linux self-sandbox exists.
func StageSandboxSupported() bool { return false }
