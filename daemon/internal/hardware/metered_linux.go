//go:build linux

package hardware

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

func detectMetered() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", "GENERAL.STATE,GENERAL.METERED", "device", "show").Output()
	if err != nil {
		return false
	}
	return parseNmcliMetered(string(out))
}

func parseNmcliMetered(out string) bool {
	state, metered := "", ""
	flush := func() bool {
		lower := strings.ToLower(state)
		connected := strings.HasPrefix(strings.TrimSpace(state), "100") || strings.Contains(lower, "(connected)")
		matched := connected && strings.EqualFold(metered, "yes")
		state, metered = "", ""
		return matched
	}
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "GENERAL.STATE:"):
			if state != "" || metered != "" {
				if flush() {
					return true
				}
			}
			state = strings.TrimSpace(strings.TrimPrefix(line, "GENERAL.STATE:"))
		case strings.HasPrefix(line, "GENERAL.METERED:"):
			metered = strings.TrimSpace(strings.TrimPrefix(line, "GENERAL.METERED:"))
		}
		if state != "" && metered != "" {
			if flush() {
				return true
			}
		}
	}
	return flush()
}
