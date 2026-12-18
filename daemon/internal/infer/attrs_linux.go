//go:build linux

package infer

import (
	"os/exec"
	"syscall"
)

// setProcAttrs asks the kernel to kill the executor if its daemon parent dies.
func setProcAttrs(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
