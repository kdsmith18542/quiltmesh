//go:build darwin

package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
)

const (
	darwinSandboxExec = "/usr/bin/sandbox-exec"
	darwinTaskpolicy  = "/usr/sbin/taskpolicy"
)

// darwinSupervisor implements the macOS S5 adapter: a Seatbelt profile
// (deny by default, exec limited to the daemon/executor directories),
// background QoS via taskpolicy, and a governor watchdog that tracks the
// process tree (including processes that leave the tree but run binaries
// from the executor directories), pauses it to hold the CPU share and kills
// it at the memory limit. macOS has no unprivileged kernel CPU/memory cap,
// so the report names the watchdog honestly rather than claiming a kernel
// cgroup/Job Object limit. Without cgo/libproc process metrics the watchdog
// layer is reported unavailable and the sandbox remains enforced.

type Handle struct {
	mu           sync.Mutex
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	report       Report
	limits       Limits
	execDirs     []string
	rootPID      int
	started      time.Time
	done         chan struct{}
	waitErr      error
	stopOnce     sync.Once
	memoryKilled bool
	local        *darwinLocalHelper
	localRootPID int
	// stagePIDs receives qm-stage-exec helpers the stage broker launched
	// for the daemon; the watchdog counts them in the daemon's envelope.
	stagePIDs *pidSet
}

type darwinLocalHelper struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	done     chan struct{}
	stopOnce sync.Once
}

func (l *darwinLocalHelper) stop(timeout time.Duration) {
	if l == nil {
		return
	}
	l.stopOnce.Do(func() {
		if l.stdin != nil {
			_ = l.stdin.Close()
		}
		killGroup := func(sig syscall.Signal) {
			if l.cmd == nil || l.cmd.Process == nil {
				return
			}
			pid := l.cmd.Process.Pid
			_ = syscall.Kill(-pid, sig)
			_ = syscall.Kill(pid, sig)
		}
		killGroup(syscall.SIGTERM)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-l.done:
			return
		case <-timer.C:
		}
		killGroup(syscall.SIGKILL)
		killGroup(syscall.SIGCONT)
		select {
		case <-l.done:
		case <-time.After(2 * time.Second):
			if l.cmd != nil && l.cmd.Process != nil {
				_ = l.cmd.Process.Kill()
			}
			select {
			case <-l.done:
			case <-time.After(time.Second):
			}
		}
	})
}

func randomLocalName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "quiltmesh-local-" + hex.EncodeToString(b[:]), nil
}

// startDarwinLocalHelper starts the helper with one end of a Unix
// socketpair on fd 3 and returns the other end for the daemon's ExtraFiles.
// Passing fds avoids macOS sockaddr_un's ~104-byte path limit and Seatbelt
// socket-bind path rules for long per-user temp directories.
func startDarwinLocalHelper(cfg Config, profile string, sandboxOK bool) (*darwinLocalHelper, *os.File, error) {
	if strings.TrimSpace(cfg.LocalExecutorPath) == "" {
		return nil, nil, errors.New("llama-server path unavailable for local executor helper")
	}
	name, err := randomLocalName()
	if err != nil {
		return nil, nil, err
	}
	tmpDir := filepath.Join(cfg.DaemonStateDir, "tmp")
	readyPath := filepath.Join(tmpDir, name+".ready")
	_ = os.Remove(readyPath)
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("local executor socketpair: %w", err)
	}
	helperFile := os.NewFile(uintptr(fds[0]), "localexec-helper")
	daemonFile := os.NewFile(uintptr(fds[1]), "localexec-daemon")
	if helperFile == nil || daemonFile == nil {
		if helperFile != nil {
			_ = helperFile.Close()
		}
		if daemonFile != nil {
			_ = daemonFile.Close()
		}
		return nil, nil, errors.New("local executor socketpair files")
	}
	readyOK := false
	defer func() {
		if !readyOK {
			_ = daemonFile.Close()
			_ = os.Remove(readyPath)
		}
	}()
	endpoint := "fd:3"
	helperArgs := []string{
		cfg.InnerBinary, "local-executor-helper",
		"-endpoint", endpoint,
		"-exec", cfg.LocalExecutorPath,
		"-ready", readyPath,
	}
	argv := make([]string, 0, len(helperArgs)+4)
	if sandboxOK {
		argv = append(argv, darwinSandboxExec, "-p", profile)
	}
	argv = append(argv, helperArgs...)
	cmd := exec.Command(argv[0], argv[1:]...)
	env := append([]string(nil), cfg.Env...)
	env = envValueWith(env, "TMPDIR", tmpDir)
	cmd.Env = env
	cmd.Stdout = io.Discard
	cmd.Stderr = cfg.Stderr
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	cmd.ExtraFiles = []*os.File{helperFile}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = helperFile.Close()
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = helperFile.Close()
		return nil, nil, err
	}
	_ = helperFile.Close()
	local := &darwinLocalHelper{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(local.done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if st, statErr := os.Stat(readyPath); statErr == nil && !st.IsDir() {
			readyOK = true
			return local, daemonFile, nil
		}
		select {
		case <-local.done:
			local.stop(time.Second)
			_ = daemonFile.Close()
			return nil, nil, errors.New("local executor helper exited before ready")
		default:
		}
		if time.Now().After(deadline) {
			local.stop(2 * time.Second)
			_ = daemonFile.Close()
			return nil, nil, errors.New("local executor helper did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func darwinPathVariants(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
		if real, err := filepath.EvalSymlinks(p); err == nil && real != p && !seen[real] {
			seen[real] = true
			out = append(out, real)
		}
	}
	for _, p := range paths {
		add(p)
	}
	sort.Strings(out)
	return out
}

func darwinPolicyFor(cfg Config) seatbeltPolicy {
	execDirs := append([]string{}, cfg.ExecDirs...)
	execDirs = append(execDirs, filepath.Dir(cfg.Command[0]))
	state := cfg.DaemonStateDir
	if real, err := filepath.EvalSymlinks(state); err == nil && real != "" {
		state = real
	}
	return seatbeltPolicy{
		StateDir:       state,
		ExecDirs:       darwinPathVariants(execDirs),
		ReadOnlyDirs:   darwinPathVariants(cfg.ExtraReadOnly),
		ReadOnlyFiles:  darwinPathVariants(cfg.ExtraROFiles),
		ReadWriteFiles: darwinPathVariants(cfg.ExtraRWFiles),
		LoopbackPorts:  append([]uint16(nil), cfg.ConnectPorts...),
		GPU:            cfg.GPU,
	}
}

func darwinProfileFor(cfg Config) string {
	return BuildSeatbeltProfile(darwinPolicyFor(cfg))
}

func darwinExecutable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func darwinPreflightSeatbelt(profile string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, darwinSandboxExec, "-p", profile, "/usr/bin/true").CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg != "" {
			return fmt.Errorf("sandbox-exec preflight failed: %v: %s", err, msg)
		}
		return fmt.Errorf("sandbox-exec preflight failed: %w", err)
	}
	return nil
}

// Start launches the daemon under Seatbelt + background QoS + the watchdog
// where supported, degrading individual layers honestly when unavailable.
func Start(cfg Config) (*Handle, error) {
	var err error
	cfg, err = normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DaemonStateDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(cfg.DaemonStateDir, 0o700); err != nil {
		return nil, err
	}
	tmpDir := filepath.Join(cfg.DaemonStateDir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(tmpDir, 0o700)

	policy := darwinPolicyFor(cfg)
	profile := BuildSeatbeltProfile(policy)
	seatbeltReason := ""
	sandboxOK := darwinExecutable(darwinSandboxExec)
	if !sandboxOK {
		seatbeltReason = "sandbox-exec not found"
	} else {
		// Validate SBPL parsing/availability with the same policy plus
		// /usr/bin so the preflight /usr/bin/true target is executable.
		preflightPolicy := policy
		preflightPolicy.ExecDirs = append(append([]string{}, policy.ExecDirs...), "/usr/bin")
		if err := darwinPreflightSeatbelt(BuildSeatbeltProfile(preflightPolicy)); err != nil {
			sandboxOK = false
			seatbeltReason = err.Error()
		}
	}
	taskpolicyOK := darwinExecutable(darwinTaskpolicy)
	qosReason := ""
	if !taskpolicyOK {
		qosReason = "taskpolicy not found"
	}
	watchdogOK := procMetricsAvailable && (cfg.CPUPct > 0 || cfg.MemoryBytes > 0)
	watchdogReason := ""
	if !procMetricsAvailable {
		watchdogReason = "process metrics unavailable (built without cgo/libproc)"
	} else if !watchdogOK {
		watchdogReason = "no CPU/memory limit configured"
	}
	var local *darwinLocalHelper
	var localDaemonFile *os.File
	localEndpoint := ""
	localReason := ""
	if strings.TrimSpace(cfg.LocalExecutorPath) == "" {
		localReason = "llama-server path unavailable for local executor helper"
	} else if helper, daemonFile, err := startDarwinLocalHelper(cfg, profile, sandboxOK); err != nil {
		localReason = err.Error()
	} else {
		local = helper
		localDaemonFile = daemonFile
		localEndpoint = "fd:3"
		cfg.LocalExecutorActive = true
	}
	if !cfg.LocalExecutorActive {
		cfg.LocalExecutorReason = localReason
	}

	// Seatbelt cannot nest, so the sandboxed daemon cannot confine its
	// qm-stage-exec helpers itself; this unconfined process launches them
	// under the stage profile through the broker on an inherited socket.
	stagePIDs := &pidSet{}
	var stageDaemonFile *os.File
	if sandboxOK {
		if scfg, ok := stageBrokerConfig(cfg); ok {
			if brokerEnd, daemonEnd, err := stagebroker.NewSocketPair(); err == nil {
				scfg.OnSpawn = stagePIDs.add
				go func() { _ = stagebroker.Serve(brokerEnd, scfg) }()
				stageDaemonFile = daemonEnd
			}
		}
	}
	closeStageFile := func() {
		if stageDaemonFile != nil {
			_ = stageDaemonFile.Close()
		}
	}

	argv := make([]string, 0, len(cfg.Command)+5)
	if taskpolicyOK {
		argv = append(argv, darwinTaskpolicy, "-b")
	}
	if sandboxOK {
		argv = append(argv, darwinSandboxExec, "-p", profile)
	}
	argv = append(argv, cfg.Command...)
	cmd := exec.Command(argv[0], argv[1:]...)
	env := append([]string(nil), cfg.Env...)
	env = envValueWith(env, "TMPDIR", tmpDir)
	if localEndpoint != "" {
		env = envValueWith(env, "QUILTMESH_LOCAL_EXECUTOR_ENDPOINT", localEndpoint)
	}
	cmd.Env = env
	cmd.Stdout = cfg.Stdout
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	cmd.Stderr = cfg.Stderr
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if localDaemonFile != nil {
		cmd.ExtraFiles = []*os.File{localDaemonFile}
	}
	if stageDaemonFile != nil {
		cmd.Env = envValueWith(cmd.Env, stagebroker.EnvVar, stagebroker.Endpoint(3+len(cmd.ExtraFiles)))
		cmd.ExtraFiles = append(cmd.ExtraFiles, stageDaemonFile)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		if localDaemonFile != nil {
			_ = localDaemonFile.Close()
		}
		closeStageFile()
		local.stop(time.Second)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		if localDaemonFile != nil {
			_ = localDaemonFile.Close()
		}
		closeStageFile()
		local.stop(time.Second)
		return nil, err
	}
	if localDaemonFile != nil {
		_ = localDaemonFile.Close()
	}
	// The daemon holds its copy; dropping ours lets the broker see EOF (and
	// kill every helper) when the daemon exits.
	closeStageFile()

	layers := []Layer{}
	if sandboxOK {
		layers = append(layers, Layer{Name: "seatbelt", Status: StatusEnforced})
	} else {
		layers = append(layers, Layer{Name: "seatbelt", Status: StatusUnavailable, Reason: seatbeltReason})
	}
	if taskpolicyOK {
		layers = append(layers, Layer{Name: "qos", Status: StatusEnforced})
	} else {
		layers = append(layers, Layer{Name: "qos", Status: StatusUnavailable, Reason: qosReason})
	}
	if watchdogOK {
		layers = append(layers, Layer{Name: "watchdog", Status: StatusEnforced})
	} else {
		layers = append(layers, Layer{Name: "watchdog", Status: StatusUnavailable, Reason: watchdogReason})
	}
	if cfg.LocalExecutorActive {
		layers = append(layers, Layer{Name: "local-executor", Status: StatusEnforced})
	} else {
		reason := cfg.LocalExecutorReason
		if reason == "" {
			reason = "local executor helper unavailable"
		}
		layers = append(layers, Layer{Name: "local-executor", Status: StatusUnavailable, Reason: reason})
	}
	rep := FinalizeReport(Report{
		Platform:         runtime.GOOS,
		Layers:           layers,
		CPULimitPct:      cfg.CPUPct,
		MemoryLimitMiB:   cfg.MemoryBytes >> 20,
		MemoryLimitBytes: cfg.MemoryBytes,
		BindPort:         cfg.BindPort,
		ConnectPorts:     append([]uint16(nil), cfg.ConnectPorts...),
		GPU:              cfg.GPU,
		Supervised:       true,
	})
	execDirs := darwinPathVariants(append(append([]string{}, cfg.ExecDirs...), filepath.Dir(cfg.Command[0])))
	h := &Handle{
		cmd:       cmd,
		stdin:     stdin,
		report:    rep,
		limits:    Limits{CPUPct: cfg.CPUPct, MemoryBytes: cfg.MemoryBytes, TasksMax: cfg.TasksMax},
		execDirs:  execDirs,
		rootPID:   cmd.Process.Pid,
		started:   time.Now(),
		done:      make(chan struct{}),
		local:     local,
		stagePIDs: stagePIDs,
	}
	if local != nil && local.cmd != nil && local.cmd.Process != nil {
		h.localRootPID = local.cmd.Process.Pid
	}
	exitCh := make(chan struct{})
	go func() {
		err := cmd.Wait()
		h.mu.Lock()
		h.waitErr = err
		h.mu.Unlock()
		close(exitCh)
	}()
	go func() {
		h.watch(exitCh)
		close(h.done)
	}()
	return h, nil
}

// watch enforces the CPU share and memory limit until the root process exits.
// It also performs a final sweep so processes that escaped the process tree
// (new session, reparented to launchd) but ran a binary from the executor
// directories are killed with the run.
func (h *Handle) watch(exitCh <-chan struct{}) {
	if !procMetricsAvailable {
		<-exitCh
		return
	}
	type watched struct {
		alive bool
		cpu   time.Duration
		mem   uint64
	}
	tree := map[int]*watched{h.rootPID: {alive: true}}
	seen := map[int]bool{}
	localTree := map[int]bool{}
	for p := range procParents() {
		if p != h.rootPID {
			seen[p] = true
		}
	}
	prefixes := make([]string, 0, len(h.execDirs))
	for _, d := range h.execDirs {
		d = strings.TrimRight(d, string(os.PathSeparator))
		if d != "" {
			prefixes = append(prefixes, d+string(os.PathSeparator))
		}
	}
	matchesExecDir := func(path string) bool {
		if path == "" {
			return false
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(path, prefix) {
				return true
			}
		}
		return false
	}
	signalAll := func(sig syscall.Signal) {
		for pid, t := range tree {
			if pid != os.Getpid() && t.alive {
				_ = syscall.Kill(pid, sig)
			}
		}
	}
	scan := func() {
		parents := procParents()
		children := map[int][]int{}
		for pid, ppid := range parents {
			children[ppid] = append(children[ppid], pid)
		}
		if h.localRootPID > 0 {
			visited := map[int]bool{}
			queue := []int{h.localRootPID}
			for len(queue) > 0 {
				pid := queue[0]
				queue = queue[1:]
				if visited[pid] {
					continue
				}
				visited[pid] = true
				localTree[pid] = true
				queue = append(queue, children[pid]...)
			}
		}
		for _, pid := range h.stagePIDs.drain() {
			if _, ok := tree[pid]; !ok && pid != os.Getpid() {
				tree[pid] = &watched{alive: true}
				seen[pid] = true
			}
		}
		for pid, ppid := range parents {
			if localTree[pid] {
				seen[pid] = true
				continue
			}
			if _, ok := tree[pid]; ok {
				continue
			}
			if t, ok := tree[ppid]; ok && t.alive {
				tree[pid] = &watched{alive: true}
				seen[pid] = true
				continue
			}
			if !seen[pid] {
				seen[pid] = true
				if pid != os.Getpid() && matchesExecDir(procExePath(pid)) {
					tree[pid] = &watched{alive: true}
				}
			}
		}
	}
	currentLimits := func() Limits {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.limits
	}
	markMemoryKill := func() {
		h.mu.Lock()
		h.memoryKilled = true
		h.mu.Unlock()
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	stopped := false
	killedForMemory := false
	for {
		select {
		case <-exitCh:
			// Kill anything left over, including orphans tracked by binary
			// location and the local-executor helper subtree (which is exempt
			// from donation caps while running, but must not outlive the daemon).
			scan()
			for pid, t := range tree {
				if pid == os.Getpid() || !t.alive {
					continue
				}
				_ = syscall.Kill(pid, syscall.SIGKILL)
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}
			for pid := range localTree {
				if pid == os.Getpid() {
					continue
				}
				_ = syscall.Kill(pid, syscall.SIGKILL)
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}
			return
		case <-ticker.C:
			scan()
			var cpu time.Duration
			var mem uint64
			for pid, t := range tree {
				if !t.alive {
					cpu += t.cpu
					continue
				}
				c, m, ok := procUsage(pid)
				if !ok {
					t.alive = false
					t.mem = 0
					cpu += t.cpu
					continue
				}
				t.cpu, t.mem = c, m
				cpu += c
				mem += m
			}
			lim := currentLimits()
			if !killedForMemory && lim.MemoryBytes > 0 && mem > lim.MemoryBytes {
				killedForMemory = true
				markMemoryKill()
				signalAll(syscall.SIGKILL)
				signalAll(syscall.SIGCONT)
				continue
			}
			if lim.CPUPct > 0 {
				share := lim.CPUPct / 100 * float64(runtime.NumCPU())
				burst := time.Duration(share * float64(200*time.Millisecond))
				allowed := time.Duration(share*float64(time.Since(h.started))) + burst
				if !stopped && cpu > allowed {
					signalAll(syscall.SIGSTOP)
					stopped = true
				} else if stopped && cpu <= allowed {
					signalAll(syscall.SIGCONT)
					stopped = false
				}
			}
		}
	}
}

func (h *Handle) Report() Report {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.report
}

func (h *Handle) Done() <-chan struct{} { return h.done }

func (h *Handle) Err() error {
	<-h.done
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.memoryKilled && h.waitErr != nil {
		return fmt.Errorf("supervisor: process tree killed after exceeding memory limit: %w", h.waitErr)
	}
	return h.waitErr
}

// UpdateLimits changes the live CPU share and memory limit enforced by the
// watchdog. It fails if the watchdog layer is unavailable.
func (h *Handle) UpdateLimits(limits Limits) error {
	if h == nil {
		return errors.New("supervisor: nil handle")
	}
	if limits.CPUPct <= 0 || limits.MemoryBytes == 0 {
		return errors.New("supervisor: invalid limits")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if layer, ok := h.report.LayerStatusOf("watchdog"); !ok || layer.Status != StatusEnforced {
		return errors.New("supervisor: macOS watchdog unavailable")
	}
	h.limits.CPUPct = limits.CPUPct
	h.limits.MemoryBytes = limits.MemoryBytes
	if limits.TasksMax > 0 {
		h.limits.TasksMax = limits.TasksMax
	}
	h.report.CPULimitPct = limits.CPUPct
	h.report.MemoryLimitBytes = limits.MemoryBytes
	h.report.MemoryLimitMiB = limits.MemoryBytes >> 20
	h.report = FinalizeReport(h.report)
	return nil
}

// Stop closes stdin (the daemon's -watch-stdin path), sends SIGTERM to the
// process group, and after timeout kills the group; the monitor performs the
// final tracked-orphan sweep.
func (h *Handle) Stop(timeout time.Duration) {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		h.mu.Lock()
		stdin := h.stdin
		root := h.rootPID
		h.mu.Unlock()
		if stdin != nil {
			_ = stdin.Close()
		}
		killGroup := func(sig syscall.Signal) {
			if root <= 0 {
				return
			}
			_ = syscall.Kill(-root, sig)
			_ = syscall.Kill(root, sig)
		}
		killGroup(syscall.SIGTERM)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		stopped := false
		select {
		case <-h.done:
			stopped = true
		case <-timer.C:
		}
		if !stopped {
			killGroup(syscall.SIGKILL)
			killGroup(syscall.SIGCONT)
			select {
			case <-h.done:
			case <-time.After(2 * time.Second):
				if h.cmd != nil && h.cmd.Process != nil {
					_ = h.cmd.Process.Kill()
				}
				select {
				case <-h.done:
				case <-time.After(time.Second):
				}
			}
		}
		h.local.stop(time.Second)
	})
}

// ExecInner is Linux-only.
func ExecInner(args []string) int {
	_, _ = os.Stderr.WriteString("sandbox-exec is only supported on Linux\n")
	return 2
}

// KillLocalScopePeers is a no-op on macOS.
func KillLocalScopePeers() {}
