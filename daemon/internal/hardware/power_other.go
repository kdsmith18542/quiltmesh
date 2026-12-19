//go:build !linux && !darwin && !windows

package hardware

// powerFor: power state is not read on other systems; they are assumed to
// be on mains power.
func powerFor() (onBattery, known bool) { return false, true }
