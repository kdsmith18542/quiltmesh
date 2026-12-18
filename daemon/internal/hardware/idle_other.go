//go:build !linux && !darwin && !windows

package hardware

import "time"

func idleFor() (time.Duration, bool) { return 0, false }
