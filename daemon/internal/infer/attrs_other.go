//go:build !linux

package infer

import "os/exec"

func setProcAttrs(*exec.Cmd) {}
