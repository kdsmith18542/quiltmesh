//go:build !windows

package localexec

import (
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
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
	if strings.HasPrefix(endpoint, fdPrefix) {
		conn, err := connFromFD(addr)
		if err != nil {
			return nil, err
		}
		return &connListener{conn: conn, closed: make(chan struct{})}, nil
	}
	if !strings.HasPrefix(endpoint, unixPrefix) {
		return nil, errors.New("localexec: only unix: or fd: endpoints are supported on this platform")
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
	if kind == "fd" {
		return connFromFD(addr)
	}
	if kind != "unix" {
		return nil, errors.New("localexec: only unix:, fd: or pipe: endpoints are supported on this platform")
	}
	return net.DialTimeout("unix", addr, 5*time.Second)
}

type connListener struct {
	conn      net.Conn
	mu        sync.Mutex
	accepted  bool
	closed    chan struct{}
	closeOnce sync.Once
}

func (l *connListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if !l.accepted {
		select {
		case <-l.closed:
			l.mu.Unlock()
			return nil, net.ErrClosed
		default:
		}
		l.accepted = true
		c := l.conn
		l.mu.Unlock()
		return c, nil
	}
	l.mu.Unlock()
	<-l.closed
	return nil, net.ErrClosed
}

func (l *connListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.closed)
		_ = l.conn.Close()
	})
	return nil
}

func (l *connListener) Addr() net.Addr { return l.conn.LocalAddr() }

func connFromFD(addr string) (net.Conn, error) {
	n, err := strconv.Atoi(strings.TrimSpace(addr))
	if err != nil || n < 3 {
		return nil, errors.New("localexec: invalid fd endpoint")
	}
	f := os.NewFile(uintptr(n), "localexec-fd")
	if f == nil {
		return nil, errors.New("localexec: invalid fd")
	}
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	return conn, nil
}
