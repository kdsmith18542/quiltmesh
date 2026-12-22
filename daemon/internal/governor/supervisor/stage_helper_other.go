//go:build !darwin && !windows

package supervisor

import "fmt"

// StartStageHelper is the outside-in confined launch used on Windows and
// macOS. Linux helpers confine themselves (ApplyStageSandbox) instead.
func StartStageHelper(StageHelperSpec) (*StageHelper, error) {
	return nil, fmt.Errorf("%w: parent-applied stage sandbox is only used on Windows and macOS", ErrStageSandboxUnavailable)
}

// VerifyStageConfinement is only meaningful for parent-applied sandboxes.
func VerifyStageConfinement() error {
	return fmt.Errorf("%w: parent-applied stage sandbox is only used on Windows and macOS", ErrStageSandboxUnavailable)
}
