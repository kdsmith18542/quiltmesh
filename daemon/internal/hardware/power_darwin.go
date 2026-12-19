//go:build darwin

package hardware

import (
	"context"
	"os/exec"
	"time"
)

// powerFor asks pmset. Inside the daemon's sandbox pmset cannot run, so
// the answer is unknown there and the supervisor must report it.
func powerFor() (onBattery, known bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "pmset", "-g", "batt").Output()
	if err != nil {
		return false, false
	}
	return parsePmset(string(out))
}
