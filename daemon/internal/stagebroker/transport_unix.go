//go:build !windows

package stagebroker

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// unixTransport frames messages over a Unix stream socket and attaches
// stdio files as SCM_RIGHTS on the frame's first byte.
type unixTransport struct {
	conn    *net.UnixConn
	writeMu sync.Mutex
}

func newUnixTransport(conn *net.UnixConn) *unixTransport { return &unixTransport{conn: conn} }

func (t *unixTransport) send(msg *wireMsg, files []*os.File) error {
	frame, err := encodeFrame(msg)
	if err != nil {
		return err
	}
	var oob []byte
	if len(files) > 0 {
		fds := make([]int, len(files))
		for i, f := range files {
			fds[i] = int(f.Fd())
		}
		oob = syscall.UnixRights(fds...)
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	n, _, err := t.conn.WriteMsgUnix(frame, oob, nil)
	if err != nil {
		return err
	}
	for n < len(frame) {
		m, err := t.conn.Write(frame[n:])
		if err != nil {
			return err
		}
		n += m
	}
	return nil
}

func (t *unixTransport) readFull(buf []byte, files *[]*os.File) error {
	oob := make([]byte, syscall.CmsgSpace(4*8))
	got := 0
	for got < len(buf) {
		n, oobn, _, _, err := t.conn.ReadMsgUnix(buf[got:], oob)
		if oobn > 0 {
			rights, perr := parseRights(oob[:oobn])
			*files = append(*files, rights...)
			if perr != nil {
				return perr
			}
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("stagebroker: connection closed")
		}
		got += n
	}
	return nil
}

func parseRights(oob []byte) ([]*os.File, error) {
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var out []*os.File
	for i := range msgs {
		fds, err := syscall.ParseUnixRights(&msgs[i])
		if err != nil {
			continue
		}
		for _, fd := range fds {
			syscall.CloseOnExec(fd)
			out = append(out, os.NewFile(uintptr(fd), "stage-helper-stdio"))
		}
	}
	return out, nil
}

func (t *unixTransport) recv() (*wireMsg, []*os.File, error) {
	var files []*os.File
	var hdr [4]byte
	if err := t.readFull(hdr[:], &files); err != nil {
		closeFiles(files)
		return nil, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > maxFrame {
		closeFiles(files)
		return nil, nil, fmt.Errorf("stagebroker: bad frame length")
	}
	body := make([]byte, n)
	if err := t.readFull(body, &files); err != nil {
		closeFiles(files)
		return nil, nil, err
	}
	msg, err := decodeFrameBody(n, bytes.NewReader(body))
	if err != nil {
		closeFiles(files)
		return nil, nil, err
	}
	return msg, files, nil
}

func (t *unixTransport) close() error { return t.conn.Close() }

// NewSocketPair returns the broker end and the daemon end (to pass as an
// inherited file) of a new broker connection.
func NewSocketPair() (broker *os.File, daemon *os.File, err error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	return os.NewFile(uintptr(fds[0]), "stage-broker"), os.NewFile(uintptr(fds[1]), "stage-broker-daemon"), nil
}

func unixConnFromFile(f *os.File) (*net.UnixConn, error) {
	c, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	uc, ok := c.(*net.UnixConn)
	if !ok {
		_ = c.Close()
		return nil, errors.New("stagebroker: endpoint is not a Unix socket")
	}
	return uc, nil
}

// Serve runs the broker on its socketpair end until the daemon disconnects.
func Serve(brokerEnd *os.File, cfg ServerConfig) error {
	uc, err := unixConnFromFile(brokerEnd)
	if err != nil {
		return err
	}
	return serve(newUnixTransport(uc), cfg)
}

// Endpoint formats the EnvVar value for an inherited daemon fd number.
func Endpoint(fd int) string { return "fd:" + strconv.Itoa(fd) }

func dialEndpoint(endpoint string) (transport, error) {
	if !strings.HasPrefix(endpoint, "fd:") {
		return nil, fmt.Errorf("stagebroker: unsupported endpoint")
	}
	n, err := strconv.Atoi(strings.TrimPrefix(endpoint, "fd:"))
	if err != nil || n < 3 {
		return nil, fmt.Errorf("stagebroker: invalid fd endpoint")
	}
	f := os.NewFile(uintptr(n), "stage-broker")
	if f == nil {
		return nil, fmt.Errorf("stagebroker: invalid fd")
	}
	uc, err := unixConnFromFile(f)
	if err != nil {
		return nil, err
	}
	return newUnixTransport(uc), nil
}
