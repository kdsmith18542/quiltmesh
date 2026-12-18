//go:build linux

package hardware

import "os"

func readMeminfo(p *Profile) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	parseMeminfo(string(raw), p)
}
