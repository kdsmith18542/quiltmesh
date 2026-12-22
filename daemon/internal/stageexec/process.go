package stageexec

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os/exec"
	"time"
)

// stageProc is one warm persistent qm-stage-exec helper process for a Stage.
// The helper keeps its ONNX Runtime environment and loaded sessions alive
// between requests while the daemon re-validates signed files/policies before
// every execution. launchHelper (per OS) decides how it is confined: Linux
// helpers self-sandbox; Windows/macOS helpers are confined from outside,
// either directly or by the governor's stage broker.
type stageProc struct {
	stdin  io.WriteCloser
	reader *bufio.Reader
	pid    int
	done   <-chan struct{}
	killFn func()
	cpu    func() (time.Duration, bool)
}

// launchedHelper is what a per-OS launcher returns.
type launchedHelper struct {
	stdin  io.WriteCloser
	stdout io.Reader
	pid    int
	done   <-chan struct{}
	kill   func()
	// cpu, when set, samples helper CPU through the launcher's process
	// handle; otherwise the PID is queried.
	cpu func() (time.Duration, bool)
}

func (s *Stage) startProc() (*stageProc, error) {
	l, err := s.launchHelper()
	if err != nil {
		return nil, err
	}
	return &stageProc{stdin: l.stdin, reader: bufio.NewReader(l.stdout), pid: l.pid, done: l.done, killFn: l.kill, cpu: l.cpu}, nil
}

// startExecHelper starts the helper as a plain child with the given args
// (Linux: the helper applies its own sandbox from those args).
func (s *Stage) startExecHelper(args []string) (*launchedHelper, error) {
	cmd := exec.Command(s.cfg.ExecutorPath, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, ErrInvalidConfig
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, ErrInvalidConfig
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, ErrInvalidConfig
		}
		return nil, ErrExecutor
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	return &launchedHelper{
		stdin: stdin, stdout: stdout, pid: cmd.Process.Pid, done: done,
		kill: func() {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
		},
	}, nil
}

func (p *stageProc) kill() {
	if p == nil {
		return
	}
	_ = p.stdin.Close()
	if p.killFn != nil {
		p.killFn()
	}
}

func (p *stageProc) exited() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// dropProc kills and forgets the current helper process. Caller must hold
// s.execMu.
func (s *Stage) dropProc() {
	if s.proc == nil {
		return
	}
	p := s.proc
	s.proc = nil
	p.kill()
	select {
	case <-p.done:
	case <-time.After(time.Second):
	}
}

// Close stops the warm helper process. It is safe to call multiple times; a
// later ExecuteStageTensors starts a fresh helper lazily.
func (s *Stage) Close() {
	if s == nil {
		return
	}
	s.execMu.Lock()
	s.dropProc()
	s.execMu.Unlock()
}

// ensureProcLocked starts a warm helper unless a live one exists. Caller must
// hold s.execMu.
func (s *Stage) ensureProcLocked() error {
	if s.proc != nil && !s.proc.exited() {
		return nil
	}
	s.dropProc()
	p, err := s.startProc()
	if err != nil {
		return err
	}
	s.proc = p
	return nil
}

// executeHelper sends one framed request to the warm helper (starting it if
// needed) and reads one bounded response. On protocol/helper errors the
// process is dropped so the next call starts cleanly. The caller must hold
// s.execMu.
func (s *Stage) executeHelperLocked(ctx context.Context, header, payload []byte) (HelperResponse, []byte, error) {
	if err := s.ensureProcLocked(); err != nil {
		return HelperResponse{}, nil, err
	}
	proc := s.proc
	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	// Kill the helper on cancellation/timeout; a later request starts a fresh
	// process/session rather than reusing a half-written frame stream.
	stopKill := context.AfterFunc(reqCtx, func() {
		proc.kill()
	})
	defer stopKill()
	writeFailed := func(err error) error {
		s.dropProc()
		switch {
		case reqCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil:
			return ErrTimeout
		case ctx.Err() != nil:
			return ctx.Err()
		default:
			return ErrExecutor
		}
	}
	if _, err := proc.stdin.Write(header); err != nil {
		return HelperResponse{}, nil, writeFailed(err)
	}
	if len(payload) > 0 {
		if _, err := proc.stdin.Write(payload); err != nil {
			return HelperResponse{}, nil, writeFailed(err)
		}
	}
	var resp HelperResponse
	if err := ReadHeader(proc.reader, &resp); err != nil {
		if reqCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			s.dropProc()
			return HelperResponse{}, nil, ErrTimeout
		}
		if ctx.Err() != nil {
			s.dropProc()
			return HelperResponse{}, nil, ctx.Err()
		}
		if proc.exited() {
			s.dropProc()
			return HelperResponse{}, nil, ErrExecutor
		}
		s.dropProc()
		return HelperResponse{}, nil, ErrProtocol
	}
	if resp.Schema != ProtocolSchema || resp.DataBytes > s.cfg.MaxOutputBytes {
		s.dropProc()
		if resp.Schema != ProtocolSchema {
			return HelperResponse{}, nil, ErrProtocol
		}
		return HelperResponse{}, nil, ErrOutputTooLarge
	}
	if !resp.OK {
		// Error responses are terminal for the helper (it exits non-zero);
		// drop the process so the next request starts cleanly.
		s.dropProc()
		return resp, nil, nil
	}
	if resp.DataBytes == 0 {
		s.dropProc()
		return HelperResponse{}, nil, ErrProtocol
	}
	data := make([]byte, int(resp.DataBytes))
	if _, err := io.ReadFull(proc.reader, data); err != nil {
		if reqCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			zeroBytes(data)
			s.dropProc()
			return HelperResponse{}, nil, ErrTimeout
		}
		if ctx.Err() != nil {
			zeroBytes(data)
			s.dropProc()
			return HelperResponse{}, nil, ctx.Err()
		}
		zeroBytes(data)
		s.dropProc()
		if proc.exited() {
			return HelperResponse{}, nil, ErrExecutor
		}
		return HelperResponse{}, nil, ErrProtocol
	}
	return resp, data, nil
}
