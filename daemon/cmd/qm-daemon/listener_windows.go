//go:build windows

package main

import (
	"fmt"
	"net"
	"os"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
)

func listenDaemonAPI(addr, apiPipe string) (*apiEndpoint, error) {
	if apiPipe == "" {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("listen %s: %w", addr, err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		return &apiEndpoint{
			ln:           ln,
			url:          fmt.Sprintf("http://127.0.0.1:%d", port),
			allowedHosts: []string{fmt.Sprintf("127.0.0.1:%d", port), fmt.Sprintf("localhost:%d", port)},
		}, nil
	}
	name, err := winpipe.ValidatePipeName(apiPipe)
	if err != nil {
		return nil, err
	}
	containerSID := os.Getenv("QUILTMESH_APPCONTAINER_SID")
	fullPath := winpipe.GlobalPipePath(name)
	outsidePath := fullPath
	if containerSID != "" {
		fullPath = winpipe.InsideContainerPipePath(name)
		session, err := winpipe.SessionID()
		if err != nil {
			return nil, fmt.Errorf("named pipe session: %w", err)
		}
		outsidePath = winpipe.OutsideContainerPipePath(session, containerSID, name)
	}
	sddl, err := winpipe.PipeSDDL(containerSID)
	if err != nil {
		return nil, fmt.Errorf("named pipe ACL: %w", err)
	}
	ln, err := winpipe.ListenPipe(fullPath, sddl)
	if err != nil {
		return nil, fmt.Errorf("listen named pipe %s: %w", fullPath, err)
	}
	// Host checks still reject non-loopback Host headers; the allowlist uses
	// loopback wildcards because Tauri's loopback-to-pipe bridge picks its
	// own ephemeral local port. Origin and bearer-token checks are unchanged.
	return &apiEndpoint{
		ln:           ln,
		pipe:         outsidePath,
		allowedHosts: []string{"127.0.0.1:*", "localhost:*", "127.0.0.1", "localhost"},
	}, nil
}
