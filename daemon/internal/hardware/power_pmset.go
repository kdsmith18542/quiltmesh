package hardware

import "strings"

// parsePmset reads `pmset -g batt` output (macOS). UPS power counts as
// battery power so donation fails closed on a battery-backed UPS.
func parsePmset(s string) (onBattery, known bool) {
	switch {
	case strings.Contains(s, "'Battery Power'"), strings.Contains(s, "'UPS Power'"):
		return true, true
	case strings.Contains(s, "'AC Power'"):
		return false, true
	}
	return false, false
}
