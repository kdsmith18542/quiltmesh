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
	ns := kernel.Nanoseconds() + user.Nanoseconds()
	if ns < 0 {
		return 0, false
	}
	return time.Duration(ns), true
}
