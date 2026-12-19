package hardware

import "strings"

// parsePmset reads `pmset -g batt` output (macOS).
func parsePmset(s string) (onBattery, known bool) {
	switch {
	case strings.Contains(s, "'Battery Power'"):
		return true, true
	case strings.Contains(s, "'AC Power'"), strings.Contains(s, "'UPS Power'"):
		return false, true
	}
	return false, false
}
