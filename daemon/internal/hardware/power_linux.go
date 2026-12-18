//go:build linux

package hardware

import (
	"os"
	"path/filepath"
	"strings"
)

// OnBattery reports whether any system battery is currently discharging.
// Systems without a battery (desktops, CI runners) return false.
func OnBattery() bool {
	return onBatteryIn("/sys/class/power_supply")
}

func onBatteryIn(root string) bool {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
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
			return true
		}
	}
	return false
}
