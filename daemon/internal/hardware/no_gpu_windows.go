//go:build windows

package hardware

// noGPUPlatform reads the Windows display adapter registry list and ignores
// Microsoft's basic display/render adapters. A registry read failure is
// unknown, not "no GPU".
func noGPUPlatform() bool {
	adapters, err := windowsDisplayAdapters()
	if err != nil {
		return false
	}
	return !hasRealAdapter(adapters)
}
