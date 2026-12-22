//go:build windows || darwin

package main

import (
	"fmt"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
)

// applyStageHelperSandbox on Windows/macOS cannot confine the running
// process (no self-applied AppContainer; Seatbelt applied by the launcher).
// With -sandbox the parent (daemon or governor broker) has already
// confined the helper; the helper verifies that before reading any request
// and exits if it is running unconfined.
func applyStageHelperSandbox(enabled, _ bool, _, _ []string) error {
	if !enabled {
		return nil
	}
	if err := supervisor.VerifyStageConfinement(); err != nil {
		return fmt.Errorf("stage sandbox unavailable")
	}
	return nil
}
