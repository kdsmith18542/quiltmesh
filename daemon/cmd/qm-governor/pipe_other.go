//go:build !windows

package main

import "net"

func startGovernorPipe() (net.Listener, string, error) { return nil, "", nil }
