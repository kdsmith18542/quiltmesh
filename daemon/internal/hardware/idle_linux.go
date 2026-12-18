//go:build linux

package hardware

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func idleFor() (time.Duration, bool) {
	if os.Getenv("DISPLAY") != "" {
		if path, err := exec.LookPath("xprintidle"); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			out, err := exec.CommandContext(ctx, path).Output()
			cancel()
			if err == nil {
				if d, ok := parseXprintidle(string(out)); ok {
					return d, true
				}
			}
		}
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
		out, err := exec.CommandContext(ctx, "gdbus", "call", "--session",
			"--dest", "org.gnome.Mutter.IdleMonitor",
			"--object-path", "/org/gnome/Mutter/IdleMonitor/Core",
			"--method", "org.gnome.Mutter.IdleMonitor.GetIdletime").Output()
		cancel()
		if err == nil {
			if d, ok := parseGdbusIdle(string(out)); ok {
				return d, true
			}
		}
	}
	return 0, false
}

func parseXprintidle(out string) (time.Duration, bool) {
	ms, err := strconv.ParseUint(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

var gdbusIdleRE = regexp.MustCompile(`uint64\s+(\d+)`)

func parseGdbusIdle(out string) (time.Duration, bool) {
	m := gdbusIdleRE.FindStringSubmatch(out)
	if len(m) != 2 {
		return 0, false
	}
	ms, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}
