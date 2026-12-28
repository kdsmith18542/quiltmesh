//go:build linux

package hardware

func noGPUPlatform() bool { return noGPUUnder("/") }
