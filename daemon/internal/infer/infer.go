// Package infer supervises a local llama-server process for the MVP.
//
// Security shape (03 / SPEC §7.1): the executor listens only on a Unix
// socket inside a 0700 directory, receives its per-session API key through
// the environment (never argv), and the daemon is its only client. This MVP
// defaults to CPU-only execution (-ngl 0) so development on an 8 GB GPU does
// not risk a VRAM/context crash; enable GPU explicitly with Config.GPU.
package infer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/localexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type Config struct {
	StateDir        string
	LlamaServerPath string
	// ContextSize is the context of every executor, at most and by default
	// 4,096 tokens. A Local chat may get more, see contextFor.
	ContextSize int
	// NoGPU says that this PC has no graphics device, so automatic offload is
	// not tried.
	NoGPU bool
	// CardBytes is the memory of this PC's graphics card, 0 if unknown.
	CardBytes uint64
	// FreeMemory returns the memory available now in bytes, 0 if unknown.
	// Defaults to the hardware sample.
	FreeMemory func() uint64
	// GPU requests full GPU offload for every executor and fails closed when
	// the accelerator does not take the model (developer/strict mode).
	GPU bool
	// GPUAuto lets Local inference put as many layers on the GPU as fit
	// (llama.cpp --fit) and loads the GPU backend shipped beside
	// llama-server. If a GPU start fails, Local inference retries on CPU
	// and stays on CPU until the daemon restarts. Shared execution never
	// uses it: donated GPU time goes through the governor.
	GPUAuto      bool
	ExtraArgs    []string
	StartTimeout time.Duration
	// IdleUnload is how long a Local executor stays loaded after its last
	// request. Defaults to 10 minutes.
	IdleUnload time.Duration
	// GPUVerify reports whether a process currently holds GPU compute
	// resources. Used after startup when GPU is requested so a missing or
	// broken accelerator runtime fails closed instead of silently running
	// on CPU (see spikes/results/W1.md). Defaults to the nvidia-smi check.
	GPUVerify func(ctx context.Context, pid int) bool
	// Governor/SharedGuards are required only for Shared-mode donor execution
	// (ChatShared). Local inference Chat intentionally bypasses donation caps
	// (11 §1). Without both, ChatShared fails closed.
	Governor     governor.Controller
	SharedGuards func() governor.GuardState
	// LocalCgroupProcs is the cgroup.procs path of the supervisor-provided
	// uncapped Local-inference executor cgroup. When set, llama-server is
	// moved into it immediately after spawn so Local inference is not bounded
	// by Shared-mode donation caps. Empty keeps the inherited cgroup (tests /
	// unsandboxed runs).
	LocalCgroupProcs string
	// LocalExecutorEndpoint is the supervisor-provided local executor broker
	// endpoint on Windows/macOS (unix:<path> or pipe:<path>). When set, Local
	// inference is launched through the sandboxed helper outside the capped
	// daemon Job/watchdog tree; Shared execution never uses it.
	LocalExecutorEndpoint string
	// Activity is the optional metadata-only local activity log.
	Activity *activity.Log
	// OnSharedComplete is called after a successful Shared donor execution
	// (ChatShared / ChatSharedTokens). The daemon uses it to populate the
	// opted-in donor slice cache; it must not log prompt/output content.
	OnSharedComplete func(ctx context.Context, modelID string)
	// Now is an optional test clock; defaults to time.Now.
	Now func() time.Time
}

// SharedSpec is the governor admission/lease context for one Shared-mode donor
// completion. Request.Resource/LeaseID are taken from Resource/LeaseID here.
type SharedSpec struct {
	LeaseID string
	Request governor.AdmissionRequest
	Limits  governor.AdmissionLimits
	// Embedding starts llama-server with --embedding so /embeddings is
	// served (09 §5.3.1). Chat Shared sessions leave it false.
	Embedding bool
}

// sharedProcessTracker is implemented by the governor watchdog client (and an
// attached in-process governor) so running Shared donor PIDs are registered
// with the GPU/VRAM resource monitor. Registration failure fails closed.
type sharedProcessTracker interface {
	TrackProcess(leaseID string, pid int) error
	UntrackProcess(pid int)
}

type tailBuffer struct {
	mu      sync.Mutex
	buf     []byte
	max     int
	discard bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.discard {
		return len(p), nil
	}
	if t.max == 0 {
		t.max = 8 << 10
	}
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) Discard() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = nil
	t.discard = true
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

type serverProc struct {
	cmd       *exec.Cmd
	broker    *localexec.Client
	remotePID int
	key       string
	socket    string
	dir       string
	modelID   string
	embedding bool
	context   int // tokens
	// starts is where shortened chats start, by the hash of their first
	// message. Guarded by Manager.mu.
	starts  map[[sha256.Size]byte]int
	client  *http.Client
	done    chan struct{}
	waitErr error
	log     *tailBuffer
	// users counts Local requests in progress and uses counts all of them, so
	// the idle timer unloads only an executor unused since it was set. Both
	// are guarded by Manager.mu.
	users int
	uses  uint64
}

type Manager struct {
	cfg Config

	mu          sync.Mutex
	active      *serverProc // Local inference slot
	embed       *serverProc // Local embedding slot, so embedding keeps the chat model loaded
	shared      *serverProc // Shared donor slot (never uses uncapped local scope)
	localClient *localexec.Client
	// gpuAutoFailed is set when an automatic GPU start failed; later Local
	// starts go straight to CPU.
	gpuAutoFailed atomic.Bool
	// cardChecked is set once cardUsable said yes. Guarded by mu.
	cardChecked bool
	headers     sync.Map // model path to modelHeader
}

// offload is how many model layers an executor puts on the GPU.
type offload int

const (
	offloadNone offload = iota // -ngl 0, no GPU backend loaded
	offloadAuto                // -ngl auto: as many layers as fit
	offloadAll                 // -ngl 99 and the GPU check (strict mode)
)

// gpuFreeMiB is the graphics memory automatic offload leaves free when a model
// loads, for the desktop and other programs.
const gpuFreeMiB = 2048

// offloadFor keeps the small embedding model on the CPU in automatic mode, so
// it never shares the GPU with the chat model.
func (m *Manager) offloadFor(local, embedding bool) offload {
	switch {
	case m.cfg.GPU:
		return offloadAll
	case local && !embedding && m.cfg.GPUAuto && !m.cfg.NoGPU && !m.gpuAutoFailed.Load():
		return offloadAuto
	}
	return offloadNone
}

// GPUStatus reports the Local inference GPU mode for status and logs:
// "strict", "auto", "cpu-fallback" (auto failed) or "off".
func (m *Manager) GPUStatus() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.cfg.GPU:
		return "strict"
	case m.cfg.GPUAuto && m.gpuAutoFailed.Load():
		return "cpu-fallback"
	case m.cfg.GPUAuto:
		return "auto"
	}
	return "off"
}

func New(cfg Config) (*Manager, error) {
	if cfg.StateDir == "" {
		return nil, errors.New("infer: missing state dir")
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	if cfg.ContextSize <= 0 {
		cfg.ContextSize = defaultContext
	}
	if cfg.ContextSize > defaultContext {
		// A larger context pushes layers off a small graphics card.
		return nil, fmt.Errorf("infer: context %d exceeds the safe cap %d", cfg.ContextSize, defaultContext)
	}
	if cfg.FreeMemory == nil {
		cfg.FreeMemory = func() uint64 { return hardware.SampleSystem(cfg.StateDir).RAMAvailableBytes }
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 45 * time.Second
	}
	if cfg.IdleUnload <= 0 {
		cfg.IdleUnload = 10 * time.Minute
	}
	for _, arg := range cfg.ExtraArgs {
		if sensitiveExecutorArg(arg) {
			return nil, fmt.Errorf("infer: logging/prompt-dump executor arg not allowed: %s", arg)
		}
	}
	return &Manager{cfg: cfg}, nil
}

// sensitiveExecutorArg rejects executor arguments that could write prompt
// content to logs/files or raise verbosity enough to leak requests. The
// daemon always runs llama-server with --log-disable and discards runtime
// stdout/stderr (privacy spec 08 §6).
func sensitiveExecutorArg(arg string) bool {
	a := strings.ToLower(strings.TrimSpace(arg))
	return a == "-v" || a == "-lv" ||
		strings.HasPrefix(a, "--verbose") ||
		strings.HasPrefix(a, "--log-jsonl") ||
		strings.HasPrefix(a, "--log-prompts-dir") ||
		strings.HasPrefix(a, "--log-file") ||
		strings.HasPrefix(a, "--log-verbosity")
}

func (m *Manager) llamaPath() (string, error) {
	if m.cfg.LlamaServerPath != "" {
		return m.cfg.LlamaServerPath, nil
	}
	if env := os.Getenv("QUILTMESH_LLAMA_SERVER"); env != "" {
		return env, nil
	}
	path, err := exec.LookPath("llama-server")
	if err != nil {
		return "", errors.New("llama-server not found; set QUILTMESH_LLAMA_SERVER or pass -llama-server")
	}
	return path, nil
}

func randomKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// llamaEndpoint returns the llama-server --host/--port arguments plus the
// network and address the daemon's HTTP client should dial. Unix-domain
// sockets are used where available; Windows has no AF_UNIX in this path, so
// a loopback TCP port is taken instead. The port is reserved then closed
// immediately before llama-server binds it (single local executor,
// acceptable race).
func llamaEndpoint(socketDir string) (hostArg, portArg, network, addr string, err error) {
	if runtime.GOOS != "windows" {
		sock := filepath.Join(socketDir, "llama.sock")
		// sun_path holds at most 107 bytes plus NUL (103 on macOS).
		if len(sock) > 103 {
			return "", "", "", "", fmt.Errorf("executor socket path is too long (%d bytes, max 103): %s; use a shorter state directory", len(sock), sock)
		}
		return sock, "", "unix", sock, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", "", "", fmt.Errorf("reserve executor port: %w", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return "", "", "", "", errors.New("reserve executor port: not tcp")
	}
	addr = tcpAddr.String()
	_ = ln.Close()
	return "127.0.0.1", strconv.Itoa(tcpAddr.Port), "tcp", addr, nil
}

// defaultGPUVerify reports whether a PID currently holds GPU compute
// resources via nvidia-smi. It returns false when the process is absent
// from the compute-apps list or the sampler cannot attribute processes.
func defaultGPUVerify(ctx context.Context, pid int) bool {
	s := &hardware.NVIDIASampler{}
	sample, err := s.Sample(ctx)
	if err != nil || !sample.ProcessesKnown {
		return false
	}
	for _, p := range sample.Processes {
		if p.PID == pid {
			return true
		}
	}
	return false
}

func (m *Manager) buildArgs(host, port, modelPath string, embedding bool, mode offload, size contextPlan) []string {
	contextSize := size.size
	if size.fitArch != "" {
		contextSize = 0 // chosen by --fit
	}
	args := []string{
		"--host", host,
		"--no-webui",
		"--log-disable",
		"-m", modelPath,
		"-c", strconv.Itoa(contextSize),
	}
	if port != "" {
		args = append(args, "--port", port)
	}
	if embedding {
		// llama-server serves /embeddings only with --embedding (501 otherwise).
		args = append(args, "--embedding")
	}
	switch mode {
	case offloadAll:
		// Request full GPU offload; the post-start check fails closed if the
		// accelerator did not actually take the model.
		args = append(args, "-ngl", "99")
	case offloadAuto:
		// llama.cpp fits as many layers as the GPU holds, keeping the margin
		// free (--fit, on by default).
		args = append(args, "-ngl", "auto", "--fit-target", strconv.Itoa(gpuFreeMiB))
	default:
		args = append(args, "-ngl", "0")
	}
	args = append(args, m.cfg.ExtraArgs...)
	return args
}

func (m *Manager) slot(local, embedding bool) **serverProc {
	switch {
	case local && embedding:
		return &m.embed
	case local:
		return &m.active
	}
	return &m.shared
}

func (m *Manager) ensure(modelID, modelPath string, local, embedding bool) (*serverProc, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureLocked(modelID, modelPath, local, embedding)
}

// useLocal returns the Local executor for a model and keeps it loaded until
// release is called. It is unloaded once it has been unused for IdleUnload.
func (m *Manager) useLocal(modelID, modelPath string, embedding bool) (proc *serverProc, release func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	proc, err = m.ensureLocked(modelID, modelPath, true, embedding)
	if err != nil {
		return nil, nil, err
	}
	proc.users++
	proc.uses++
	return proc, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		proc.users--
		uses := proc.uses
		if proc.users == 0 {
			time.AfterFunc(m.cfg.IdleUnload, func() { m.unloadIdle(proc, uses) })
		}
	}, nil
}

func (m *Manager) unloadIdle(proc *serverProc, uses uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if proc.users > 0 || proc.uses != uses {
		return
	}
	for _, slot := range []**serverProc{&m.active, &m.embed} {
		if *slot == proc {
			stopSlotLocked(slot)
		}
	}
}

func (m *Manager) ensureLocked(modelID, modelPath string, local, embedding bool) (*serverProc, error) {
	slot := m.slot(local, embedding)
	if *slot != nil {
		select {
		case <-(*slot).done:
			cleanupSlotLocked(slot)
		default:
			// Reuse only when the model and the embedding-mode flag match;
			// --embedding changes the served routes.
			if (*slot).modelID == modelID && (*slot).embedding == embedding {
				return *slot, nil
			}
			stopSlotLocked(slot)
		}
	}
	proc, err := m.startLocked(modelID, modelPath, local, embedding)
	if err != nil {
		return nil, err
	}
	*slot = proc
	return proc, nil
}

func cleanupSlotLocked(slot **serverProc) {
	p := *slot
	if p == nil {
		return
	}
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
	*slot = nil
}

func stopSlotLocked(slot **serverProc) {
	p := *slot
	if p == nil {
		return
	}
	p.stop()
	cleanupSlotLocked(slot)
}

// Close stops Local and Shared executors, if any, and closes the local
// executor helper connection.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	stopSlotLocked(&m.active)
	stopSlotLocked(&m.embed)
	stopSlotLocked(&m.shared)
	if m.localClient != nil {
		m.localClient.Close()
		m.localClient = nil
	}
}

func (m *Manager) localExecutorClientLocked() (*localexec.Client, error) {
	if m.localClient != nil && !m.localClient.Closed() {
		return m.localClient, nil
	}
	if m.localClient != nil {
		m.localClient.Close()
		m.localClient = nil
	}
	c, err := localexec.Dial(m.cfg.LocalExecutorEndpoint)
	if err != nil {
		return nil, fmt.Errorf("local executor helper unavailable: %w", err)
	}
	m.localClient = c
	return c, nil
}

func (m *Manager) startLocked(modelID, modelPath string, local, embedding bool) (*serverProc, error) {
	mode := m.offloadFor(local, embedding)
	proc, err := m.startModeLocked(modelID, modelPath, local, embedding, mode)
	if err != nil && mode == offloadAuto {
		// A broken or sandbox-blocked GPU driver must not stop Local
		// inference: retry once on CPU without loading the GPU backend.
		m.gpuAutoFailed.Store(true)
		log.Printf("infer: GPU start failed, Local inference continues on CPU: %s", firstLine(err.Error()))
		return m.startModeLocked(modelID, modelPath, local, embedding, offloadNone)
	}
	if err == nil && mode == offloadAuto {
		log.Printf("infer: Local inference started with GPU offload (auto)")
	}
	return proc, err
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func (m *Manager) startModeLocked(modelID, modelPath string, local, embedding bool, mode offload) (*serverProc, error) {
	size := contextPlan{size: m.cfg.ContextSize}
	if local && !embedding {
		if mode == offloadAuto && !m.cardChecked {
			if err := m.cardUsable(); err != nil {
				return nil, fmt.Errorf("no usable graphics card: %w", err)
			}
			m.cardChecked = true
		}
		size = m.contextFor(modelPath, mode)
	}
	proc, err := m.startContextLocked(modelID, modelPath, local, embedding, mode, size)
	if err == nil && size.fitArch != "" {
		if proc.context, err = m.chosenContext(proc, size.size); err != nil {
			stopSlotLocked(&proc)
		}
	}
	if err != nil && size.size > m.cfg.ContextSize {
		log.Printf("infer: %d tokens of context did not work, trying %d: %s", size.size, m.cfg.ContextSize, firstLine(err.Error()))
		return m.startContextLocked(modelID, modelPath, local, embedding, mode, contextPlan{size: m.cfg.ContextSize})
	}
	return proc, err
}

var errExecutorPortTaken = errors.New("executor port taken")

const maxExecutorPortRetries = 3

func isPortBindFailure(logText string) bool {
	lower := strings.ToLower(logText)
	for _, phrase := range []string{
		"couldn't bind", "could not bind", "failed to bind", "bind http server socket",
		"address already in use", "only one usage of each socket address",
		"eaddrinuse", "wsaeaddrinuse",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func (m *Manager) startContextLocked(modelID, modelPath string, local, embedding bool, mode offload, size contextPlan) (*serverProc, error) {
	for attempt := 0; ; attempt++ {
		proc, err := m.startContextAttemptLocked(modelID, modelPath, local, embedding, mode, size)
		if err == nil || !errors.Is(err, errExecutorPortTaken) || attempt+1 >= maxExecutorPortRetries {
			return proc, err
		}
		log.Printf("infer: executor port was taken, trying another port")
	}
}

func (m *Manager) startContextAttemptLocked(modelID, modelPath string, local, embedding bool, mode offload, size contextPlan) (*serverProc, error) {
	llamaPath, err := m.llamaPath()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(modelPath); err != nil {
		return nil, fmt.Errorf("model file unavailable: %w", err)
	}
	key, err := randomKey()
	if err != nil {
		return nil, err
	}
	socketDir, err := os.MkdirTemp("", "quiltmesh-llama-")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socketDir, 0o700); err != nil {
		_ = os.RemoveAll(socketDir)
		return nil, err
	}
	// Unix sockets are used where the OS supports them; Windows llama-server
	// binds a loopback TCP port instead (no AF_UNIX in the MVP path).
	hostArg, portArg, dialNetwork, dialAddr, err := llamaEndpoint(socketDir)
	if err != nil {
		_ = os.RemoveAll(socketDir)
		return nil, err
	}
	socket := filepath.Join(socketDir, "llama.sock")
	logBuf := &tailBuffer{}
	proc := &serverProc{
		key:       key,
		socket:    socket,
		dir:       socketDir,
		modelID:   modelID,
		embedding: embedding,
		context:   size.size,
		done:      make(chan struct{}),
		log:       logBuf,
	}
	args := m.buildArgs(hostArg, portArg, modelPath, embedding, mode, size)
	if local && !embedding {
		if size.fitArch != "" {
			// --fit takes the longest context the model says it can have
			// that leaves the whole model on the card, and 4,096 tokens
			// before it moves layers off.
			args = append(args, "--fit-ctx", strconv.Itoa(defaultContext),
				"--override-kv", fmt.Sprintf("%s.context_length=int:%d", size.fitArch, size.size))
		}
		if mode == offloadNone || size.fitArch != "" {
			// One chat at a time has the whole context. The cache keeps earlier
			// chats for a quick return; llama-server would let it grow to 8 GiB.
			args = append(args, "-np", "1", "--cache-ram", strconv.Itoa(chatCacheMiB),
				"--ctx-checkpoints", strconv.Itoa(chatCheckpoints))
		}
		args = append(args, "--reasoning-budget", strconv.Itoa(replyTokens(size.size)/2), "--reasoning-budget-message", localThinkingEnd)
	}
	useBroker := local && m.cfg.LocalExecutorEndpoint != ""
	if useBroker {
		client, err := m.localExecutorClientLocked()
		if err != nil {
			_ = os.RemoveAll(socketDir)
			return nil, err
		}
		pid, err := client.SpawnWith(llamaPath, args, key,
			localexec.SpawnOptions{GPU: mode != offloadNone})
		if err != nil {
			_ = os.RemoveAll(socketDir)
			return nil, fmt.Errorf("local executor helper spawn: %w", err)
		}
		proc.broker = client
		proc.remotePID = pid
		exitCh := client.Wait(pid)
		go func() {
			ev := <-exitCh
			proc.waitErr = localexec.ExitError(ev)
			close(proc.done)
		}()
	} else {
		cmd := exec.Command(llamaPath, args...)
		cmd.Env = append(localexec.WithGPUBackend(os.Environ(), llamaPath, mode != offloadNone), "LLAMA_API_KEY="+key)
		cmd.Stdout = logBuf
		cmd.Stderr = logBuf
		setProcAttrs(cmd)
		if err := cmd.Start(); err != nil {
			_ = os.RemoveAll(socketDir)
			return nil, fmt.Errorf("start llama-server: %w", err)
		}
		if local {
			if err := moveProcessToCgroup(cmd.Process.Pid, m.cfg.LocalCgroupProcs); err != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				_ = os.RemoveAll(socketDir)
				return nil, fmt.Errorf("local executor cgroup: %w", err)
			}
		}
		proc.cmd = cmd
		go func() {
			proc.waitErr = cmd.Wait()
			close(proc.done)
		}()
	}
	proc.client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, dialNetwork, dialAddr)
		},
		DisableCompression: true,
	}}

	deadline := time.Now().Add(m.cfg.StartTimeout)
	for {
		select {
		case <-proc.done:
			_ = os.RemoveAll(socketDir)
			msg := strings.TrimSpace(logBuf.String())
			if isPortBindFailure(msg) {
				return nil, fmt.Errorf("%w: %v: %s", errExecutorPortTaken, proc.waitErr, msg)
			}
			return nil, fmt.Errorf("llama-server exited during startup: %v: %s", proc.waitErr, msg)
		default:
		}
		req, _ := http.NewRequest(http.MethodGet, "http://llama/health", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := proc.client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				// GPU is requested: the executor must actually hold GPU
				// compute resources. A missing/broken accelerator runtime
				// fails closed rather than silently running on CPU.
				if mode == offloadAll {
					verify := m.cfg.GPUVerify
					if verify == nil {
						verify = defaultGPUVerify
					}
					if !verify(context.Background(), proc.pid()) {
						proc.stop()
						_ = os.RemoveAll(socketDir)
						return nil, errors.New("infer: GPU requested but executor holds no GPU compute resources (refusing silent CPU fallback)")
					}
				}
				// Runtime executor output is never needed after startup;
				// discard it so a verbose/leaky server cannot retain prompt
				// content in the daemon's memory log tail.
				logBuf.Discard()
				return proc, nil
			}
		}
		if time.Now().After(deadline) {
			proc.stop()
			_ = os.RemoveAll(socketDir)
			msg := strings.TrimSpace(logBuf.String())
			if isPortBindFailure(msg) {
				return nil, fmt.Errorf("%w: %s", errExecutorPortTaken, msg)
			}
			return nil, fmt.Errorf("llama-server did not become healthy in %s: %s", m.cfg.StartTimeout, msg)
		}
		time.Sleep(120 * time.Millisecond)
	}
}

func (p *serverProc) pid() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return p.remotePID
}

// stopSharedProcess stops the cached Shared executor if it is proc, so a
// process that could not be registered with the resource monitor never keeps
// running unmetered.
func (m *Manager) stopSharedProcess(proc *serverProc) {
	m.mu.Lock()
	if m.shared == proc {
		stopSlotLocked(&m.shared)
	}
	m.mu.Unlock()
}

func (p *serverProc) stop() {
	select {
	case <-p.done:
		return
	default:
	}
	if p.broker != nil && p.remotePID > 0 {
		_ = p.broker.Stop(p.remotePID)
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
		}
		return
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Signal(os.Interrupt)
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		<-p.done
	}
}

// localReplyTokens is the least cap on one Local reply. A reasoning model's
// thoughts count toward it, so it leaves room for the answer after them.
const localReplyTokens = 2048

// replyTokens caps one Local reply at a quarter of a long context and half of
// the default one. Thoughts get half of the reply.
func replyTokens(contextSize int) int {
	return max(localReplyTokens, contextSize/4)
}

// localThinkingEnd is what llama-server ends thoughts with that used up their
// half of the reply.
const localThinkingEnd = "\n\nThat is enough thinking. I will give the answer now.\n"

// ErrMessageTooLong means the newest message alone does not fit the context.
var ErrMessageTooLong = errors.New("this message is too long for the model")

const (
	// messageOverheadTokens covers the role markers a chat template adds.
	messageOverheadTokens = 16
	// minReplyTokens is the least room worth starting a reply with.
	minReplyTokens = 256
)

// fitMessages leaves out the oldest messages of a conversation that would not
// leave room for a reply. System messages at the start and the newest message
// always stay.
func (m *Manager) fitMessages(ctx context.Context, proc *serverProc, messages []Message) ([]Message, error) {
	contextSize := proc.context
	budget := max(contextSize-replyTokens(contextSize), contextSize/2)
	// A token covers at least one byte, so a short conversation always fits.
	size := 0
	for _, msg := range messages {
		size += len(msg.Content) + messageOverheadTokens
	}
	if size <= budget {
		return messages, nil
	}
	count := func(msg Message) (int, error) {
		var out struct {
			Tokens []json.RawMessage `json:"tokens"`
		}
		if err := m.llamaRPC(ctx, proc, "/tokenize", map[string]any{"content": msg.Content}, &out); err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, errors.New("could not measure the conversation")
		}
		return len(out.Tokens) + messageOverheadTokens, nil
	}
	last := len(messages) - 1
	system := 0
	for system < last && messages[system].Role == "system" {
		system++
	}
	used, err := count(messages[last])
	if err != nil {
		return nil, err
	}
	for _, msg := range messages[:system] {
		n, err := count(msg)
		if err != nil {
			return nil, err
		}
		used += n
	}
	if used > contextSize-min(minReplyTokens, contextSize/4) {
		return nil, ErrMessageTooLong
	}
	room, history := budget-used, 0
	var fits []keptHistory
	start := last
	for start > system {
		n, err := count(messages[start-1])
		if err != nil {
			return nil, err
		}
		if history+n > room {
			break
		}
		history += n
		start--
		// Some chat templates refuse a conversation that starts with a reply.
		if messages[start].Role != "assistant" {
			fits = append(fits, keptHistory{start, history})
		}
	}
	if start > system {
		start = m.steadyStart(proc, messages, system, room, fits)
	}
	return append(messages[:system:system], messages[start:]...), nil
}

// Notices are optional callbacks about a Local reply, each called at most once.
type Notices struct {
	// Thinking reports that the model writes hidden thoughts first. Their text
	// is not passed on.
	Thinking func() error
	// Shortened reports that the oldest messages were left out.
	Shortened func() error
}

// Chat streams one Local inference completion from llama-server. onDelta
// receives content fragments as they arrive. A nil sampling uses the default.
// Local inference is never gated by donation caps/leases (11 §1); Shared donor
// execution uses ChatShared.
func (m *Manager) Chat(ctx context.Context, modelID, modelPath string, messages []Message, sampling *catalog.Sampling, notices Notices, onDelta func(string) error) error {
	return m.chatWithLimit(ctx, modelID, modelPath, messages, sampling, notices, 0, onDelta)
}

// ChatLimited is Chat with an optional reply length limit (0 uses the model's
// normal local reply budget). It backs the headless CLI's --max-tokens.
func (m *Manager) ChatLimited(ctx context.Context, modelID, modelPath string, messages []Message, sampling *catalog.Sampling, notices Notices, maxTokens uint64, onDelta func(string) error) error {
	return m.chatWithLimit(ctx, modelID, modelPath, messages, sampling, notices, maxTokens, onDelta)
}

func (m *Manager) chatWithLimit(ctx context.Context, modelID, modelPath string, messages []Message, sampling *catalog.Sampling, notices Notices, maxTokens uint64, onDelta func(string) error) error {
	if len(messages) == 0 {
		return errors.New("no messages")
	}
	proc, release, err := m.useLocal(modelID, modelPath, false)
	if err != nil {
		return err
	}
	defer release()
	fitted, err := m.fitMessages(ctx, proc, messages)
	if err != nil {
		return err
	}
	if len(fitted) < len(messages) && notices.Shortened != nil {
		if err := notices.Shortened(); err != nil {
			return err
		}
	}
	limit := uint64(replyTokens(proc.context))
	if maxTokens > 0 && maxTokens < limit {
		limit = maxTokens
	}
	return m.streamChatWithLogprobs(ctx, proc, fitted, sampling, limit, false, notices.Thinking, onDelta, nil, false, nil)
}

func (m *Manager) recordActivity(e activity.Event) {
	if m == nil || m.cfg.Activity == nil {
		return
	}
	if e.Time.IsZero() {
		if m.cfg.Now != nil {
			e.Time = m.cfg.Now().UTC()
		} else {
			e.Time = time.Now().UTC()
		}
	}
	_ = m.cfg.Activity.Add(e)
}

func (m *Manager) runShared(ctx context.Context, modelID, modelPath string, spec SharedSpec, run func(proc *serverProc, beforeDelta func() error, maxTokens uint64) error) error {
	if m.cfg.Governor == nil || m.cfg.SharedGuards == nil {
		return errors.New("shared executor: governor or guard state unavailable")
	}
	nowFn := m.cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	req := spec.Request
	req.LeaseID = spec.LeaseID
	guards := m.cfg.SharedGuards()
	decision := m.cfg.Governor.Admit(req, spec.Limits, guards, nowFn())
	if !decision.Admitted {
		reason := string(decision.Reason)
		if reason == "" {
			reason = "denied"
		}
		m.recordActivity(activity.Event{Kind: "inference", Outcome: "denied", Reason: reason})
		if decision.Queued {
			return fmt.Errorf("shared execution queued: %s", decision.Reason)
		}
		return fmt.Errorf("shared admission denied: %s", decision.Reason)
	}
	proc, err := m.ensure(modelID, modelPath, false, spec.Embedding)
	if err != nil {
		return err
	}
	if tracker, ok := m.cfg.Governor.(sharedProcessTracker); ok {
		pid := proc.pid()
		if pid <= 0 {
			m.stopSharedProcess(proc)
			m.recordActivity(activity.Event{Kind: "inference", Outcome: "stopped", Reason: "pid_unavailable"})
			return errors.New("shared execution: process pid unavailable")
		}
		if err := tracker.TrackProcess(spec.LeaseID, pid); err != nil {
			m.stopSharedProcess(proc)
			m.recordActivity(activity.Event{Kind: "inference", Outcome: "stopped", Reason: "monitor_unavailable"})
			return fmt.Errorf("shared execution: resource monitor tracking failed: %w", err)
		}
		defer tracker.UntrackProcess(pid)
	}
	// CPU duty is a share of total machine CPU time across all cores (06 #4),
	// while the executor is a child process whose CPU time we can measure.
	// Convert measured process CPU time to total-machine resource-time units
	// (CPU seconds / logical CPUs) before debiting the duty bucket. GPU duty
	// remains busy wall time.
	cores := float64(runtime.NumCPU())
	if cores < 1 {
		cores = 1
	}
	var lastCPU time.Duration
	cpuSampled := false
	if req.Resource == governor.ResourceCPU {
		lastCPU, cpuSampled = hardware.ProcessCPUTime(proc.pid())
	}
	last := nowFn()
	actualForInterval := func(wall time.Duration) time.Duration {
		if wall <= 0 {
			return 0
		}
		if req.Resource != governor.ResourceCPU {
			return wall
		}
		if cpuSampled {
			if cur, ok := hardware.ProcessCPUTime(proc.pid()); ok {
				delta := cur - lastCPU
				if delta < 0 {
					delta = 0
				}
				lastCPU = cur
				return time.Duration(float64(delta) / cores)
			}
		}
		// Fallback when process CPU accounting is unavailable: assume one busy
		// core, normalized to the machine's total CPU capacity.
		return time.Duration(float64(wall) / cores)
	}
	beforeDelta := func() error {
		now := nowFn()
		if elapsed := now.Sub(last); elapsed > 0 {
			if actual := actualForInterval(elapsed); actual > 0 {
				if _, err := m.cfg.Governor.DebitInterval(req.Resource, now, elapsed, actual); err != nil {
					return err
				}
			}
		}
		last = now
		ok, reason := m.cfg.Governor.CanStartQuantum(spec.LeaseID, req.Resource, m.cfg.SharedGuards(), now, req.FirstQuantum)
		if !ok {
			return fmt.Errorf("shared execution paused: %s", reason)
		}
		return nil
	}
	maxTokens := req.MaxOutputTokens
	if maxTokens == 0 {
		maxTokens = 512
	}
	started := nowFn()
	streamErr := run(proc, beforeDelta, maxTokens)
	// Charge the compute since the last checkpoint (the tail after the final
	// token, or a whole embedding forward) so every donated second counts
	// against the duty cap.
	if end := nowFn(); end.After(last) {
		if elapsed := end.Sub(last); elapsed > 0 {
			if actual := actualForInterval(elapsed); actual > 0 {
				_, _ = m.cfg.Governor.DebitInterval(req.Resource, end, elapsed, actual)
			}
		}
		last = end
	}
	duration := nowFn().Sub(started).Milliseconds()
	if duration < 0 {
		duration = 0
	}
	if streamErr != nil {
		m.recordActivity(activity.Event{Kind: "inference", Outcome: "stopped", Reason: "preempted", DurationMs: duration})
	} else {
		m.recordActivity(activity.Event{Kind: "inference", Outcome: "completed", DurationMs: duration})
		if m.cfg.OnSharedComplete != nil {
			m.cfg.OnSharedComplete(context.WithoutCancel(ctx), modelID)
		}
	}
	return streamErr
}

// ChatShared streams one Shared-mode donor completion under a governor lease,
// admission check and per-delta duty/preemption gate. It fails closed on
// missing governor/guard input, denial, foreground/battery/metered pause,
// Shared-mode off, lease expiry or duty exhaustion. Error messages carry only
// metadata reason codes, never prompts or outputs.
func (m *Manager) ChatShared(ctx context.Context, modelID, modelPath string, spec SharedSpec, messages []Message, onDelta func(string) error) error {
	if len(messages) == 0 {
		return errors.New("no messages")
	}
	return m.runShared(ctx, modelID, modelPath, spec, func(proc *serverProc, beforeDelta func() error, maxTokens uint64) error {
		return m.streamChat(ctx, proc, messages, maxTokens, onDelta, beforeDelta)
	})
}

// SharedTokenOutput is the token result plus optional per-step top-k
// logprobs captured from llama-server for spot-check comparisons. Logprobs
// are metadata-only and never logged or persisted.
type SharedTokenOutput struct {
	Tokens []uint64
	TopK   []sharedproto.TopKEntry
}

// ChatSharedTokens is the production token-oriented Shared donor executor
// entry point wired by sharednode. It detokenizes admitted input tokens via
// llama-server /detokenize, runs the existing governed ChatShared streaming
// path (admission/lease/duty/preemption/PID resource tracking), then tokenizes
// the reply with /tokenize and returns output token IDs. Prompts/replies are
// never logged or persisted; executor errors remain content-free metadata.
func (m *Manager) ChatSharedTokens(ctx context.Context, modelID, modelPath string, spec SharedSpec, inputTokens []uint64) ([]uint64, error) {
	out, err := m.chatSharedTokens(ctx, modelID, modelPath, spec, inputTokens, false)
	if err != nil {
		return nil, err
	}
	return out.Tokens, nil
}

// ChatSharedTokensLogprobs is ChatSharedTokens plus bounded top-k logprob
// capture (llama-server OpenAI-compatible logprobs response). It fails closed
// to tokens-only (no TopK) if the server or tokenizer cannot map top-k entries
// exactly; it never fabricates logprobs.
func (m *Manager) ChatSharedTokensLogprobs(ctx context.Context, modelID, modelPath string, spec SharedSpec, inputTokens []uint64) (SharedTokenOutput, error) {
	return m.chatSharedTokens(ctx, modelID, modelPath, spec, inputTokens, true)
}

type streamTopLogprob struct {
	ID      *uint64 `json:"id,omitempty"`
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
}

type streamLogprobToken struct {
	ID          *uint64            `json:"id,omitempty"`
	Token       string             `json:"token"`
	Logprob     float64            `json:"logprob"`
	TopLogprobs []streamTopLogprob `json:"top_logprobs"`
}

const (
	sharedLogprobsTopK       = 8
	sharedMaxLogprobEntries  = 8192
	sharedMaxTopTokenLookups = 256
)

func (m *Manager) chatSharedTokens(ctx context.Context, modelID, modelPath string, spec SharedSpec, inputTokens []uint64, captureLogprobs bool) (SharedTokenOutput, error) {
	if len(inputTokens) == 0 || len(inputTokens) > 8192 {
		return SharedTokenOutput{}, errors.New("shared executor: invalid input tokens")
	}
	var output SharedTokenOutput
	err := m.runShared(ctx, modelID, modelPath, spec, func(proc *serverProc, beforeDelta func() error, maxTokens uint64) error {
		var detok struct {
			Content string `json:"content"`
		}
		if err := m.llamaRPC(ctx, proc, "/detokenize", map[string]any{"tokens": inputTokens}, &detok); err != nil {
			return err
		}
		var collected strings.Builder
		messages := []Message{{Role: "user", Content: detok.Content}}
		detok.Content = ""
		var generated []streamLogprobToken
		onDelta := func(delta string) error {
			collected.WriteString(delta)
			return nil
		}
		var err error
		if captureLogprobs {
			err = m.streamChatWithLogprobs(ctx, proc, messages, nil, maxTokens, true, nil, onDelta, beforeDelta, true, func(tok streamLogprobToken) error {
				if len(generated) >= sharedMaxLogprobEntries {
					return errors.New("shared executor: too many logprob entries")
				}
				if len(tok.TopLogprobs) > 64 {
					return errors.New("shared executor: invalid logprob entry")
				}
				cp := streamLogprobToken{Token: tok.Token, Logprob: tok.Logprob, TopLogprobs: append([]streamTopLogprob(nil), tok.TopLogprobs...)}
				if tok.ID != nil {
					id := *tok.ID
					cp.ID = &id
				}
				for i := range cp.TopLogprobs {
					if tok.TopLogprobs[i].ID != nil {
						id := *tok.TopLogprobs[i].ID
						cp.TopLogprobs[i].ID = &id
					}
				}
				generated = append(generated, cp)
				return nil
			})
		} else {
			err = m.streamChatWithLogprobs(ctx, proc, messages, nil, maxTokens, true, nil, onDelta, beforeDelta, false, nil)
		}
		if err != nil {
			return err
		}
		text := collected.String()
		collected.Reset()
		var tok struct {
			Tokens []uint64 `json:"tokens"`
		}
		if err := m.llamaRPC(ctx, proc, "/tokenize", map[string]any{"content": text}, &tok); err != nil {
			return err
		}
		if len(tok.Tokens) == 0 || len(tok.Tokens) > 8192 {
			return errors.New("shared executor: invalid output tokens")
		}
		output.Tokens = append([]uint64(nil), tok.Tokens...)
		if captureLogprobs && len(generated) > 0 {
			output.TopK = m.sharedTopKEntries(ctx, proc, generated, output.Tokens)
		}
		return nil
	})
	if err != nil {
		return SharedTokenOutput{}, err
	}
	return output, nil
}

func fixedLogprob(lp float64) (int64, bool) {
	if math.IsNaN(lp) || math.IsInf(lp, 0) || lp > 1 || lp < -1000 {
		return 0, false
	}
	v := math.Round(lp * 1_000_000)
	if v > 1_000_000 {
		v = 1_000_000
	}
	if v < -1_000_000 {
		v = -1_000_000
	}
	return int64(v), true
}

func (m *Manager) resolveTokenPieceID(ctx context.Context, proc *serverProc, piece string, cache map[string]uint64, lookups *int) (uint64, bool) {
	if id, ok := cache[piece]; ok {
		return id, true
	}
	if piece == "" || *lookups >= sharedMaxTopTokenLookups {
		return 0, false
	}
	*lookups = *lookups + 1
	var tok struct {
		Tokens []uint64 `json:"tokens"`
	}
	if err := m.llamaRPC(ctx, proc, "/tokenize", map[string]any{"content": piece, "add_special": false}, &tok); err != nil {
		return 0, false
	}
	if len(tok.Tokens) != 1 || tok.Tokens[0] > math.MaxUint32 {
		return 0, false
	}
	cache[piece] = tok.Tokens[0]
	return tok.Tokens[0], true
}

func (m *Manager) sharedTopKEntries(ctx context.Context, proc *serverProc, generated []streamLogprobToken, outputTokens []uint64) []sharedproto.TopKEntry {
	if len(generated) == 0 || len(generated) != len(outputTokens) || len(generated) > sharedMaxLogprobEntries {
		return nil
	}
	pieceIDs := map[string]uint64{}
	lookups := 0
	out := make([]sharedproto.TopKEntry, 0, len(generated))
	for i, gen := range generated {
		chosenID := outputTokens[i]
		if gen.ID != nil {
			chosenID = *gen.ID
		}
		top, ok := m.sharedTopTokens(ctx, proc, gen, chosenID, pieceIDs, &lookups)
		if !ok {
			return nil
		}
		entry := sharedproto.TopKEntry{Step: uint64(i), Tokens: make([]uint64, 0, len(top)), Logprobs: make([]int64, 0, len(top))}
		for _, t := range top {
			entry.Tokens = append(entry.Tokens, t.ID)
			entry.Logprobs = append(entry.Logprobs, t.Logprob)
		}
		out = append(out, entry)
	}
	return out
}

// SharedTopToken is one top-k alternative of a streamed Shared token: its id
// and its logprob scaled by 1e6 (the protocol's fixed-point logprob).
type SharedTopToken struct {
	ID      uint64
	Logprob int64
}

// sharedTopTokens maps one generated token's logprob entry to its chosen id
// plus top alternatives, best first, at most 64. Alternatives without an id
// are resolved with a bounded per-piece /tokenize; ok is false when any
// cannot be mapped exactly.
func (m *Manager) sharedTopTokens(ctx context.Context, proc *serverProc, gen streamLogprobToken, chosenID uint64, pieceIDs map[string]uint64, lookups *int) ([]SharedTopToken, bool) {
	if chosenID > math.MaxUint32 || len(gen.TopLogprobs) > 64 {
		return nil, false
	}
	best := map[uint64]float64{}
	add := func(id uint64, lp float64) bool {
		if id > math.MaxUint32 {
			return false
		}
		if prev, ok := best[id]; !ok || lp > prev {
			best[id] = lp
		}
		return true
	}
	if !add(chosenID, gen.Logprob) {
		return nil, false
	}
	for _, top := range gen.TopLogprobs {
		var id uint64
		ok := false
		if top.ID != nil {
			id, ok = *top.ID, true
		} else {
			id, ok = m.resolveTokenPieceID(ctx, proc, top.Token, pieceIDs, lookups)
		}
		if !ok || !add(id, top.Logprob) {
			return nil, false
		}
	}
	type candidate struct {
		id uint64
		lp float64
	}
	cands := make([]candidate, 0, len(best))
	for id, lp := range best {
		cands = append(cands, candidate{id: id, lp: lp})
	}
	sort.Slice(cands, func(a, b int) bool {
		if cands[a].lp != cands[b].lp {
			return cands[a].lp > cands[b].lp
		}
		return cands[a].id < cands[b].id
	})
	if len(cands) > 64 {
		cands = cands[:64]
	}
	out := make([]SharedTopToken, 0, len(cands))
	for _, cand := range cands {
		lp, ok := fixedLogprob(cand.lp)
		if !ok {
			return nil, false
		}
		out = append(out, SharedTopToken{ID: cand.id, Logprob: lp})
	}
	return out, true
}

// ChatSharedTokensStream runs one governed Shared donor completion and calls
// emit with each generated token id as soon as llama-server streams it, with
// its top-k alternatives (nil when they cannot be mapped exactly). It always
// asks for logprobs, because they carry the token ids; a generated token
// without an id fails the request rather than being guessed. The reply text
// is discarded as it arrives. On cancellation it returns ctx.Err().
func (m *Manager) ChatSharedTokensStream(ctx context.Context, modelID, modelPath string, spec SharedSpec, inputTokens []uint64, emit func(id uint64, top []SharedTopToken) error) error {
	if len(inputTokens) == 0 || len(inputTokens) > 8192 {
		return errors.New("shared executor: invalid input tokens")
	}
	err := m.runShared(ctx, modelID, modelPath, spec, func(proc *serverProc, beforeDelta func() error, maxTokens uint64) error {
		var detok struct {
			Content string `json:"content"`
		}
		if err := m.llamaRPC(ctx, proc, "/detokenize", map[string]any{"tokens": inputTokens}, &detok); err != nil {
			return err
		}
		messages := []Message{{Role: "user", Content: detok.Content}}
		detok.Content = ""
		pieceIDs := map[string]uint64{}
		lookups := 0
		emitted := 0
		check := &streamCheck{}
		err := m.streamChatWithLogprobs(ctx, proc, messages, nil, maxTokens, true, nil, func(string) error { return nil }, beforeDelta, true,
			func(tok streamLogprobToken) error {
				if tok.ID == nil || *tok.ID > math.MaxUint32 {
					return errors.New("shared executor: streamed token without id")
				}
				if emitted >= sharedMaxLogprobEntries {
					return errors.New("shared executor: too many output tokens")
				}
				emitted++
				top, ok := m.sharedTopTokens(ctx, proc, tok, *tok.ID, pieceIDs, &lookups)
				if !ok {
					top = nil
				}
				return emit(*tok.ID, top)
			}, check)
		if err != nil {
			return err
		}
		// llama-server reports how many tokens it generated; every one
		// must have reached emit with its id.
		if check.PredictedN != nil && *check.PredictedN != uint64(emitted) {
			return errors.New("shared executor: streamed token ids do not match the generated count")
		}
		return nil
	})
	if ctxErr := ctx.Err(); err != nil && ctxErr != nil {
		return ctxErr
	}
	return err
}

func (m *Manager) llamaRPC(ctx context.Context, proc *serverProc, path string, payload any, dst any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return errors.New("shared execution: encode executor request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://llama"+path, bytes.NewReader(raw))
	if err != nil {
		return errors.New("shared execution: create executor request")
	}
	req.Header.Set("Authorization", "Bearer "+proc.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := proc.client.Do(req)
	if err != nil {
		m.invalidate(ctx, proc)
		return errors.New("shared execution: executor request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("shared execution: executor returned %s", resp.Status)
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		return errors.New("shared execution: decode executor response")
	}
	return nil
}

func (m *Manager) streamChat(ctx context.Context, proc *serverProc, messages []Message, maxTokens uint64, onDelta func(string) error, beforeDelta func() error) error {
	return m.streamChatWithLogprobs(ctx, proc, messages, nil, maxTokens, false, nil, onDelta, beforeDelta, false, nil)
}

// streamChatWithLogprobs streams one chat completion. rawText asks
// llama-server for the raw generated text (reasoning_format "none"), so a
// reasoning model's thoughts stay in delta.content: the Shared token path
// must return every generated token, and its top-k logprobs cover them all.
// Otherwise thoughts arrive as delta.reasoning_content and are not passed to
// onDelta, but they still pass the beforeDelta duty/preemption gate, and the
// first one calls onThinking when it is set.
// streamCheck makes streamChatWithLogprobs strict about token ids: a chunk
// with generated text but no logprob entries fails, and the final chunk's
// timings.predicted_n, when present, is stored in PredictedN.
type streamCheck struct {
	PredictedN *uint64
}

func (m *Manager) streamChatWithLogprobs(ctx context.Context, proc *serverProc, messages []Message, sampling *catalog.Sampling, maxTokens uint64, rawText bool, onThinking func() error, onDelta func(string) error, beforeDelta func() error, captureLogprobs bool, onLogprob func(streamLogprobToken) error, check ...*streamCheck) error {
	var strict *streamCheck
	if len(check) > 0 {
		strict = check[0]
	}
	payload := map[string]any{
		"messages":    messages,
		"stream":      true,
		"max_tokens":  maxTokens,
		"temperature": 0.3,
	}
	if sampling != nil {
		payload["temperature"] = sampling.Temperature
		payload["top_p"] = sampling.TopP
		payload["top_k"] = sampling.TopK
		payload["min_p"] = sampling.MinP
		payload["presence_penalty"] = sampling.PresencePenalty
		if sampling.ThinkingStart != "" {
			payload["reasoning_budget_tokens"] = replyTokens(proc.context) / 2
			payload["reasoning_budget_start_tag"] = sampling.ThinkingStart
			payload["reasoning_budget_end_tag"] = sampling.ThinkingEnd
			payload["reasoning_budget_message"] = localThinkingEnd
		}
	}
	if rawText {
		payload["reasoning_format"] = "none"
	}
	if captureLogprobs {
		payload["logprobs"] = true
		payload["top_logprobs"] = sharedLogprobsTopK
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://llama/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+proc.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := proc.client.Do(req)
	if err != nil {
		m.invalidate(ctx, proc)
		return fmt.Errorf("executor request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Never surface or retain executor error bodies: a server error
		// could echo prompt content. Status code only (privacy spec 08 §6).
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("executor returned %s", resp.Status)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			return nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
				Logprobs *struct {
					Content []streamLogprobToken `json:"content"`
				} `json:"logprobs"`
			} `json:"choices"`
			Error   any `json:"error"`
			Timings *struct {
				PredictedN *uint64 `json:"predicted_n"`
			} `json:"timings"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return fmt.Errorf("decode executor stream: %w", err)
		}
		if chunk.Error != nil {
			// Error payloads from the runtime could echo input; keep it
			// content-free (privacy spec 08 §6).
			return errors.New("executor stream error")
		}
		if strict != nil && chunk.Timings != nil && chunk.Timings.PredictedN != nil {
			n := *chunk.Timings.PredictedN
			strict.PredictedN = &n
		}
		for _, choice := range chunk.Choices {
			if strict != nil && (choice.Delta.Content != "" || choice.Delta.ReasoningContent != "") &&
				(choice.Logprobs == nil || len(choice.Logprobs.Content) == 0) {
				return errors.New("executor stream: generated text without token ids")
			}
			if captureLogprobs && onLogprob != nil && choice.Logprobs != nil {
				for _, tok := range choice.Logprobs.Content {
					if err := onLogprob(tok); err != nil {
						return err
					}
				}
			}
			if choice.Delta.ReasoningContent != "" && onThinking != nil {
				if err := onThinking(); err != nil {
					return err
				}
				onThinking = nil
			}
			if choice.Delta.Content == "" && choice.Delta.ReasoningContent != "" && beforeDelta != nil {
				if err := beforeDelta(); err != nil {
					return err
				}
			}
			if choice.Delta.Content != "" {
				if beforeDelta != nil {
					if err := beforeDelta(); err != nil {
						return err
					}
				}
				if err := onDelta(choice.Delta.Content); err != nil {
					return err
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		m.invalidate(ctx, proc)
		return err
	}
	return nil
}

// invalidate stops an executor whose request failed, so the next request
// starts a new one. A Local executor stays loaded when the request was only
// cancelled.
func (m *Manager) invalidate(ctx context.Context, p *serverProc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil && p != m.shared {
		return
	}
	for _, slot := range []**serverProc{&m.active, &m.embed, &m.shared} {
		if *slot == p {
			stopSlotLocked(slot)
			return
		}
	}
}

// ActiveSocketDirForTest returns the active socket directory, if any.
func (m *Manager) ActiveSocketDirForTest() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != nil {
		return m.active.dir
	}
	if m.shared != nil {
		return m.shared.dir
	}
	return ""
}
