//go:build linux

package hardware

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// linuxUserHZ is the kernel USER_HZ exposed by /proc/<pid>/stat on the
// Linux architectures supported by Quiltmesh (x86_64/arm64).
const linuxUserHZ = 100

func parseProcStatCPUTime(raw string) (time.Duration, bool) {
	// comm (field 2) can contain spaces and parentheses; fields after the
	// last ')' are stable whitespace-separated columns starting at state.
	end := strings.LastIndexByte(raw, ')')
	if end < 0 || end+1 >= len(raw) {
		return 0, false
	}
	fields := strings.Fields(raw[end+1:])
	// fields[0] is state (field 3), so utime (14) is fields[11] and stime
	// (15) is fields[12].
	if len(fields) < 13 {
		return 0, false
	}
	utime, err := strconv.ParseUint(fields[11], 10, 64)
	if err != nil {
		return 0, false
	}
	stime, err := strconv.ParseUint(fields[12], 10, 64)
	if err != nil {
		return 0, false
	}
	ticks := utime + stime
	if ticks < utime {
		return 0, false
	}
	return time.Duration(ticks) * (time.Second / linuxUserHZ), true
}

// ProcessCPUTime returns the user+system CPU time consumed by pid's process
// (all threads) so far. ok is false when the process is gone or unreadable.
func ProcessCPUTime(pid int) (time.Duration, bool) {
	if pid <= 0 {
		return 0, false
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	return parseProcStatCPUTime(string(raw))
}
