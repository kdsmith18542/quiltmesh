//go:build windows

package stagebroker

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

// pipeTransport frames messages over a pair of anonymous pipes. The broker
// side duplicates helper stdio handles straight into the daemon process
// (target) and sends their values; the daemon side wraps them as files.
type pipeTransport struct {
	r       *os.File
	w       *os.File
	writeMu sync.Mutex
	target  func() windows.Handle // broker side only
}

func (t *pipeTransport) send(msg *wireMsg, files []*os.File) error {
	if len(files) > 0 {
		if t.target == nil {
			return fmt.Errorf("stagebroker: cannot send handles from this side")
		}
		proc := t.target()
		if proc == 0 {
			return fmt.Errorf("stagebroker: daemon process unavailable")
		}
		msg.Handles = msg.Handles[:0]
		for _, f := range files {
			var out windows.Handle
			if err := windows.DuplicateHandle(windows.CurrentProcess(), windows.Handle(f.Fd()), proc, &out, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
				return fmt.Errorf("stagebroker: DuplicateHandle: %w", err)
			}
			msg.Handles = append(msg.Handles, uint64(out))
		}
	}
	frame, err := encodeFrame(msg)
	if err != nil {
		return err
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	_, err = t.w.Write(frame)
	return err
}

func (t *pipeTransport) recv() (*wireMsg, []*os.File, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(t.r, hdr[:]); err != nil {
		return nil, nil, err
	}
	msg, err := decodeFrameBody(binary.BigEndian.Uint32(hdr[:]), t.r)
	if err != nil {
		return nil, nil, err
	}
	var files []*os.File
	if t.target == nil {
		// Daemon side: handle values were duplicated into this process.
		for _, h := range msg.Handles {
			files = append(files, os.NewFile(uintptr(h), "stage-helper-stdio"))
		}
	}
	msg.Handles = nil
	return msg, files, nil
}

func (t *pipeTransport) close() error {
	_ = t.r.Close()
	return t.w.Close()
}

// BrokerPipes holds both ends of a new broker connection. DaemonRead and
// DaemonWrite are inherited by the daemon (see Endpoint); the broker keeps
// the other two.
type BrokerPipes struct {
	BrokerRead, BrokerWrite *os.File
	DaemonRead, DaemonWrite *os.File
}

// NewPipes creates the broker connection pipes.
func NewPipes() (*BrokerPipes, error) {
	dr, bw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	br, dw, err := os.Pipe()
	if err != nil {
		_ = dr.Close()
		_ = bw.Close()
		return nil, err
	}
	return &BrokerPipes{BrokerRead: br, BrokerWrite: bw, DaemonRead: dr, DaemonWrite: dw}, nil
}

// Endpoint formats the EnvVar value for the daemon's inherited handles.
func (p *BrokerPipes) Endpoint() string {
	return "handles:" + strconv.FormatUint(uint64(p.DaemonRead.Fd()), 10) + "," + strconv.FormatUint(uint64(p.DaemonWrite.Fd()), 10)
}

// Serve runs the broker until the daemon disconnects. target returns the
// daemon process handle (PROCESS_DUP_HANDLE) used to hand over helper stdio.
func Serve(p *BrokerPipes, target func() windows.Handle, cfg ServerConfig) error {
	return serve(&pipeTransport{r: p.BrokerRead, w: p.BrokerWrite, target: target}, cfg)
}

func dialEndpoint(endpoint string) (transport, error) {
	if !strings.HasPrefix(endpoint, "handles:") {
		return nil, fmt.Errorf("stagebroker: unsupported endpoint")
	}
	parts := strings.Split(strings.TrimPrefix(endpoint, "handles:"), ",")
	if len(parts) != 2 {
		return nil, fmt.Errorf("stagebroker: invalid handle endpoint")
	}
	r, err1 := strconv.ParseUint(parts[0], 10, 64)
	w, err2 := strconv.ParseUint(parts[1], 10, 64)
	if err1 != nil || err2 != nil || r == 0 || w == 0 {
		return nil, fmt.Errorf("stagebroker: invalid handle endpoint")
	}
	// Do not let later child processes inherit the broker channel.
	_ = windows.SetHandleInformation(windows.Handle(r), windows.HANDLE_FLAG_INHERIT, 0)
	_ = windows.SetHandleInformation(windows.Handle(w), windows.HANDLE_FLAG_INHERIT, 0)
	return &pipeTransport{r: os.NewFile(uintptr(r), "stage-broker-r"), w: os.NewFile(uintptr(w), "stage-broker-w")}, nil
}
