//go:build !linux && !windows

package hardware

func noGPUPlatform() bool { return false }
