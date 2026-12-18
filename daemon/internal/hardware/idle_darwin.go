//go:build darwin

package hardware

import (
	"context"
	"os/exec"
	"regexp"
	"strconv"
	"time"
)

func idleFor() (time.Duration, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ioreg", "-c", "IOHIDSystem").Output()
	if err != nil {
		return 0, false
	}
	return parseIoregIdle(string(out))
}

var ioregIdleRE = regexp.MustCompile(`"HIDIdleTime"\s*=\s*(\d+)`)

func parseIoregIdle(out string) (time.Duration, bool) {
	m := ioregIdleRE.FindStringSubmatch(out)
	if len(m) != 2 {
		return 0, false
	}
	ns, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(ns), true
}
