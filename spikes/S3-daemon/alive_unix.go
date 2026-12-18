//go:build !windows

package main

import (
	"os"
	"syscall"
	"time"
)

func waitGone(pid int, max time.Duration) bool {
	end := time.Now().Add(max)
	for time.Now().Before(end) {
		p, err := os.FindProcess(pid)
		if err != nil || p.Signal(syscall.Signal(0)) != nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
