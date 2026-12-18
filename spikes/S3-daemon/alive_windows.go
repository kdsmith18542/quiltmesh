//go:build windows

package main

import (
	"os"
	"time"
)

func waitGone(pid int, max time.Duration) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return true // already gone
	}
	done := make(chan struct{})
	go func() { _, _ = p.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(max):
		_ = p.Kill()
		return false
	}
}
