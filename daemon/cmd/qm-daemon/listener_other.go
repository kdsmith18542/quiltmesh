//go:build !windows

package main

import (
	"errors"
	"fmt"
	"net"
)

func listenDaemonAPI(addr, apiPipe string) (*apiEndpoint, error) {
	if apiPipe != "" {
		return nil, errors.New("-api-pipe is only supported on Windows")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", addr, err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	return &apiEndpoint{
		ln:           ln,
		url:          url,
		allowedHosts: []string{fmt.Sprintf("127.0.0.1:%d", port), fmt.Sprintf("localhost:%d", port)},
	}, nil
}
