//go:build !linux && !darwin && !windows

package hardware

func detectMetered() MeteredState { return MeteredNo }
