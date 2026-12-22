//go:build !windows

package stagebroker

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeHelper stands in for a confined qm-stage-exec: its stdio is one end of
// a socketpair and an echo goroutine serves the other end.
type fakeHelper struct {
	pid      int
	parent   *os.File
	child    *os.File
	done     chan struct{}
	killOnce sync.Once
	killed   chan struct{}
}

func newFakeHelper(t *testing.T, pid int) *fakeHelper {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHelper{
		pid:    pid,
		parent: os.NewFile(uintptr(fds[0]), "parent"),
		child:  os.NewFile(uintptr(fds[1]), "child"),
		done:   make(chan struct{}),
		killed: make(chan struct{}),
	}
	go func() {
		buf := make([]byte, 64)
		for {
			n, err := h.child.Read(buf)
			if err != nil {
				return
			}
			if _, err := h.child.Write(buf[:n]); err != nil {
				return
			}
		}
	}()
	return h
}

func (h *fakeHelper) PID() int              { return h.pid }
func (h *fakeHelper) Done() <-chan struct{} { return h.done }
func (h *fakeHelper) Files() []*os.File     { return []*os.File{h.parent} }
func (h *fakeHelper) CloseFiles()           { _ = h.parent.Close() }
func (h *fakeHelper) Kill() {
	h.killOnce.Do(func() {
		_ = h.child.Close()
		close(h.killed)
		close(h.done)
	})
}

type harness struct {
	client   *Client
	daemon   *os.File
	served   chan error
	mu       sync.Mutex
	specs    []Spec
	helpers  []*fakeHelper
	spawned  []int
	launchFn func(Spec) (Helper, error)
}

func newHarness(t *testing.T, cfg ServerConfig) *harness {
	t.Helper()
	brokerEnd, daemonEnd, err := NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{daemon: daemonEnd, served: make(chan error, 1)}
	nextPID := 1000
	cfg.Launch = func(spec Spec) (Helper, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.specs = append(h.specs, spec)
		if h.launchFn != nil {
			return h.launchFn(spec)
		}
		nextPID++
		fh := newFakeHelper(t, nextPID)
		h.helpers = append(h.helpers, fh)
		return fh, nil
	}
	cfg.OnSpawn = func(pid int) {
		h.mu.Lock()
		h.spawned = append(h.spawned, pid)
		h.mu.Unlock()
	}
	go func() { h.served <- Serve(brokerEnd, cfg) }()
	dup, err := syscall.Dup(int(daemonEnd.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	tr, err := dialEndpoint(Endpoint(dup))
	if err != nil {
		t.Fatal(err)
	}
	_ = daemonEnd.Close()
	h.client = newClient(tr)
	t.Cleanup(func() { _ = h.client.t.close() })
	return h
}

func testPolicy(t *testing.T) (ServerConfig, string, string, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "state")
	ortDir := filepath.Join(base, "ort")
	for _, d := range []string{root, ortDir, filepath.Join(base, "secret")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(base, "qm-stage-exec")
	graph := filepath.Join(root, "stage.onnx")
	ort := filepath.Join(ortDir, "libonnxruntime.dylib")
	secret := filepath.Join(base, "secret", "id_ed25519")
	for _, f := range []string{exe, graph, ort, secret} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return ServerConfig{Executor: exe, AllowedRoots: []string{root, ortDir}, MemoryBytes: 1 << 30}, graph, ort, secret
}

func TestBrokerSpawnHandsOverStdioAndFixesExecutable(t *testing.T) {
	cfg, graph, ort, _ := testPolicy(t)
	h := newHarness(t, cfg)
	rh, err := h.client.Spawn(SpawnRequest{OnnxRuntime: ort, ReadOnlyFiles: []string{graph}}, 5*time.Second)
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if rh.PID != 1001 || rh.Stdin != rh.Stdout {
		t.Fatalf("remote helper pid=%d same-socket=%v", rh.PID, rh.Stdin == rh.Stdout)
	}
	if _, err := rh.Stdin.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(rh.Stdout, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo through handed-over stdio = %q, %v", buf, err)
	}
	h.mu.Lock()
	spec := h.specs[0]
	spawned := append([]int(nil), h.spawned...)
	h.mu.Unlock()
	if spec.Executor != cfg.Executor {
		t.Fatalf("executor = %q, want fixed %q", spec.Executor, cfg.Executor)
	}
	if !slices.Equal(spec.Args, []string{"-sandbox", "-onnxruntime", ort}) {
		t.Fatalf("args = %v", spec.Args)
	}
	if !slices.Contains(spec.ReadOnlyFiles, graph) || !slices.Contains(spec.ReadOnlyDirs, filepath.Dir(ort)) {
		t.Fatalf("spec read-only paths = %v / %v", spec.ReadOnlyDirs, spec.ReadOnlyFiles)
	}
	if spec.MemoryBytes != 1<<30 || spec.AllowGPU {
		t.Fatalf("spec memory=%d gpu=%v", spec.MemoryBytes, spec.AllowGPU)
	}
	if !slices.Equal(spawned, []int{1001}) {
		t.Fatalf("OnSpawn pids = %v", spawned)
	}
	// GPU is only granted when requested.
	rh2, err := h.client.Spawn(SpawnRequest{ReadOnlyFiles: []string{graph}, GPU: true}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer rh2.Kill()
	h.mu.Lock()
	spec2 := h.specs[1]
	h.mu.Unlock()
	if !spec2.AllowGPU || !slices.Contains(spec2.Args, "-sandbox-gpu") {
		t.Fatalf("GPU spec = %+v", spec2)
	}
}

func TestBrokerRejectsPathsOutsidePolicy(t *testing.T) {
	cfg, graph, _, secret := testPolicy(t)
	link := filepath.Join(filepath.Dir(graph), "escape.onnx")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, cfg)
	for name, req := range map[string]SpawnRequest{
		"secret file":       {ReadOnlyFiles: []string{secret}},
		"relative":          {ReadOnlyFiles: []string{"stage.onnx"}},
		"dotdot":            {ReadOnlyFiles: []string{filepath.Join(filepath.Dir(graph), "..", "secret", "id_ed25519")}},
		"symlink out":       {ReadOnlyFiles: []string{link}},
		"secret dir":        {ReadOnlyDirs: []string{filepath.Dir(secret)}},
		"ort outside roots": {OnnxRuntime: secret, ReadOnlyFiles: []string{graph}},
		"filesystem root":   {ReadOnlyDirs: []string{"/"}},
	} {
		if _, err := h.client.Spawn(req, 5*time.Second); err == nil {
			t.Errorf("%s: spawn accepted", name)
		}
	}
	h.mu.Lock()
	n := len(h.specs)
	h.mu.Unlock()
	if n != 0 {
		t.Fatalf("launcher called %d times for rejected requests", n)
	}
}

func TestBrokerKillAndExitNotification(t *testing.T) {
	cfg, graph, _, _ := testPolicy(t)
	h := newHarness(t, cfg)
	rh, err := h.client.Spawn(SpawnRequest{ReadOnlyFiles: []string{graph}}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	rh.Kill()
	h.mu.Lock()
	fh := h.helpers[0]
	h.mu.Unlock()
	select {
	case <-fh.killed:
	case <-time.After(5 * time.Second):
		t.Fatal("broker did not kill helper on request")
	}
	select {
	case <-rh.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("exit notification not delivered")
	}
}

func TestBrokerKillsHelpersWhenDaemonDisconnects(t *testing.T) {
	cfg, graph, _, _ := testPolicy(t)
	h := newHarness(t, cfg)
	if _, err := h.client.Spawn(SpawnRequest{ReadOnlyFiles: []string{graph}}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	_ = h.client.t.close()
	select {
	case <-h.served:
	case <-time.After(5 * time.Second):
		t.Fatal("broker did not stop after daemon disconnect")
	}
	h.mu.Lock()
	fh := h.helpers[0]
	h.mu.Unlock()
	select {
	case <-fh.killed:
	case <-time.After(time.Second):
		t.Fatal("helper survived daemon disconnect")
	}
}

func TestBrokerFailuresFailClosed(t *testing.T) {
	cfg, graph, _, _ := testPolicy(t)
	h := newHarness(t, cfg)
	h.mu.Lock()
	h.launchFn = func(Spec) (Helper, error) {
		return nil, errors.New("sandbox unavailable")
	}
	h.mu.Unlock()
	if _, err := h.client.Spawn(SpawnRequest{ReadOnlyFiles: []string{graph}}, 5*time.Second); err == nil {
		t.Fatal("spawn succeeded although the sandboxed launch failed")
	}
	h.mu.Lock()
	h.launchFn = nil
	h.mu.Unlock()
	rh, err := h.client.Spawn(SpawnRequest{ReadOnlyFiles: []string{graph}}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// Broker goes away: live helpers report done and new spawns fail.
	h.client.fail()
	select {
	case <-rh.Done():
	case <-time.After(time.Second):
		t.Fatal("helper not marked done after broker loss")
	}
	if _, err := h.client.Spawn(SpawnRequest{ReadOnlyFiles: []string{graph}}, time.Second); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("spawn after broker loss = %v, want ErrUnavailable", err)
	}
}

func TestServeRejectsMissingExecutor(t *testing.T) {
	brokerEnd, daemonEnd, err := NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	defer daemonEnd.Close()
	if err := Serve(brokerEnd, ServerConfig{Executor: "relative/qm-stage-exec", Launch: func(Spec) (Helper, error) { return nil, errors.New("no") }}); err == nil {
		t.Fatal("Serve accepted a relative executor")
	}
}
