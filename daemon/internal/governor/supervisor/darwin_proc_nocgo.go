//go:build darwin && !cgo

package supervisor

import "time"

// Without cgo/libproc the watchdog cannot measure process memory/CPU, so the
// macOS adapter reports the watchdog layer unavailable (degraded) while the
// Seatbelt profile and QoS still apply.
const procMetricsAvailable = false

func procUsage(pid int) (time.Duration, uint64, bool) { return 0, 0, false }
func procParents() map[int]int                        { return nil }
func procExePath(pid int) string                      { return "" }
