//go:build !windows

package localexec

import (
	"errors"
	"net"
	"os"
	"strings"
	"time"
)

type unixListener struct {
	net.Listener
	path string
}

func (l *unixListener) Close() error {
	err := l.Listener.Close()
	if l.path != "" {
		_ = os.Remove(l.path)
	}
	return err
}

func listenEndpoint(endpoint, addr string) (net.Listener, error) {
	if !strings.HasPrefix(endpoint, unixPrefix) {
		return nil, errors.New("localexec: only unix: endpoints are supported on this platform")
	}
	_ = os.Remove(addr)
	ln, err := net.Listen("unix", addr)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(addr, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(addr)
		return nil, err
	}
	return &unixListener{Listener: ln, path: addr}, nil
}

func dialEndpoint(endpoint string) (net.Conn, error) {
	kind, addr, err := splitEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if kind != "unix" {
		return nil, errors.New("localexec: only unix: endpoints are supported on this platform")
	}
	return net.DialTimeout("unix", addr, 5*time.Second)
}
