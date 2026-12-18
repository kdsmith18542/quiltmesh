package hardware

import "time"

// IdleThreshold is how long the user must have been idle before idle-only
// seeding may run. The OS checks are best-effort; when idle time cannot be
// determined (headless/CI or an unsupported desktop environment) seeding is
// allowed rather than blocking the feature.
const IdleThreshold = 5 * time.Minute

// IsIdle reports whether the machine has been idle for at least
// IdleThreshold. Unknown idle state is treated as idle.
func IsIdle() bool {
	d, known := idleFor()
	return !known || d >= IdleThreshold
}
