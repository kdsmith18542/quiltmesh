//go:build linux

package supervisor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/landlock-lsm/go-landlock/landlock"
	llsyscall "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

const sandboxReportPrefix = "QM_SANDBOX_REPORT "

type innerConfig struct {
	StateDir            string   `json:"stateDir"`
	BindPort            uint16   `json:"bindPort"`
	ExtraBindPorts      []uint16 `json:"extraBindPorts,omitempty"`
	ConnectPorts        []uint16 `json:"connectPorts"`
	ExtraReadOnly       []string `json:"extraReadOnly"`
	ExtraROFiles        []string `json:"extraROFiles"`
	ExtraRWFiles        []string `json:"extraRWFiles"`
	GPU                 bool     `json:"gpu"`
	StreamSocketsOnly   bool     `json:"streamSocketsOnly"`
	RequireConfinement  bool     `json:"requireConfinement,omitempty"`
	CPUPct              float64  `json:"cpuPct"`
	MemoryBytes         uint64   `json:"memoryBytes"`
	TasksMax            int      `json:"tasksMax"`
	CgroupExpected      bool     `json:"cgroupExpected"`
	CgroupReason        string   `json:"cgroupReason,omitempty"`
	LocalExecutorActive bool     `json:"localExecutorActive"`
	LocalExecutorReason string   `json:"localExecutorReason,omitempty"`
}

type stderrRouter struct {
	mu       sync.Mutex
	buf      []byte
	out      io.Writer
	reportCh chan Report
}

func newStderrRouter(out io.Writer) *stderrRouter {
	if out == nil {
		out = os.Stderr
	}
	return &stderrRouter{out: out, reportCh: make(chan Report, 1)}
}

func (r *stderrRouter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	for {
		i := bytes.IndexByte(r.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(r.buf[:i]), "\r")
		r.buf = r.buf[i+1:]
		r.handleLine(line)
	}
	return len(p), nil
}

func (r *stderrRouter) handleLine(line string) {
	if strings.HasPrefix(line, sandboxReportPrefix) {
		var rep Report
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, sandboxReportPrefix)), &rep); err == nil {
			rep = FinalizeReport(rep)
			select {
			case r.reportCh <- rep:
			default:
			}
			return
		}
	}
	_, _ = fmt.Fprintln(r.out, line)
}

func (r *stderrRouter) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) > 0 {
		r.handleLine(string(r.buf))
		r.buf = nil
	}
}

// Handle is a running supervised daemon process (or systemd-run wrapper).
type Handle struct {
	mu         sync.Mutex
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	unit       string
	report     Report
	done       chan struct{}
	waitErr    error
	stopOnce   sync.Once
	systemdRun string
	local      *localScope
}

type localScope struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	unit      string
	procsPath string
	done      chan struct{}
	waitErr   error
	mu        sync.Mutex
	stderr    strings.Builder
}

func (l *localScope) stop() {
	if l == nil {
		return
	}
	if l.stdin != nil {
		_ = l.stdin.Close()
	}
	if l.unit != "" {
		if path, err := exec.LookPath("systemctl"); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = exec.CommandContext(ctx, path, "--user", "stop", l.unit).Run()
			cancel()
		}
	}
	select {
	case <-l.done:
		return
	case <-time.After(2 * time.Second):
	}
	if l.cmd != nil && l.cmd.Process != nil {
		_ = l.cmd.Process.Kill()
	}
	select {
	case <-l.done:
	case <-time.After(time.Second):
	}
}

func startLocalScope(cfg Config, systemdRunPath string) (*localScope, error) {
	unit := "quiltmesh-local-" + randomHexSuffix()
	cmd := exec.Command(systemdRunPath, "--user", "--scope", "--quiet", "--collect", "--unit="+unit, "--", cfg.InnerBinary, "local-holder")
	env := cfg.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = env
	cmd.Stdout = io.Discard
	var errBuf strings.Builder
	cmd.Stderr = &errBuf
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	l := &localScope{cmd: cmd, stdin: stdin, unit: unit, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		l.mu.Lock()
		l.waitErr = err
		l.stderr = errBuf
		l.mu.Unlock()
		close(l.done)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		rel := processCgroupRel(cmd.Process.Pid)
		if rel != "" && rel != "/" && strings.Contains(rel, unit) {
			procsPath := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(rel, "/"), "cgroup.procs")
			if st, err := os.Stat(procsPath); err == nil && !st.IsDir() {
				l.procsPath = procsPath
				return l, nil
			}
		}
		select {
		case <-l.done:
			l.mu.Lock()
			msg := l.stderr.String()
			err := l.waitErr
			l.mu.Unlock()
			return nil, fmt.Errorf("local executor scope exited before becoming ready (unit=%s): %v %s", unit, err, strings.TrimSpace(msg))
		default:
		}
		if time.Now().After(deadline) {
			l.stop()
			return nil, fmt.Errorf("local executor scope %s did not become ready", unit)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func randomHexSuffix() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func processCgroupRel(pid int) string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "0::") {
			return strings.TrimSpace(strings.TrimPrefix(line, "0::"))
		}
	}
	return ""
}

// Report returns the effective sandbox report for this launch.
func (h *Handle) Report() Report {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.report
}

// Done is closed when the supervised process exits.
func (h *Handle) Done() <-chan struct{} { return h.done }

// Err returns the process exit error after Done is closed.
func (h *Handle) Err() error {
	<-h.done
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.waitErr
}

func randomUnitName() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "quiltmesh-daemon-" + hex.EncodeToString(b[:])
}

func envLookup(env []string, key string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			return strings.TrimPrefix(kv, key+"=")
		}
	}
	return ""
}

func cgroupProbe(lookPath func(string) (string, error), probe func(string) error) (string, string, bool) {
	path, err := lookPathWith(lookPath, "systemd-run")
	if err != nil || path == "" {
		return "", "systemd-run not available", false
	}
	if probe != nil {
		if err := probe(path); err != nil {
			return path, "systemd user cgroup probe failed: " + err.Error(), false
		}
		return path, "", true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--user", "--scope", "--quiet", "--collect", "-p", "CPUQuota=10%", "--", "/bin/true")
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return path, "systemd user cgroup probe failed: " + msg, false
		}
		return path, "systemd user cgroup probe failed: " + err.Error(), false
	}
	return path, "", true
}

func underPrivateTmp(path string) bool {
	clean := filepath.Clean(path)
	return clean == "/tmp" || strings.HasPrefix(clean, "/tmp/") ||
		clean == "/var/tmp" || strings.HasPrefix(clean, "/var/tmp/")
}

func daemonProperties(cfg Config) []string {
	props := []string{}
	// PrivateTmp=yes provides a private /tmp namespace (S5), so explicitly
	// bind host paths under /tmp that the daemon legitimately needs (the
	// daemon state dir and read-only binary/policy paths). Production state
	// and install paths usually live outside /tmp; tests and dev builds often
	// live there.
	if underPrivateTmp(cfg.DaemonStateDir) {
		props = append(props, "BindPaths="+cfg.DaemonStateDir)
	}
	for _, d := range cfg.ExtraReadOnly {
		if underPrivateTmp(d) {
			props = append(props, "BindReadOnlyPaths="+d)
		}
	}
	for _, f := range cfg.ExtraROFiles {
		if underPrivateTmp(f) {
			props = append(props, "BindReadOnlyPaths="+f)
		}
	}
	if cfg.CPUPct > 0 {
		quota := cfg.CPUPct * float64(runtime.NumCPU())
		props = append(props, fmt.Sprintf("CPUQuota=%.0f%%", quota))
	}
	if cfg.MemoryBytes > 0 {
		props = append(props, fmt.Sprintf("MemoryMax=%d", cfg.MemoryBytes), "MemorySwapMax=0")
	}
	if cfg.TasksMax > 0 {
		props = append(props, fmt.Sprintf("TasksMax=%d", cfg.TasksMax))
	}
	props = append(props,
		"CPUWeight=1",
		"IOWeight=1",
		"Nice=19",
		"NoNewPrivileges=yes",
		fmt.Sprintf("InaccessiblePaths=-/run/user/%d -/run/dbus -/var/run/dbus", os.Getuid()),
		"PrivateTmp=yes",
		"RestrictNamespaces=yes",
		"RestrictSUIDSGID=yes",
		"LockPersonality=yes",
		"RestrictRealtime=yes",
		"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK",
		"SystemCallFilter=@system-service landlock_create_ruleset landlock_add_rule landlock_restrict_self seccomp",
		"SystemCallErrorNumber=EPERM",
		"SystemCallFilter=~@privileged @mount @debug @module @raw-io @reboot @swap @cpu-emulation @obsolete",
		"SystemCallArchitectures=native",
		"UMask=0077",
	)
	return props
}

func (s *linuxSupervisor) startOne(cfg Config, useSystemd bool, systemdRunPath, cgroupReason string) (*Handle, error) {
	innerCfg := innerConfig{
		StateDir:            cfg.DaemonStateDir,
		BindPort:            cfg.BindPort,
		ExtraBindPorts:      append([]uint16(nil), cfg.ExtraBindPorts...),
		ConnectPorts:        append([]uint16(nil), cfg.ConnectPorts...),
		ExtraReadOnly:       append([]string(nil), cfg.ExtraReadOnly...),
		ExtraROFiles:        append([]string(nil), cfg.ExtraROFiles...),
		ExtraRWFiles:        append([]string(nil), cfg.ExtraRWFiles...),
		GPU:                 cfg.GPU,
		StreamSocketsOnly:   cfg.StreamSocketsOnly,
		RequireConfinement:  cfg.RequireConfinement,
		CPUPct:              cfg.CPUPct,
		MemoryBytes:         cfg.MemoryBytes,
		TasksMax:            cfg.TasksMax,
		CgroupExpected:      useSystemd,
		CgroupReason:        cgroupReason,
		LocalExecutorActive: cfg.LocalExecutorActive,
		LocalExecutorReason: cfg.LocalExecutorReason,
	}
	rawCfg, err := json.Marshal(innerCfg)
	if err != nil {
		return nil, err
	}
	b64cfg := base64.RawStdEncoding.EncodeToString(rawCfg)
	innerArgs := append([]string{"sandbox-exec", "-config", b64cfg, "--"}, cfg.Command...)

	env := append([]string(nil), cfg.Env...)
	env = envValueWith(env, "TMPDIR", filepath.Join(cfg.DaemonStateDir, "tmp"))

	var cmd *exec.Cmd
	unit := ""
	if useSystemd {
		unit = randomUnitName()
		args := []string{"--user", "--unit=" + unit, "--collect", "--quiet", "--wait", "--pipe"}
		for _, prop := range daemonProperties(cfg) {
			args = append(args, "-p", prop)
		}
		for _, kv := range env {
			if strings.ContainsAny(kv, "\n\r\x00") || strings.IndexByte(kv, '=') <= 0 {
				continue
			}
			args = append(args, "--setenv="+kv)
		}
		args = append(args, "--", cfg.InnerBinary)
		args = append(args, innerArgs...)
		cmd = exec.Command(systemdRunPath, args...)
	} else {
		cmd = exec.Command(cfg.InnerBinary, innerArgs...)
	}
	cmd.Env = env
	cmd.Stdout = cfg.Stdout
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	router := newStderrRouter(cfg.Stderr)
	cmd.Stderr = router
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	h := &Handle{
		cmd:        cmd,
		stdin:      stdin,
		unit:       unit,
		done:       make(chan struct{}),
		systemdRun: systemdRunPath,
	}
	go func() {
		err := cmd.Wait()
		router.Flush()
		h.mu.Lock()
		h.waitErr = err
		h.mu.Unlock()
		close(h.done)
	}()

	select {
	case rep := <-router.reportCh:
		rep = FinalizeReport(rep)
		h.mu.Lock()
		h.report = rep
		h.mu.Unlock()
		return h, nil
	case <-h.done:
		router.Flush()
		_ = stdin.Close()
		return nil, fmt.Errorf("supervisor child exited before sandbox report: %v", h.Err())
	case <-time.After(5 * time.Second):
		rep := FinalizeReport(Report{
			Platform:         "linux",
			Layers:           []Layer{{Name: "report", Status: StatusDegraded, Reason: "sandbox status report timed out"}},
			CPULimitPct:      cfg.CPUPct,
			MemoryLimitMiB:   cfg.MemoryBytes >> 20,
			MemoryLimitBytes: cfg.MemoryBytes,
			TasksMax:         cfg.TasksMax,
			BindPort:         cfg.BindPort,
			ExtraBindPorts:   append([]uint16(nil), cfg.ExtraBindPorts...),
			ConnectPorts:     append([]uint16(nil), cfg.ConnectPorts...),
			GPU:              cfg.GPU,
			Supervised:       true,
		})
		h.mu.Lock()
		h.report = rep
		h.mu.Unlock()
		return h, nil
	}
}

type linuxSupervisor struct{}

// Start launches the daemon under the Linux cgroup v2 + Landlock + seccomp
// adapter when the host supports it, falling back to the still-available
// layers with an honest degraded report otherwise.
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

	s := &linuxSupervisor{}
	systemdRunPath, cgroupReason, cgroupOK := cgroupProbe(cfg.LookPath, cfg.SystemdProbe)
	originalEnv := append([]string(nil), cfg.Env...)
	baseLocalReason := "cgroup v2 unavailable; separate Local-inference executor cgroup not created"
	if cgroupReason != "" {
		baseLocalReason += ": " + cgroupReason
	}
	if cgroupOK {
		local, localErr := startLocalScope(cfg, systemdRunPath)
		if localErr != nil {
			cfg.LocalExecutorActive = false
			cfg.LocalExecutorReason = "local executor cgroup: " + localErr.Error()
		} else {
			cfg.LocalExecutorActive = true
			cfg.LocalExecutorProcs = local.procsPath
			cfg.Env = envValueWith(cfg.Env, "QUILTMESH_LOCAL_CGROUP_PROCS", local.procsPath)
			cfg.ExtraRWFiles = append(append([]string(nil), cfg.ExtraRWFiles...), local.procsPath)
			h, err := s.startOne(cfg, true, systemdRunPath, "")
			if err == nil {
				h.mu.Lock()
				h.local = local
				h.mu.Unlock()
				go func() {
					<-local.done
					h.mu.Lock()
					select {
					case <-h.done:
						// normal shutdown: daemon already exited
					default:
						h.setLayerLocked("local-executor", StatusUnavailable, "local executor cgroup holder exited")
						h.report = FinalizeReport(h.report)
					}
					h.mu.Unlock()
				}()
				return h, nil
			}
			local.stop()
			cfg.Env = originalEnv
			cfg.ExtraRWFiles = nil
			cfg.LocalExecutorProcs = ""
			cfg.LocalExecutorActive = false
			cfg.LocalExecutorReason = "local executor cgroup unavailable after daemon launch fallback"
			cgroupReason = "systemd-run launch failed, cgroup limits not applied: " + err.Error()
		}
	} else {
		cfg.LocalExecutorActive = false
		cfg.LocalExecutorReason = baseLocalReason
	}
	h, err := s.startOne(cfg, false, "", cgroupReason)
	if err != nil {
		return nil, err
	}
	return h, nil
}

func (h *Handle) setLayerLocked(name string, status LayerStatus, reason string) {
	for i := range h.report.Layers {
		if h.report.Layers[i].Name == name {
			h.report.Layers[i].Status = status
			h.report.Layers[i].Reason = reason
			return
		}
	}
	h.report.Layers = append(h.report.Layers, Layer{Name: name, Status: status, Reason: reason})
}

// UpdateLimits applies live cgroup v2 CPU/memory/tasks limits to the running
// daemon/background service unit (via systemd set-property). The Local
// inference executor lives in its own separate uncapped scope cgroup and is
// intentionally not affected by donation caps.
func (h *Handle) UpdateLimits(limits Limits) error {
	if h == nil {
		return errors.New("supervisor: nil handle")
	}
	if limits.CPUPct <= 0 || limits.MemoryBytes == 0 {
		return errors.New("supervisor: invalid limits")
	}
	h.mu.Lock()
	unit := h.unit
	h.mu.Unlock()
	if unit == "" {
		return errors.New("supervisor: cgroup v2 unit unavailable")
	}
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return fmt.Errorf("supervisor: systemctl not found: %w", err)
	}
	quota := limits.CPUPct * float64(runtime.NumCPU())
	props := []string{
		fmt.Sprintf("CPUQuota=%.0f%%", quota),
		fmt.Sprintf("MemoryMax=%d", limits.MemoryBytes),
		"MemorySwapMax=0",
	}
	if limits.TasksMax > 0 {
		props = append(props, fmt.Sprintf("TasksMax=%d", limits.TasksMax))
	}
	args := append([]string{"--user", "set-property", unit}, props...)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, systemctl, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("supervisor: set-property %s: %v: %s", unit, err, strings.TrimSpace(string(out)))
	}
	h.mu.Lock()
	h.report.CPULimitPct = limits.CPUPct
	h.report.MemoryLimitBytes = limits.MemoryBytes
	h.report.MemoryLimitMiB = limits.MemoryBytes >> 20
	if limits.TasksMax > 0 {
		h.report.TasksMax = limits.TasksMax
	}
	h.report = FinalizeReport(h.report)
	h.mu.Unlock()
	return nil
}

// Stop terminates the supervised process/unit and waits up to timeout.
func (h *Handle) Stop(timeout time.Duration) {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		h.mu.Lock()
		local := h.local
		h.mu.Unlock()
		if h.stdin != nil {
			_ = h.stdin.Close()
		}
		if h.unit != "" {
			if path, err := exec.LookPath("systemctl"); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = exec.CommandContext(ctx, path, "--user", "stop", h.unit).Run()
				cancel()
			}
		} else if h.cmd != nil && h.cmd.Process != nil {
			_ = h.cmd.Process.Signal(syscall.SIGTERM)
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		stopped := false
		select {
		case <-h.done:
			stopped = true
		case <-timer.C:
		}
		if !stopped {
			if h.cmd != nil && h.cmd.Process != nil {
				_ = h.cmd.Process.Kill()
			}
			select {
			case <-h.done:
			case <-time.After(2 * time.Second):
			}
		}
		if local != nil {
			local.stop()
		}
	})
}

// resolverConfigFiles are read by the Go resolver. On systemd-resolved and
// NetworkManager systems /etc/resolv.conf is a symlink into /run, which the
// sandbox does not otherwise expose: without it every DNS lookup fails.
var resolverConfigFiles = []string{"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf"}

// resolverConfigDirs returns the directories holding the real targets of the
// resolver config files when they lie outside allowed. Whole directories are
// allowed because resolv.conf is replaced by rename when the network changes.
func resolverConfigDirs(allowed []string) []string {
	return resolverConfigDirsFor(resolverConfigFiles, allowed)
}

func resolverConfigDirsFor(files, allowed []string) []string {
	var out []string
	for _, f := range files {
		target, err := filepath.EvalSymlinks(f)
		if err != nil || target == f {
			continue
		}
		dir := filepath.Dir(target)
		covered := false
		for _, a := range append(allowed, out...) {
			if dir == a || strings.HasPrefix(dir, strings.TrimRight(a, "/")+"/") {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, dir)
		}
	}
	return out
}

func buildRules(cfg innerConfig, daemonPath, selfPath string) ([]landlock.Rule, []landlock.Rule, error) {
	roDirs := []string{"/usr", "/lib", "/lib64", "/bin", "/sbin", "/etc", "/proc", "/sys"}
	roDirs = append(roDirs, resolverConfigDirs(roDirs)...)
	roDirs = append(roDirs, cfg.ExtraReadOnly...)
	if d := filepath.Dir(daemonPath); d != "" {
		roDirs = append(roDirs, d)
	}
	if d := filepath.Dir(selfPath); d != "" {
		roDirs = append(roDirs, d)
	}
	pathRules := []landlock.Rule{
		landlock.RODirs(roDirs...).IgnoreIfMissing(),
		landlock.RWDirs(cfg.StateDir).IgnoreIfMissing(),
		landlock.RWFiles("/dev/null", "/dev/zero", "/dev/full").IgnoreIfMissing(),
		landlock.ROFiles("/dev/urandom", "/dev/random").IgnoreIfMissing(),
	}
	if len(cfg.ExtraROFiles) > 0 {
		pathRules = append(pathRules, landlock.ROFiles(cfg.ExtraROFiles...).IgnoreIfMissing())
	}
	if len(cfg.ExtraRWFiles) > 0 {
		pathRules = append(pathRules, landlock.RWFiles(cfg.ExtraRWFiles...).IgnoreIfMissing())
	}
	if cfg.GPU {
		pathRules = append(pathRules,
			landlock.RWDirs("/dev/dri", "/dev/nvidia-caps").WithIoctlDev().IgnoreIfMissing(),
			landlock.RODirs("/usr/share/vulkan", "/etc/vulkan").IgnoreIfMissing(),
			// CUDA names its threads through /proc/self/task/*/comm and
			// fails to initialise when that write is refused. The worker is
			// exec'd in place, so /proc/self here is the worker itself; no
			// other process's entries become writable.
			landlock.PathAccess(llsyscall.AccessFSWriteFile|llsyscall.AccessFSTruncate, "/proc/self/task").IgnoreIfMissing(),
		)
		if files := nvidiaDeviceFiles("/dev"); len(files) > 0 {
			pathRules = append(pathRules, landlock.RWFiles(files...).WithIoctlDev().IgnoreIfMissing())
		}
	}
	var netRules []landlock.Rule
	for _, p := range append([]uint16{cfg.BindPort}, cfg.ExtraBindPorts...) {
		if p > 0 {
			netRules = append(netRules, landlock.BindTCP(p))
		}
	}
	for _, p := range cfg.ConnectPorts {
		if p > 0 {
			netRules = append(netRules, landlock.ConnectTCP(p))
		}
	}
	return pathRules, netRules, nil
}

// kernelMemoryMax is what memory.max reads after a limit of n bytes is set: the
// kernel rounds it down to a whole page.
func kernelMemoryMax(n uint64) string {
	page := uint64(os.Getpagesize())
	return strconv.FormatUint(n/page*page, 10)
}

func checkCgroupLimits(cfg innerConfig) (LayerStatus, string) {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return StatusUnavailable, "cannot read /proc/self/cgroup: " + err.Error()
	}
	var rel string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "0::") {
			rel = strings.TrimSpace(strings.TrimPrefix(line, "0::"))
			break
		}
	}
	if rel == "" || rel == "/" {
		return StatusUnavailable, "not running in a delegated cgroup v2 subtree"
	}
	dir := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(rel, "/"))
	failures := []string{}
	checked := 0
	if cfg.CPUPct > 0 {
		checked++
		want := int64(math.Round(cfg.CPUPct * float64(runtime.NumCPU()) * 1000))
		cpuMax, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
		if err != nil {
			failures = append(failures, "cannot read cpu.max: "+err.Error())
		} else {
			fields := strings.Fields(string(cpuMax))
			if len(fields) < 2 || fields[0] != strconv.FormatInt(want, 10) {
				failures = append(failures, fmt.Sprintf("cpu.max=%q want quota %d", strings.TrimSpace(string(cpuMax)), want))
			}
		}
	}
	if cfg.MemoryBytes > 0 {
		checked++
		want := kernelMemoryMax(cfg.MemoryBytes)
		memMax, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err != nil {
			failures = append(failures, "cannot read memory.max: "+err.Error())
		} else if strings.TrimSpace(string(memMax)) != want {
			failures = append(failures, fmt.Sprintf("memory.max=%q want %s", strings.TrimSpace(string(memMax)), want))
		}
	}
	if cfg.TasksMax > 0 {
		checked++
		want := strconv.Itoa(cfg.TasksMax)
		pidsMax, err := os.ReadFile(filepath.Join(dir, "pids.max"))
		if err != nil {
			failures = append(failures, "cannot read pids.max: "+err.Error())
		} else if strings.TrimSpace(string(pidsMax)) != want {
			failures = append(failures, fmt.Sprintf("pids.max=%q want %s", strings.TrimSpace(string(pidsMax)), want))
		}
	}
	if checked == 0 {
		return StatusDegraded, "no cgroup CPU/memory/tasks limits configured"
	}
	if len(failures) > 0 {
		return StatusDegraded, strings.Join(failures, "; ")
	}
	return StatusEnforced, ""
}

// ExecInner is the hidden `qm-governor sandbox-exec` helper invoked inside
// the systemd transient service (or directly in fallback mode): it applies
// Landlock + seccomp, reports what was actually enforced on stderr and in the
// child environment, then execs the daemon.
func ExecInner(args []string) int {
	fs := flag.NewFlagSet("sandbox-exec", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgB64 := fs.String("config", "", "base64 JSON sandbox config")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rawCfg, err := base64.RawStdEncoding.DecodeString(*cfgB64)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sandbox-exec: bad config encoding:", err)
		return 2
	}
	var cfg innerConfig
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, "sandbox-exec: bad config JSON:", err)
		return 2
	}
	daemonArgv := fs.Args()
	if len(daemonArgv) == 0 || strings.TrimSpace(daemonArgv[0]) == "" {
		fmt.Fprintln(os.Stderr, "sandbox-exec: missing daemon command")
		return 2
	}
	daemonPath := daemonArgv[0]
	if !filepath.IsAbs(daemonPath) {
		if p, err := exec.LookPath(daemonPath); err == nil {
			daemonPath = p
		}
	}
	if abs, err := filepath.Abs(daemonPath); err == nil {
		daemonPath = abs
	}
	daemonArgv[0] = daemonPath
	if err := os.MkdirAll(filepath.Join(cfg.StateDir, "tmp"), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "sandbox-exec: state dir:", err)
		return 2
	}
	selfPath, _ := os.Executable()

	layers := make([]Layer, 0, 3)
	// cgroup v2 limits (applied by systemd-run before this helper starts).
	if !cfg.CgroupExpected {
		reason := cfg.CgroupReason
		if reason == "" {
			reason = "cgroup v2 user delegation unavailable"
		}
		layers = append(layers, Layer{Name: "cgroup", Status: StatusUnavailable, Reason: reason})
	} else {
		status, reason := checkCgroupLimits(cfg)
		layers = append(layers, Layer{Name: "cgroup", Status: status, Reason: reason})
	}

	// Landlock filesystem + TCP port rules.
	abi := 0
	if v, err := llsyscall.LandlockGetABIVersion(); err != nil {
		layers = append(layers, Layer{Name: "landlock", Status: StatusUnavailable, Reason: "landlock unavailable: " + err.Error()})
	} else if v <= 0 {
		layers = append(layers, Layer{Name: "landlock", Status: StatusUnavailable, Reason: "landlock ABI is zero"})
	} else {
		abi = v
		pathRules, netRules, err := buildRules(cfg, daemonPath, selfPath)
		if err != nil {
			layers = append(layers, Layer{Name: "landlock", Status: StatusUnavailable, Reason: err.Error()})
		} else if abi >= 4 {
			rules := append(append([]landlock.Rule{}, pathRules...), netRules...)
			if err := landlock.V8.BestEffort().Restrict(rules...); err != nil {
				layers = append(layers, Layer{Name: "landlock", Status: StatusUnavailable, Reason: "landlock restrict: " + err.Error()})
			} else {
				layers = append(layers, Layer{Name: "landlock", Status: StatusEnforced})
			}
		} else {
			if err := landlock.V3.BestEffort().RestrictPaths(pathRules...); err != nil {
				layers = append(layers, Layer{Name: "landlock", Status: StatusUnavailable, Reason: "landlock restrict paths: " + err.Error()})
			} else {
				layers = append(layers, Layer{Name: "landlock", Status: StatusDegraded, Reason: fmt.Sprintf("ABI %d < 4: TCP bind/connect rules unavailable", abi)})
			}
		}
	}

	// seccomp: refuse IPPROTO_MPTCP so Landlock TCP rules cannot be bypassed;
	// a worker is further limited to Unix sockets and TCP.
	filter := denyMPTCP
	if cfg.StreamSocketsOnly {
		filter = restrictWorkerSockets
	}
	if err := filter(); err != nil {
		layers = append(layers, Layer{Name: "seccomp", Status: StatusUnavailable, Reason: err.Error()})
	} else {
		layers = append(layers, Layer{Name: "seccomp", Status: StatusEnforced})
	}
	if cfg.LocalExecutorActive {
		layers = append(layers, Layer{Name: "local-executor", Status: StatusEnforced})
	} else {
		reason := cfg.LocalExecutorReason
		if reason == "" {
			reason = "separate Local-inference executor cgroup unavailable"
		}
		layers = append(layers, Layer{Name: "local-executor", Status: StatusUnavailable, Reason: reason})
	}

	rep := FinalizeReport(Report{
		Platform:         "linux",
		Layers:           layers,
		LandlockABI:      abi,
		CPULimitPct:      cfg.CPUPct,
		MemoryLimitMiB:   cfg.MemoryBytes >> 20,
		MemoryLimitBytes: cfg.MemoryBytes,
		TasksMax:         cfg.TasksMax,
		BindPort:         cfg.BindPort,
		ExtraBindPorts:   cfg.ExtraBindPorts,
		ConnectPorts:     cfg.ConnectPorts,
		GPU:              cfg.GPU,
		Supervised:       true,
	})
	repJSON, _ := json.Marshal(rep)
	_, _ = fmt.Fprintf(os.Stderr, "%s%s\n", sandboxReportPrefix, repJSON)
	if missing := rep.Unconfined(); cfg.RequireConfinement && missing != "" {
		fmt.Fprintf(os.Stderr, "sandbox-exec: not started: this system does not enforce %s\n", missing)
		return 3
	}

	env := envValueWith(os.Environ(), "QUILTMESH_SANDBOX_REPORT", string(repJSON))
	env = envValueWith(env, "TMPDIR", filepath.Join(cfg.StateDir, "tmp"))
	if err := syscall.Exec(daemonPath, daemonArgv, env); err != nil {
		fmt.Fprintln(os.Stderr, "sandbox-exec: exec daemon:", err)
		return 1
	}
	return 0
}

// KillLocalScopePeers best-effort kills other processes in this process's
// cgroup. The local-holder uses it on stdin EOF so an orphaned llama-server
// cannot survive the holder when the governor dies abruptly.
func KillLocalScopePeers() {
	rel := processCgroupRel(os.Getpid())
	if rel == "" || rel == "/" {
		return
	}
	raw, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(rel, "/"), "cgroup.procs"))
	if err != nil {
		return
	}
	self := os.Getpid()
	for _, field := range strings.Fields(string(raw)) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 0 || pid == self {
			continue
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}
