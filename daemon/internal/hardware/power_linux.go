//go:build linux

package hardware

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// powerFor reports whether any system battery is currently discharging.
// Systems without a battery (desktops, CI runners) are never on battery;
// an unreadable power-supply directory or battery status is unknown.
func powerFor() (onBattery, known bool) {
	return powerIn("/sys/class/power_supply")
}

func onBatteryIn(root string) bool {
	b, _ := powerIn(root)
	return b
}

func powerIn(root string) (onBattery, known bool) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return false, true
	}
	if err != nil {
		return false, false
	}
	for _, entry := range entries {
		dir := filepath.Join(root, entry.Name())
		typ, err := os.ReadFile(filepath.Join(dir, "type"))
		if err != nil {
			// Can't tell whether this entry is a battery: fail closed.
			return false, false
		}
		if strings.TrimSpace(string(typ)) != "Battery" {
			continue
		}
		status, err := os.ReadFile(filepath.Join(dir, "status"))
		if err != nil {
			return false, false
		}
		switch strings.ToLower(strings.TrimSpace(string(status))) {
		case "discharging":
			return true, true
		case "charging", "not charging", "full":
			continue
		default:
			// Unknown or unexpected battery state: fail closed.
			return false, false
		}
	}
	return false, true
}
