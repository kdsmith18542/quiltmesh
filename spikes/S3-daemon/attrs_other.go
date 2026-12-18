//go:build !linux

package main

import "os/exec"

// macOS / Windows: the sidecar exits on EOF of its stdin pipe, which the
// OS closes when the daemon dies. (Windows product build: also put the
// sidecar in a Job Object with KILL_ON_JOB_CLOSE — S5.)
func setPlatformAttrs(c *exec.Cmd) {}
