package main

import (
	"os"
	"os/exec"
	"syscall"
)

// Belt and braces on Linux: the kernel kills the sidecar if the daemon
// dies, even before the sidecar sees EOF on stdin.
// QM_NO_PDEATHSIG=1 turns it off to test the EOF path alone (what
// macOS and Windows rely on).
func setPlatformAttrs(c *exec.Cmd) {
	if os.Getenv("QM_NO_PDEATHSIG") == "1" {
		return
	}
	c.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
