//go:build windows

package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
)

// startGovernorPipe opens the Windows named-pipe listener the sandboxed
// daemon uses for watchdog IPC. The ACL grants only the current user and the
// daemon AppContainer SID; the bearer token and original envelope still gate
// every request.
func startGovernorPipe() (net.Listener, string, error) {
	sid, err := winpipe.ContainerSID(winpipe.DaemonContainerName)
	if err != nil {
		return nil, "", err
	}
	sddl, err := winpipe.PipeSDDL(sid.String())
	if err != nil {
		return nil, "", err
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, "", err
	}
	name := "quiltmesh-governor-" + hex.EncodeToString(raw[:])
	path := winpipe.GlobalPipePath(name)
	ln, err := winpipe.ListenPipe(path, sddl)
	if err != nil {
		return nil, "", fmt.Errorf("listen %s: %w", path, err)
	}
	return ln, path, nil
}
