//go:build windows

package hardware

import (
	"time"

	"golang.org/x/sys/windows"
)

// ProcessCPUTime returns the user+system CPU time consumed by pid so far.
// ok is false when the process is gone or unreadable.
func ProcessCPUTime(pid int) (time.Duration, bool) {
	if pid <= 0 {
		return 0, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(h)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, false
	}
	return FiletimeDuration(kernel) + FiletimeDuration(user), true
}

// FiletimeDuration converts a FILETIME holding a duration (100 ns ticks,
// as GetProcessTimes reports kernel/user time) to a time.Duration.
// windows.Filetime.Nanoseconds is for time points: it subtracts the
// 1601->1970 epoch offset and would make every duration negative.
func FiletimeDuration(ft windows.Filetime) time.Duration {
	ticks := int64(ft.HighDateTime)<<32 | int64(ft.LowDateTime)
	if ticks < 0 {
		return 0
	}
	return time.Duration(ticks) * 100
}
