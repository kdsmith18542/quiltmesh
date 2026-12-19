//go:build linux || darwin

// Package privacy provides process-level data-protection helpers.
package privacy

import "syscall"

// DisableCoreDumps sets RLIMIT_CORE to zero (soft and hard) so this process
// and children such as llama-server and the transfer sidecar cannot write
// prompt-bearing memory into core files. It is best effort: callers should
// report an error without prompt content.
func DisableCoreDumps() error {
	return syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0})
}
