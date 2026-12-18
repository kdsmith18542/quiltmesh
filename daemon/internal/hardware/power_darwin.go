//go:build darwin

package hardware

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// OnBattery reports whether macOS is running from battery power.
func OnBattery() bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "pmset", "-g", "batt").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "Battery Power")
}
