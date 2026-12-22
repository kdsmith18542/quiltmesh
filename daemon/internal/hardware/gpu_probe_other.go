//go:build !windows

package hardware

import "os/exec"

func detectPlatformGPU() (string, float64) { return "", 0 }

func nvidiaSMIPath() string {
	if p, err := exec.LookPath("nvidia-smi"); err == nil {
		return p
	}
	return ""
}

func hideWindow(*exec.Cmd) {}
