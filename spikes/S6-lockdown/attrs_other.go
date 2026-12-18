//go:build !linux

package main

import "os/exec"

func setPlatformAttrs(c *exec.Cmd) {}
