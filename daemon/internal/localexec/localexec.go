// Package localexec brokers Local-inference executor launches from the
// daemon to a supervisor-owned helper running inside the same sandbox but
// outside Shared-mode donation caps. It is used on Windows (separate
// uncapped Job Object) and macOS (watchdog excludes the helper subtree).
package localexec

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	unixPrefix = "unix:"
	pipePrefix = "pipe:"
	fdPrefix   = "fd:"
)

func splitEndpoint(endpoint string) (kind, addr string, err error) {
	endpoint = strings.TrimSpace(endpoint)
	switch {
	case strings.HasPrefix(endpoint, unixPrefix):
		addr = strings.TrimPrefix(endpoint, unixPrefix)
		kind = "unix"
	case strings.HasPrefix(endpoint, pipePrefix):
		addr = strings.TrimPrefix(endpoint, pipePrefix)
		kind = "pipe"
	case strings.HasPrefix(endpoint, fdPrefix):
		addr = strings.TrimPrefix(endpoint, fdPrefix)
		kind = "fd"
	default:
		return "", "", fmt.Errorf("localexec: unsupported endpoint %q", endpoint)
	}
	if strings.TrimSpace(addr) == "" {
		return "", "", errors.New("localexec: empty endpoint address")
	}
	return kind, addr, nil
}

// wireMessage is the newline-delimited JSON protocol between the daemon and
// the local executor helper.
type wireMessage struct {
	Type     string   `json:"type"` // spawn | stop | response | exit
	ID       int      `json:"id,omitempty"`
	Path     string   `json:"path,omitempty"`
	Args     []string `json:"args,omitempty"`
	APIKey   string   `json:"apiKey,omitempty"`
	GPU      bool     `json:"gpu,omitempty"` // load the GPU backend shipped beside the executor
	PID      int      `json:"pid,omitempty"`
	OK       bool     `json:"ok,omitempty"`
	Error    string   `json:"error,omitempty"`
	ExitCode int      `json:"exitCode,omitempty"`
}

func sameExecPath(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

type child struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

type peer struct {
	srv      *Server
	conn     net.Conn
	writeMu  sync.Mutex
	mu       sync.Mutex
	children map[int]*child
	closed   bool
}

func (p *peer) send(msg wireMessage) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.closed {
		return errors.New("localexec: connection closed")
	}
	return json.NewEncoder(p.conn).Encode(msg)
}

func (p *peer) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	children := make([]*child, 0, len(p.children))
	for pid, c := range p.children {
		children = append(children, c)
		delete(p.children, pid)
	}
	p.mu.Unlock()
	p.writeMu.Lock()
	_ = p.conn.Close()
	p.writeMu.Unlock()
	for _, c := range children {
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
	}
}

// Server accepts one or more daemon control connections and launches only
// the configured local executor executable. Children are killed when their
// controlling connection or the server closes.
type Server struct {
	ln      net.Listener
	allowed string

	mu     sync.Mutex
	peers  map[*peer]bool
	closed bool
}

func NewServer(endpoint, allowedExec string) (*Server, error) {
	_, addr, err := splitEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	allowed, err := filepath.Abs(strings.TrimSpace(allowedExec))
	if err != nil {
		return nil, fmt.Errorf("localexec: allowed executable: %w", err)
	}
	if strings.TrimSpace(allowedExec) == "" {
		return nil, errors.New("localexec: missing allowed executable")
	}
	st, err := os.Stat(allowed)
	if err != nil {
		return nil, fmt.Errorf("localexec: allowed executable: %w", err)
	}
	if st.IsDir() {
		return nil, errors.New("localexec: allowed executable is a directory")
	}
	ln, err := listenEndpoint(endpoint, addr)
	if err != nil {
		return nil, err
	}
	return &Server{ln: ln, allowed: allowed, peers: map[*peer]bool{}}, nil
}

// Serve accepts daemon connections until Close is called.
func (s *Server) Serve() { s.serve() }

func (s *Server) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		p := &peer{srv: s, conn: conn, children: map[int]*child{}}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.peers[p] = true
		s.mu.Unlock()
		go s.handlePeer(p)
	}
}

func (s *Server) handlePeer(p *peer) {
	defer func() {
		p.close()
		s.mu.Lock()
		delete(s.peers, p)
		s.mu.Unlock()
	}()
	dec := json.NewDecoder(p.conn)
	for {
		var msg wireMessage
		if err := dec.Decode(&msg); err != nil {
			if err != io.EOF {
				// Protocol/connection error: closing the peer kills children.
			}
			return
		}
		switch msg.Type {
		case "spawn":
			s.handleSpawn(p, msg)
		case "stop":
			s.handleStop(p, msg)
		default:
			_ = p.send(wireMessage{Type: "response", ID: msg.ID, OK: false, Error: "unknown op"})
		}
	}
}

func (s *Server) handleSpawn(p *peer, msg wireMessage) {
	reqPath, err := filepath.Abs(strings.TrimSpace(msg.Path))
	if err != nil || strings.TrimSpace(msg.Path) == "" {
		_ = p.send(wireMessage{Type: "response", ID: msg.ID, OK: false, Error: "invalid executor path"})
		return
	}
	if !sameExecPath(reqPath, s.allowed) {
		_ = p.send(wireMessage{Type: "response", ID: msg.ID, OK: false, Error: "executor path not allowed"})
		return
	}
	cmd := exec.Command(reqPath, msg.Args...)
	env := os.Environ()
	if msg.APIKey != "" {
		env = setEnv(env, "LLAMA_API_KEY", msg.APIKey)
	}
	// The backend path comes from the allowed executable's own folder, never
	// from the daemon, so a sandboxed client cannot make the helper load an
	// arbitrary library; an inherited value is dropped.
	env = WithGPUBackend(env, s.allowed, msg.GPU)
	cmd.Env = env
	// Never leave stdio nil: Go's default opens NUL on Windows, which is
	// denied inside an AppContainer. Pipes / os/exec targets work.
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = p.send(wireMessage{Type: "response", ID: msg.ID, OK: false, Error: "start executor: " + err.Error()})
		return
	}
	pid := cmd.Process.Pid
	c := &child{cmd: cmd, done: make(chan struct{})}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return
	}
	p.children[pid] = c
	p.mu.Unlock()
	if err := p.send(wireMessage{Type: "response", ID: msg.ID, OK: true, PID: pid}); err != nil {
		_ = cmd.Process.Kill()
	}
	go func() {
		err := cmd.Wait()
		c.err = err
		p.mu.Lock()
		if p.children[pid] == c {
			delete(p.children, pid)
		}
		p.mu.Unlock()
		exit := wireMessage{Type: "exit", PID: pid}
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				exit.ExitCode = ee.ExitCode()
				if ee.ExitCode() == 0 {
					exit.Error = "signal"
				}
			} else {
				exit.Error = err.Error()
			}
		}
		_ = p.send(exit)
		close(c.done)
	}()
}

func (s *Server) handleStop(p *peer, msg wireMessage) {
	p.mu.Lock()
	c := p.children[msg.PID]
	p.mu.Unlock()
	if c != nil {
		if c.cmd.Process != nil {
			if err := c.cmd.Process.Signal(os.Interrupt); err != nil {
				_ = c.cmd.Process.Kill()
			}
		}
		select {
		case <-c.done:
		case <-time.After(2 * time.Second):
			if c.cmd.Process != nil {
				_ = c.cmd.Process.Kill()
			}
			<-c.done
		}
	}
	_ = p.send(wireMessage{Type: "response", ID: msg.ID, OK: true})
}

// Close stops accepting connections and kills all helper children.
func (s *Server) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	ln := s.ln
	peers := make([]*peer, 0, len(s.peers))
	for p := range s.peers {
		peers = append(peers, p)
	}
	s.peers = map[*peer]bool{}
	s.mu.Unlock()
	_ = ln.Close()
	for _, p := range peers {
		p.mu.Lock()
		children := make([]*child, 0, len(p.children))
		for pid, c := range p.children {
			children = append(children, c)
			delete(p.children, pid)
		}
		p.closed = true
		p.mu.Unlock()
		p.writeMu.Lock()
		_ = p.conn.Close()
		p.writeMu.Unlock()
		for _, c := range children {
			if c.cmd.Process != nil {
				_ = c.cmd.Process.Kill()
			}
		}
	}
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+value)
}

// RunHelper is the hidden `qm-governor local-executor-helper` entry point.
// It blocks until stdin closes or a termination signal arrives, then kills
// all executor children.
func RunHelper(args []string) int {
	fs := flag.NewFlagSet("local-executor-helper", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	endpoint := fs.String("endpoint", "", "local executor IPC endpoint (unix:path or pipe:path)")
	allowed := fs.String("exec", "", "the only executable this helper may launch")
	ready := fs.String("ready", "", "optional readiness file written once listening")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*endpoint) == "" || strings.TrimSpace(*allowed) == "" {
		fmt.Fprintln(os.Stderr, "local-executor-helper: -endpoint and -exec are required")
		return 2
	}
	srv, err := NewServer(*endpoint, *allowed)
	if err != nil {
		fmt.Fprintln(os.Stderr, "local-executor-helper:", err)
		return 1
	}
	if *ready != "" {
		if err := os.WriteFile(*ready, []byte("ok\n"), 0o600); err != nil {
			srv.Close()
			fmt.Fprintln(os.Stderr, "local-executor-helper: ready file:", err)
			return 1
		}
		defer os.Remove(*ready)
	}
	go srv.Serve()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		buf := make([]byte, 64)
		for {
			n, err := os.Stdin.Read(buf)
			if n == 0 || err != nil {
				stop()
				return
			}
		}
	}()
	<-ctx.Done()
	srv.Close()
	return 0
}

// Client talks to one local-executor helper connection.
type Client struct {
	conn net.Conn

	writeMu sync.Mutex
	nextID  int

	mu        sync.Mutex
	pending   map[int]chan wireMessage
	waiters   map[int]chan wireMessage
	buffered  map[int]wireMessage
	closedErr error
	closed    bool
	closeOnce sync.Once
}

func Dial(endpoint string) (*Client, error) {
	conn, err := dialEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	c := &Client{
		conn:     conn,
		pending:  map[int]chan wireMessage{},
		waiters:  map[int]chan wireMessage{},
		buffered: map[int]wireMessage{},
	}
	go c.readLoop()
	return c, nil
}

func (c *Client) readLoop() {
	dec := json.NewDecoder(c.conn)
	for {
		var msg wireMessage
		if err := dec.Decode(&msg); err != nil {
			c.fail(fmt.Errorf("localexec: helper connection closed: %w", err))
			return
		}
		switch msg.Type {
		case "response":
			c.mu.Lock()
			ch := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		case "exit":
			c.mu.Lock()
			ch := c.waiters[msg.PID]
			delete(c.waiters, msg.PID)
			if ch == nil {
				c.buffered[msg.PID] = msg
			}
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		}
	}
}

func (c *Client) fail(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.closedErr = err
	pending := c.pending
	c.pending = map[int]chan wireMessage{}
	waiters := c.waiters
	c.waiters = map[int]chan wireMessage{}
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- wireMessage{Type: "response", OK: false, Error: err.Error()}
	}
	for _, ch := range waiters {
		ch <- wireMessage{Type: "exit", Error: err.Error()}
	}
}

func (c *Client) request(msg wireMessage) (wireMessage, error) {
	c.mu.Lock()
	if c.closed {
		err := c.closedErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("localexec: client closed")
		}
		return wireMessage{}, err
	}
	c.nextID++
	msg.ID = c.nextID
	ch := make(chan wireMessage, 1)
	c.pending[msg.ID] = ch
	c.mu.Unlock()
	c.writeMu.Lock()
	err := json.NewEncoder(c.conn).Encode(msg)
	c.writeMu.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, msg.ID)
		c.mu.Unlock()
		return wireMessage{}, err
	}
	select {
	case resp := <-ch:
		if !resp.OK {
			return resp, errors.New(resp.Error)
		}
		return resp, nil
	case <-time.After(10 * time.Second):
		c.mu.Lock()
		delete(c.pending, msg.ID)
		c.mu.Unlock()
		return wireMessage{}, errors.New("localexec: request timed out")
	}
}

// Spawn starts the allowed executor and returns its PID.
func (c *Client) Spawn(path string, args []string, apiKey string) (int, error) {
	return c.SpawnWith(path, args, apiKey, SpawnOptions{})
}

// SpawnOptions are optional executor launch settings.
type SpawnOptions struct {
	// GPU loads the GPU backend library shipped beside the executor, if any.
	GPU bool
}

// SpawnWith launches the allowed executor with options.
func (c *Client) SpawnWith(path string, args []string, apiKey string, opts SpawnOptions) (int, error) {
	resp, err := c.request(wireMessage{Type: "spawn", Path: path, Args: append([]string(nil), args...), APIKey: apiKey, GPU: opts.GPU})
	if err != nil {
		return 0, err
	}
	return resp.PID, nil
}

// Wait returns a channel delivering the executor exit event.
func (c *Client) Wait(pid int) <-chan wireMessage {
	ch := make(chan wireMessage, 1)
	c.mu.Lock()
	if msg, ok := c.buffered[pid]; ok {
		delete(c.buffered, pid)
		ch <- msg
		c.mu.Unlock()
		return ch
	}
	if c.closed {
		err := c.closedErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("localexec: client closed")
		}
		ch <- wireMessage{Type: "exit", Error: err.Error()}
		return ch
	}
	c.waiters[pid] = ch
	c.mu.Unlock()
	return ch
}

// Stop asks the helper to stop the executor and waits for its exit.
func (c *Client) Stop(pid int) error {
	_, err := c.request(wireMessage{Type: "stop", PID: pid})
	return err
}

// ExitError converts an exit event into an error (nil for exit code 0).
func ExitError(msg wireMessage) error {
	if msg.Error != "" {
		return errors.New(msg.Error)
	}
	if msg.ExitCode != 0 {
		return fmt.Errorf("exit status %d", msg.ExitCode)
	}
	return nil
}

// Closed reports whether the helper connection has ended.
func (c *Client) Closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// Close closes the control connection; the helper kills any children.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		_ = c.conn.Close()
	})
}
