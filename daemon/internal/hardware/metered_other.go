//go:build !linux && !darwin && !windows

package hardware

func detectMetered() bool { return false }
