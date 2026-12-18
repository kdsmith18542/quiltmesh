package main

import (
	"os/exec"
	"syscall"
)

func setPlatformAttrs(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
