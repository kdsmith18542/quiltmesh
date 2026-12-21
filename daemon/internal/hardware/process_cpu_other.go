//go:build !linux && !windows

package hardware

import "time"

// ProcessCPUTime is only available on Linux and Windows; callers fall back
// to time-based accounting elsewhere.
func ProcessCPUTime(int) (time.Duration, bool) { return 0, false }
