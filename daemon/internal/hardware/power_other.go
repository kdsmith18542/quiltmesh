//go:build !linux && !darwin && !windows

package hardware

// OnBattery is conservative only where the OS exposes power state.
func OnBattery() bool { return false }
