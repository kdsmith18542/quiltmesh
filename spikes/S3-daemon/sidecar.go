package main

// Supervisor for the Rust iroh sidecar (S3 spike, throwaway).
//
// IPC: JSON lines on the sidecar's stdin/stdout, logs on its stderr.
// The daemon restarts a crashed sidecar with backoff and re-sends the
// jobs that were running; the sidecar resumes them from its .have list.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"sync"
	"time"
)

type Event struct {
	Ev     string          `json:"ev"`
	ID     uint64          `json:"id"`
	Bytes  uint64          `json:"bytes"`
	Total  uint64          `json:"total"`
	OK     bool            `json:"ok"`
	Msg    string          `json:"msg"`
	PID    int             `json:"pid"`
	Ticket json.RawMessage `json:"ticket"`
	Stats  json.RawMessage `json:"stats"`
}

type Sidecar struct {
	Path     string
	Events   chan Event // all events, in order
	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	jobs     map[uint64]map[string]any // running jobs, re-sent after a restart
	nextID   uint64
	Restarts int // total restarts
	quick    int // restarts in a row that died within 10 s
	started  time.Time
	stopped  bool
}

func NewSidecar(path string) *Sidecar {
	return &Sidecar{Path: path, Events: make(chan Event, 256), jobs: map[uint64]map[string]any{}}
}

// Start launches the sidecar and supervises it until Stop.
func (s *Sidecar) Start() error {
	if err := s.spawn(); err != nil {
		return err
	}
	return nil
}

func (s *Sidecar) spawn() error {
	cmd := exec.Command(s.Path, "sidecar")
	cmd.Stderr = os.Stderr
	setPlatformAttrs(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	s.mu.Lock()
	s.cmd, s.stdin, s.started = cmd, in, time.Now()
	jobs := make([]map[string]any, 0, len(s.jobs))
	for _, j := range s.jobs {
		jobs = append(jobs, j)
	}
	s.mu.Unlock()
	go s.read(cmd, out)
	for _, j := range jobs { // resume after a crash
		if err := s.write(j); err != nil {
			return err
		}
	}
	return nil
}

func (s *Sidecar) read(cmd *exec.Cmd, out io.Reader) {
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			log.Printf("sidecar: bad event: %v", err)
			continue
		}
		if e.Ev == "done" || (e.Ev == "error" && e.ID != 0) {
			s.mu.Lock()
			delete(s.jobs, e.ID)
			s.mu.Unlock()
		}
		s.Events <- e
	}
	err := cmd.Wait()
	s.mu.Lock()
	stopped := s.stopped
	s.mu.Unlock()
	if stopped {
		close(s.Events)
		return
	}
	// crashed: restart with backoff; give up after 5 restarts in a row
	// that die within 10 s of starting.
	s.Restarts++
	if time.Since(s.started) < 10*time.Second {
		s.quick++
	} else {
		s.quick = 1
	}
	log.Printf("sidecar exited (%v); restart #%d", err, s.Restarts)
	if s.quick > 5 {
		s.Events <- Event{Ev: "fatal", Msg: "sidecar keeps crashing"}
		close(s.Events)
		return
	}
	time.Sleep(time.Duration(1<<min(s.quick-1, 4)) * 250 * time.Millisecond)
	if err := s.spawn(); err != nil {
		s.Events <- Event{Ev: "fatal", Msg: err.Error()}
		close(s.Events)
	}
}

func (s *Sidecar) write(v map[string]any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.stdin.Write(append(b, '\n'))
	return err
}

// Send sends a command; jobs (fetch, seed) are remembered for restarts.
func (s *Sidecar) Send(cmd string, args map[string]any) (uint64, error) {
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	args["cmd"], args["id"] = cmd, id
	if cmd == "fetch" || cmd == "seed" {
		s.jobs[id] = args
	}
	s.mu.Unlock()
	return id, s.write(args)
}

// Kill9 simulates a crash (test only).
func (s *Sidecar) Kill9() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
}

func (s *Sidecar) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd == nil || s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

func (s *Sidecar) Stop() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	_, _ = s.Send("shutdown", map[string]any{})
	done := make(chan struct{})
	go func() {
		for range s.Events {
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		s.Kill9()
	}
}

func fatalf(f string, a ...any) {
	fmt.Fprintf(os.Stderr, f+"\n", a...)
	os.Exit(1)
}
