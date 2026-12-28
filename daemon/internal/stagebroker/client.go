package stagebroker

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// SpawnRequest names the read-only inputs of one helper. The broker decides
// the executable and arguments.
type SpawnRequest struct {
	OnnxRuntime   string
	ReadOnlyDirs  []string
	ReadOnlyFiles []string
	GPU           bool
}

// ChainSpawnRequest describes one chain stage launch. The broker fixes the
// executable; Args are passed to it, Dir is the stage work directory, Env the
// stage environment, and the path lists must lie inside the broker's policy.
type ChainSpawnRequest struct {
	Args          []string
	Dir           string
	Env           []string
	ReadOnlyDirs  []string
	ReadOnlyFiles []string
}

// RemoteHelper is a broker-launched helper as seen by the daemon.
type RemoteHelper struct {
	Stdin  *os.File
	Stdout *os.File // the same socket as Stdin on macOS
	PID    int

	c        *Client
	id       uint64
	done     chan struct{}
	doneOnce sync.Once
	exitCode int
}

// Done is closed when the broker reports the helper exited or the broker
// connection is lost.
func (h *RemoteHelper) Done() <-chan struct{} { return h.done }

func (h *RemoteHelper) markDone() { h.doneOnce.Do(func() { close(h.done) }) }

// ExitCode is valid after Done is closed when the broker reports one.
func (h *RemoteHelper) ExitCode() int { return h.exitCode }

// Kill asks the broker to terminate the helper and closes the daemon's
// stdio ends.
func (h *RemoteHelper) Kill() {
	if h == nil {
		return
	}
	_ = h.c.t.send(&wireMsg{Type: "kill", ID: h.id}, nil)
	_ = h.Stdin.Close()
	if h.Stdout != h.Stdin {
		_ = h.Stdout.Close()
	}
}

type spawnResult struct {
	msg   *wireMsg
	files []*os.File
}

// Client is the daemon side of the broker connection.
type Client struct {
	t transport

	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan spawnResult
	helpers map[uint64]*RemoteHelper
	broken  bool
}

func newClient(t transport) *Client {
	c := &Client{t: t, pending: map[uint64]chan spawnResult{}, helpers: map[uint64]*RemoteHelper{}}
	go c.readLoop()
	return c
}

func (c *Client) readLoop() {
	for {
		msg, files, err := c.t.recv()
		if err != nil {
			c.fail()
			return
		}
		switch msg.Type {
		case "spawned":
			c.mu.Lock()
			ch := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ch == nil {
				closeFiles(files)
				continue
			}
			ch <- spawnResult{msg: msg, files: files}
		case "exit":
			closeFiles(files)
			c.mu.Lock()
			h := c.helpers[msg.ID]
			delete(c.helpers, msg.ID)
			c.mu.Unlock()
			if h != nil {
				h.exitCode = msg.ExitCode
				h.markDone()
			}
		default:
			closeFiles(files)
		}
	}
}

func (c *Client) fail() {
	c.mu.Lock()
	c.broken = true
	pending := c.pending
	c.pending = map[uint64]chan spawnResult{}
	helpers := c.helpers
	c.helpers = map[uint64]*RemoteHelper{}
	c.mu.Unlock()
	for _, ch := range pending {
		close(ch)
	}
	for _, h := range helpers {
		h.markDone()
	}
}

func closeFiles(files []*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

// Spawn asks the broker for a confined helper. Any failure is returned; the
// caller must not fall back to an unconfined launch.
func (c *Client) Spawn(req SpawnRequest, timeout time.Duration) (*RemoteHelper, error) {
	msg := &wireMsg{Type: "spawn", OnnxRuntime: req.OnnxRuntime, ReadOnlyDirs: req.ReadOnlyDirs, ReadOnlyFiles: req.ReadOnlyFiles, GPU: req.GPU}
	return c.spawn(msg, timeout, 0)
}

// SpawnChainStage asks the broker for a confined Skippy stage process.
func (c *Client) SpawnChainStage(req ChainSpawnRequest, timeout time.Duration) (*RemoteHelper, error) {
	msg := &wireMsg{Type: "spawn", Kind: "chain", Args: req.Args, Dir: req.Dir, Env: req.Env,
		ReadOnlyDirs: req.ReadOnlyDirs, ReadOnlyFiles: req.ReadOnlyFiles}
	return c.spawn(msg, timeout, 2)
}

func (c *Client) spawn(msg *wireMsg, timeout time.Duration, wantFiles int) (*RemoteHelper, error) {
	c.mu.Lock()
	if c.broken {
		c.mu.Unlock()
		return nil, ErrUnavailable
	}
	c.nextID++
	id := c.nextID
	ch := make(chan spawnResult, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	msg.Type = "spawn"
	msg.ID = id
	if err := c.t.send(msg, nil); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ErrUnavailable
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var res spawnResult
	var ok bool
	select {
	case res, ok = <-ch:
		if !ok {
			return nil, ErrUnavailable
		}
	case <-timer.C:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		// A late response is dropped by readLoop; ask the broker to kill
		// whatever it may still start for this id.
		_ = c.t.send(&wireMsg{Type: "kill", ID: id}, nil)
		return nil, fmt.Errorf("stagebroker: spawn timed out")
	}
	if !res.msg.OK {
		closeFiles(res.files)
		reason := res.msg.Error
		if reason == "" {
			reason = "spawn refused"
		}
		return nil, errors.New("stagebroker: " + strings.TrimSpace(reason))
	}
	if res.msg.Files != len(res.files) || (len(res.files) != 1 && len(res.files) != 2) ||
		(wantFiles != 0 && len(res.files) != wantFiles) {
		closeFiles(res.files)
		_ = c.t.send(&wireMsg{Type: "kill", ID: id}, nil)
		return nil, fmt.Errorf("stagebroker: bad stdio handoff")
	}
	h := &RemoteHelper{PID: res.msg.PID, c: c, id: id, done: make(chan struct{})}
	h.Stdin = res.files[0]
	h.Stdout = res.files[len(res.files)-1]
	c.mu.Lock()
	if c.broken {
		c.mu.Unlock()
		h.markDone()
		closeFiles(res.files)
		return nil, ErrUnavailable
	}
	c.helpers[id] = h
	c.mu.Unlock()
	return h, nil
}

var (
	defaultOnce   sync.Once
	defaultClient *Client
	defaultErr    error
)

// FromEnv returns the process-wide broker client when the supervisor set
// EnvVar. ok is false when no broker was configured.
func FromEnv() (c *Client, ok bool, err error) {
	endpoint := strings.TrimSpace(os.Getenv(EnvVar))
	if endpoint == "" {
		return nil, false, nil
	}
	defaultOnce.Do(func() {
		t, err := dialEndpoint(endpoint)
		if err != nil {
			defaultErr = err
			return
		}
		defaultClient = newClient(t)
	})
	if defaultErr != nil {
		return nil, true, defaultErr
	}
	return defaultClient, true, nil
}

// Dial connects to a broker endpoint (EnvVar format). The daemon uses
// FromEnv; tests use Dial directly.
func Dial(endpoint string) (*Client, error) {
	t, err := dialEndpoint(strings.TrimSpace(endpoint))
	if err != nil {
		return nil, err
	}
	return newClient(t), nil
}

// Close drops the broker connection; the broker then kills every helper it
// launched for this client.
func (c *Client) Close() error { return c.t.close() }
