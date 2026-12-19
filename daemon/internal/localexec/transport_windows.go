//go:build windows

package localexec

import (
	"errors"
	"net"
	"os"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
)

func listenEndpoint(endpoint, addr string) (net.Listener, error) {
	if !strings.HasPrefix(endpoint, pipePrefix) {
		return nil, errors.New("localexec: only pipe: endpoints are supported on Windows")
	}
	sddl, err := winpipe.PipeSDDL(os.Getenv("QUILTMESH_APPCONTAINER_SID"))
	if err != nil {
		return nil, err
	}
	return winpipe.ListenPipe(addr, sddl)
}

func dialEndpoint(endpoint string) (net.Conn, error) {
	kind, addr, err := splitEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if kind != "pipe" {
		return nil, errors.New("localexec: only pipe: endpoints are supported on Windows")
	}
	return winpipe.DialPipe(addr, 5*time.Second)
}
