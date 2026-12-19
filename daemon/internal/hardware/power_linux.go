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
// an unreadable power-supply directory is unknown.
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
		if err != nil || strings.TrimSpace(string(typ)) != "Battery" {
			continue
		}
		status, err := os.ReadFile(filepath.Join(dir, "status"))
		if err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(string(status)), "Discharging") {
			return true, true
		}
	}
	return false, true
}
