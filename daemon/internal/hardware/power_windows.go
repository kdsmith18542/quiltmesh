//go:build windows

package hardware

import "unsafe"

type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

var procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")

// powerFor reports whether Windows reports running on battery (and a battery
// is present, so desktops are never on battery).
func powerFor() (onBattery, known bool) {
	var s systemPowerStatus
	r1, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&s)))
	if r1 == 0 || s.ACLineStatus == 255 {
		return false, false
	}
	return s.BatteryFlag&128 == 0 && s.ACLineStatus == 0, true
}
