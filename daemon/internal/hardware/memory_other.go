//go:build !linux && !darwin && !windows

package hardware

func readMeminfo(p *Profile) {}
