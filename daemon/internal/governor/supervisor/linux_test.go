//go:build linux

package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "sandbox-exec" {
		os.Exit(ExecInner(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "local-holder" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if ports := os.Getenv("QM_SANDBOX_BINDS"); ports != "" {
		os.Exit(runBindHelper(ports))
	}
	if os.Getenv("QM_SANDBOX_HELPER") == "1" {
		os.Exit(runSandboxHelper())
	}
	os.Exit(m.Run())
}

type helperResult struct {
	CgroupPath        string `json:"cgroupPath"`
	CPUMax            string `json:"cpuMax"`
	MemoryMax         string `json:"memoryMax"`
	PidsMax           string `json:"pidsMax"`
	SecretReadErr     string `json:"secretReadErr"`
	StateWriteOK      bool   `json:"stateWriteOk"`
	MPTCPErrno        int    `json:"mptcpErrno"`
	UDPErrno          int    `json:"udpErrno"`
	NetlinkErrno      int    `json:"netlinkErrno"`
	UnixErrno         int    `json:"unixErrno"`
	TCP6Errno         int    `json:"tcp6Errno"`
	IOUringErrno      int    `json:"ioUringErrno"`
	AllowedConnectOK  bool   `json:"allowedConnectOk"`
	AllowedConnectErr string `json:"allowedConnectErr"`
	ForbiddenErr      string `json:"forbiddenConnectErr"`
	BindOK            bool   `json:"bindOk"`
	BindErr           string `json:"bindErr"`
	ReportEnvOK       bool   `json:"reportEnvOk"`
	TmpDir            string `json:"tmpDir"`
	LocalProcsEnv     string `json:"localProcsEnv"`
	LocalChildCgroup  string `json:"localChildCgroup"`
	LocalChildMoveErr string `json:"localChildMoveErr"`
	LocalChildCPUMax  string `json:"localChildCpuMax"`
	LocalChildMemMax  string `json:"localChildMemoryMax"`
}

type liveUpdateResult struct {
	CPUMax    string `json:"cpuMax"`
	MemoryMax string `json:"memoryMax"`
	PidsMax   string `json:"pidsMax"`
}

func runSandboxHelper() int {
	var res helperResult
	if raw, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "0::") {
				res.CgroupPath = strings.TrimPrefix(strings.TrimSpace(line), "0::")
			}
		}
	}
	if res.CgroupPath != "" && res.CgroupPath != "/" {
		dir := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(res.CgroupPath, "/"))
		if b, err := os.ReadFile(filepath.Join(dir, "cpu.max")); err == nil {
			res.CPUMax = strings.TrimSpace(string(b))
		}
		if b, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
			res.MemoryMax = strings.TrimSpace(string(b))
		}
		if b, err := os.ReadFile(filepath.Join(dir, "pids.max")); err == nil {
			res.PidsMax = strings.TrimSpace(string(b))
		}
	}
	if p := os.Getenv("QM_HELPER_SECRET"); p != "" {
		if _, err := os.ReadFile(p); err != nil {
			res.SecretReadErr = err.Error()
		}
	}
	if dir := os.Getenv("QM_HELPER_STATE_DIR"); dir != "" {
		err := os.WriteFile(filepath.Join(dir, "helper-write.txt"), []byte("ok"), 0o600)
		res.StateWriteOK = err == nil
	}
	fd, _, errno := syscall.RawSyscall(syscall.SYS_SOCKET, syscall.AF_INET, syscall.SOCK_STREAM, 262)
	if errno != 0 {
		res.MPTCPErrno = int(errno)
	} else {
		_ = syscall.Close(int(fd))
	}
	sockErrno := func(domain, typ, proto int) int {
		fd, _, errno := syscall.RawSyscall(syscall.SYS_SOCKET, uintptr(domain), uintptr(typ), uintptr(proto))
		if errno != 0 {
			return int(errno)
		}
		_ = syscall.Close(int(fd))
		return 0
	}
	res.UDPErrno = sockErrno(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	res.NetlinkErrno = sockErrno(syscall.AF_NETLINK, syscall.SOCK_RAW, 0)
	res.UnixErrno = sockErrno(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	res.TCP6Errno = sockErrno(syscall.AF_INET6, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK, syscall.IPPROTO_TCP)
	// io_uring_setup(1, NULL): EFAULT when allowed, EPERM when filtered.
	if _, _, errno := syscall.RawSyscall(425, 1, 0, 0); errno != 0 {
		res.IOUringErrno = int(errno)
	}
	if p := os.Getenv("QM_HELPER_ALLOWED_PORT"); p != "" {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+p, time.Second)
		if err != nil {
			res.AllowedConnectErr = err.Error()
		} else {
			res.AllowedConnectOK = true
			_ = c.Close()
		}
	}
	if p := os.Getenv("QM_HELPER_FORBIDDEN_PORT"); p != "" {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+p, time.Second)
		if err != nil {
			res.ForbiddenErr = err.Error()
		} else {
			_ = c.Close()
		}
	}
	if p := os.Getenv("QM_HELPER_BIND_PORT"); p != "" {
		ln, err := net.Listen("tcp", "127.0.0.1:"+p)
		if err != nil {
			res.BindErr = err.Error()
		} else {
			res.BindOK = true
			_ = ln.Close()
		}
	}
	rawEnv := os.Getenv("QUILTMESH_SANDBOX_REPORT")
	var tmp any
	res.ReportEnvOK = json.Valid([]byte(rawEnv)) && json.Unmarshal([]byte(rawEnv), &tmp) == nil
	res.TmpDir = os.Getenv("TMPDIR")
	if procs := os.Getenv("QUILTMESH_LOCAL_CGROUP_PROCS"); procs != "" {
		res.LocalProcsEnv = procs
		cmd := exec.Command("sleep", "5")
		if err := cmd.Start(); err != nil {
			res.LocalChildMoveErr = "start: " + err.Error()
		} else {
			pid := cmd.Process.Pid
			if f, err := os.OpenFile(procs, os.O_WRONLY, 0); err != nil {
				res.LocalChildMoveErr = err.Error()
			} else {
				if _, err := fmt.Fprintf(f, "%d\n", pid); err != nil {
					res.LocalChildMoveErr = err.Error()
				}
				_ = f.Close()
			}
			if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid)); err == nil {
				for _, line := range strings.Split(string(raw), "\n") {
					if strings.HasPrefix(line, "0::") {
						res.LocalChildCgroup = strings.TrimSpace(strings.TrimPrefix(line, "0::"))
					}
				}
			}
			if res.LocalChildCgroup != "" && res.LocalChildCgroup != "/" {
				dir := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(res.LocalChildCgroup, "/"))
				if b, err := os.ReadFile(filepath.Join(dir, "cpu.max")); err == nil {
					res.LocalChildCPUMax = strings.TrimSpace(string(b))
				}
				if b, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
					res.LocalChildMemMax = strings.TrimSpace(string(b))
				}
			}
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}
	out, _ := json.Marshal(res)
	fmt.Println(string(out))
	if signal := os.Getenv("QM_HELPER_UPDATE_SIGNAL"); signal != "" {
		deadline := time.Now().Add(8 * time.Second)
		for {
			if _, err := os.Stat(signal); err == nil {
				break
			}
			if time.Now().After(deadline) {
				return 3
			}
			time.Sleep(20 * time.Millisecond)
		}
		var live liveUpdateResult
		if res.CgroupPath != "" && res.CgroupPath != "/" {
			dir := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(res.CgroupPath, "/"))
			if b, err := os.ReadFile(filepath.Join(dir, "cpu.max")); err == nil {
				live.CPUMax = strings.TrimSpace(string(b))
			}
			if b, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
				live.MemoryMax = strings.TrimSpace(string(b))
			}
			if b, err := os.ReadFile(filepath.Join(dir, "pids.max")); err == nil {
				live.PidsMax = strings.TrimSpace(string(b))
			}
		}
		rawLive, _ := json.Marshal(live)
		fmt.Println(string(rawLive))
	}
	return 0
}

func setTestEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+value)
}

func helperConfigForTest(t *testing.T, stateDir string, bindPort uint16, allowedPort int, secret, forbiddenPort, allowedPortStr string) Config {
	t.Helper()
	env := os.Environ()
	env = setTestEnv(env, "QM_SANDBOX_HELPER", "1")
	env = setTestEnv(env, "QM_HELPER_SECRET", secret)
	env = setTestEnv(env, "QM_HELPER_STATE_DIR", stateDir)
	env = setTestEnv(env, "QM_HELPER_BIND_PORT", strconv.Itoa(int(bindPort)))
	env = setTestEnv(env, "QM_HELPER_FORBIDDEN_PORT", forbiddenPort)
	env = setTestEnv(env, "QM_HELPER_ALLOWED_PORT", allowedPortStr)
	return Config{
		Command:        []string{os.Args[0]},
		DaemonStateDir: stateDir,
		BindPort:       bindPort,
		ConnectPorts:   []uint16{uint16(allowedPort)},
		CPUPct:         10,
		MemoryMiB:      64,
		TasksMax:       128,
		InnerBinary:    os.Args[0],
		Env:            env,
	}
}

func parseHelperResult(t *testing.T, stdout string) helperResult {
	t.Helper()
	line := strings.TrimSpace(stdout)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	var res helperResult
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("parse helper output %q: %v", stdout, err)
	}
	return res
}

func TestLinuxSandboxIntegration(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	secretDir := t.TempDir()
	secret := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("do-not-read"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer allowedLn.Close()
	var acceptWG sync.WaitGroup
	acceptWG.Add(1)
	go func() {
		defer acceptWG.Done()
		for {
			c, err := allowedLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	forbiddenLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer forbiddenLn.Close()
	allowedPort := allowedLn.Addr().(*net.TCPAddr).Port
	forbiddenPort := forbiddenLn.Addr().(*net.TCPAddr).Port
	bindPort, err := allocateLoopbackPort("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cfg := helperConfigForTest(t, stateDir, bindPort, allowedPort, secret, strconv.Itoa(forbiddenPort), strconv.Itoa(allowedPort))
	var stdout, stderr strings.Builder
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v\nstderr:\n%s", err, stderr.String())
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		h.Stop(2 * time.Second)
		t.Fatalf("helper timed out; report=%s stderr=%s", h.Report().Summary(), stderr.String())
	}
	if err := h.Err(); err != nil {
		t.Fatalf("helper err=%v stdout=%q stderr=%q report=%s", err, stdout.String(), stderr.String(), h.Report().Summary())
	}
	t.Logf("sandbox report: %s", h.Report().Summary())
	res := parseHelperResult(t, stdout.String())
	if !res.StateWriteOK {
		t.Errorf("state dir not writable: %s", stdout.String())
	}
	if !res.ReportEnvOK {
		t.Errorf("daemon did not receive sandbox report env: %q", stdout.String())
	}
	if !strings.HasPrefix(res.TmpDir, stateDir) {
		t.Errorf("TMPDIR = %q, want under %s", res.TmpDir, stateDir)
	}
	rep := h.Report()
	if layer, ok := rep.LayerStatusOf("landlock"); ok && layer.Status == StatusEnforced {
		if res.SecretReadErr == "" {
			t.Errorf("Landlock enforced but secret file was readable")
		}
		if !res.AllowedConnectOK {
			t.Errorf("Landlock enforced but allowed connect failed: %s", res.AllowedConnectErr)
		}
		if res.ForbiddenErr == "" {
			t.Errorf("Landlock enforced but forbidden connect succeeded")
		}
		if !res.BindOK {
			t.Errorf("Landlock enforced but allowed BindTCP failed: %s", res.BindErr)
		}
	} else if !ok || layer.Reason == "" {
		t.Errorf("Landlock layer not reported with reason: %+v", rep.Layers)
	}
	if layer, ok := rep.LayerStatusOf("seccomp"); ok && layer.Status == StatusEnforced {
		if res.MPTCPErrno != int(syscall.EPROTONOSUPPORT) {
			t.Errorf("seccomp enforced but MPTCP socket errno=%d, want EPROTONOSUPPORT", res.MPTCPErrno)
		}
		if res.UDPErrno != 0 {
			t.Errorf("daemon sandbox refused UDP (errno %d); the daemon needs it for DNS", res.UDPErrno)
		}
	} else if !ok || layer.Reason == "" {
		t.Errorf("seccomp layer not reported with reason: %+v", rep.Layers)
	}
	if layer, ok := rep.LayerStatusOf("local-executor"); !ok {
		t.Errorf("local-executor layer not reported: %+v", rep.Layers)
	} else if layer.Status == StatusEnforced {
		if res.LocalProcsEnv == "" || res.LocalChildMoveErr != "" {
			t.Errorf("local executor env/move failed: env=%q err=%q", res.LocalProcsEnv, res.LocalChildMoveErr)
		}
		if res.LocalChildCgroup == "" || res.LocalChildCgroup == res.CgroupPath ||
			!strings.Contains(res.LocalChildCgroup, "quiltmesh-local-") {
			t.Errorf("local child cgroup = %q, daemon cgroup=%q", res.LocalChildCgroup, res.CgroupPath)
		}
		if res.LocalChildCPUMax == res.CPUMax {
			t.Errorf("local executor shares daemon CPU quota %q", res.LocalChildCPUMax)
		}
		if res.LocalChildMemMax == res.MemoryMax {
			t.Errorf("local executor shares daemon memory limit %q", res.LocalChildMemMax)
		}
	} else if layer.Reason == "" {
		t.Errorf("unavailable local-executor layer missing reason: %+v", layer)
	}
	if layer, ok := rep.LayerStatusOf("cgroup"); !ok {
		t.Errorf("cgroup layer not reported: %+v", rep.Layers)
	} else if layer.Status == StatusEnforced {
		wantQuota := 10 * runtime.NumCPU() * 1000
		if !strings.Contains(res.CgroupPath, "quiltmesh-daemon-") {
			t.Errorf("cgroup path = %q, want transient quiltmesh-daemon unit", res.CgroupPath)
		}
		wantMem := strconv.FormatUint(64*1024*1024, 10)
		if res.MemoryMax != wantMem {
			t.Errorf("memory.max = %q, want %s", res.MemoryMax, wantMem)
		}
		if res.PidsMax != "128" {
			t.Errorf("pids.max = %q, want 128", res.PidsMax)
		}
		if !strings.HasPrefix(res.CPUMax, strconv.Itoa(wantQuota)+" ") {
			t.Errorf("cpu.max = %q, want quota %d", res.CPUMax, wantQuota)
		}
	} else if layer.Reason == "" {
		t.Errorf("degraded cgroup has no reason: %+v", layer)
	}
	if rep.Mode == "enforced" {
		if layer, _ := rep.LayerStatusOf("cgroup"); layer.Status != StatusEnforced {
			t.Errorf("enforced report with degraded cgroup: %+v", rep.Layers)
		}
	}
}

func TestLinuxSupervisorUpdateLimits(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	signalPath := filepath.Join(stateDir, "update.signal")
	bindPort, err := allocateLoopbackPort("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cfg := helperConfigForTest(t, stateDir, bindPort, 1, "", "1", "")
	cfg.Env = setTestEnv(cfg.Env, "QM_HELPER_UPDATE_SIGNAL", signalPath)
	var stdout, stderr strings.Builder
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v stderr=%s", err, stderr.String())
	}
	defer h.Stop(2 * time.Second)
	if layer, ok := h.Report().LayerStatusOf("cgroup"); !ok || layer.Status != StatusEnforced {
		h.Stop(2 * time.Second)
		t.Skipf("systemd user cgroup unavailable: %+v", h.Report().Layers)
	}
	if err := h.UpdateLimits(Limits{CPUPct: 20, MemoryBytes: 96 << 20, TasksMax: 160}); err != nil {
		t.Fatalf("UpdateLimits: %v", err)
	}
	if err := os.WriteFile(signalPath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("helper did not finish after live limit update")
	}
	if err := h.Err(); err != nil {
		t.Fatalf("helper err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected initial + live helper lines, got %q", stdout.String())
	}
	var live liveUpdateResult
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &live); err != nil {
		t.Fatalf("parse live result %q: %v", lines[len(lines)-1], err)
	}
	wantQuota := 20 * runtime.NumCPU() * 1000
	if !strings.HasPrefix(live.CPUMax, strconv.Itoa(wantQuota)+" ") {
		t.Errorf("updated cpu.max = %q, want quota %d", live.CPUMax, wantQuota)
	}
	wantMem := strconv.FormatUint(96<<20, 10)
	if live.MemoryMax != wantMem {
		t.Errorf("updated memory.max = %q, want %s", live.MemoryMax, wantMem)
	}
	if live.PidsMax != "160" {
		t.Errorf("updated pids.max = %q, want 160", live.PidsMax)
	}
	rep := h.Report()
	if rep.CPULimitPct != 20 || rep.MemoryLimitBytes != 96<<20 || rep.TasksMax != 160 {
		t.Errorf("report limits after update = %+v", rep)
	}
}

func TestLinuxSandboxDegradedWhenSystemdUnavailable(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	secretDir := t.TempDir()
	secret := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("do-not-read"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer allowedLn.Close()
	go func() {
		for {
			c, err := allowedLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	bindPort, err := allocateLoopbackPort("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	allowedPort := allowedLn.Addr().(*net.TCPAddr).Port
	cfg := helperConfigForTest(t, stateDir, bindPort, allowedPort, secret, "1", strconv.Itoa(allowedPort))
	cfg.LookPath = func(string) (string, error) { return "", errors.New("no systemd in test") }
	var stdout, stderr strings.Builder
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start degraded: %v stderr=%s", err, stderr.String())
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		h.Stop(2 * time.Second)
		t.Fatal("degraded helper timed out")
	}
	if err := h.Err(); err != nil {
		t.Fatalf("degraded helper err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	rep := h.Report()
	t.Logf("degraded report: %s", rep.Summary())
	layer, ok := rep.LayerStatusOf("cgroup")
	if !ok || layer.Status == StatusEnforced || layer.Reason == "" || !strings.Contains(layer.Reason, "systemd-run not available") {
		t.Fatalf("cgroup layer = %+v ok=%v, want unavailable with reason", layer, ok)
	}
	if rep.Mode == "enforced" {
		t.Fatalf("report mode enforced without cgroup: %s", rep.Summary())
	}
	res := parseHelperResult(t, stdout.String())
	if !res.ReportEnvOK || !res.StateWriteOK {
		t.Fatalf("helper did not run correctly in degraded mode: %+v", res)
	}
	if layer, _ := rep.LayerStatusOf("landlock"); layer.Status == StatusEnforced {
		if res.SecretReadErr == "" {
			t.Errorf("Landlock enforced in degraded launch but secret readable")
		}
		if !res.AllowedConnectOK || res.ForbiddenErr == "" || !res.BindOK {
			t.Errorf("Landlock network/state checks failed: %+v", res)
		}
	}
	if layer, _ := rep.LayerStatusOf("seccomp"); layer.Status == StatusEnforced {
		if res.MPTCPErrno != int(syscall.EPROTONOSUPPORT) {
			t.Errorf("MPTCP errno = %d, want EPROTONOSUPPORT", res.MPTCPErrno)
		}
	}
}

func TestLinuxSandboxDegradedWhenSystemdProbeFails(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	bindPort, err := allocateLoopbackPort("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cfg := helperConfigForTest(t, stateDir, bindPort, 1, "", "1", "")
	cfg.LookPath = func(string) (string, error) { return "/usr/bin/systemd-run", nil }
	cfg.SystemdProbe = func(string) error { return errors.New("user bus unavailable") }
	var stdout, stderr strings.Builder
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start probe-failed fallback: %v stderr=%s", err, stderr.String())
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		h.Stop(2 * time.Second)
		t.Fatal("helper timed out")
	}
	rep := h.Report()
	layer, ok := rep.LayerStatusOf("cgroup")
	if !ok || layer.Status == StatusEnforced || !strings.Contains(layer.Reason, "user bus unavailable") {
		t.Fatalf("probe-failed cgroup layer = %+v (%s)", layer, rep.Summary())
	}
	if rep.Mode == "enforced" {
		t.Fatalf("probe-failed report claimed enforced: %s", rep.Summary())
	}
}

func TestResolverConfigDirsFollowsSymlinksOutsideAllowed(t *testing.T) {
	root := t.TempDir()
	run := filepath.Join(root, "run", "resolve")
	etc := filepath.Join(root, "etc")
	for _, d := range []string{run, etc} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub := filepath.Join(run, "stub-resolv.conf")
	if err := os.WriteFile(stub, []byte("nameserver 127.0.0.53\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(etc, "resolv.conf")
	if err := os.Symlink(stub, link); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(etc, "hosts")
	if err := os.WriteFile(plain, []byte("127.0.0.1 localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := resolverConfigDirsFor([]string{link, plain, filepath.Join(etc, "missing")}, []string{etc})
	if len(got) != 1 || got[0] != run {
		t.Fatalf("dirs = %v, want [%s]", got, run)
	}
	if got := resolverConfigDirsFor([]string{link}, []string{filepath.Join(root, "run")}); len(got) != 0 {
		t.Fatalf("already covered dir added again: %v", got)
	}
}

func TestLinuxSandboxStreamSocketsOnly(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("do-not-read"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer allowedLn.Close()
	go func() {
		for {
			c, err := allowedLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	bindPort, err := allocateLoopbackPort("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	allowedPort := allowedLn.Addr().(*net.TCPAddr).Port
	cfg := helperConfigForTest(t, stateDir, bindPort, allowedPort, secret, "1", strconv.Itoa(allowedPort))
	cfg.LookPath = func(string) (string, error) { return "", errors.New("no systemd in test") }
	cfg.StreamSocketsOnly = true
	var stdout, stderr strings.Builder
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v stderr=%s", err, stderr.String())
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		h.Stop(2 * time.Second)
		t.Fatal("helper timed out")
	}
	if err := h.Err(); err != nil {
		t.Fatalf("helper err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	rep := h.Report()
	if layer, _ := rep.LayerStatusOf("seccomp"); layer.Status != StatusEnforced {
		t.Skipf("seccomp not enforced here: %s", rep.Summary())
	}
	res := parseHelperResult(t, stdout.String())
	checks := []struct {
		name      string
		got, want int
	}{
		{"UDP socket", res.UDPErrno, int(syscall.EPERM)},
		{"netlink socket", res.NetlinkErrno, int(syscall.EAFNOSUPPORT)},
		{"MPTCP socket", res.MPTCPErrno, int(syscall.EPROTONOSUPPORT)},
		{"io_uring_setup", res.IOUringErrno, int(syscall.EPERM)},
		{"Unix socket", res.UnixErrno, 0},
		{"TCP over IPv6 socket", res.TCP6Errno, 0},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s errno = %d, want %d", c.name, c.got, c.want)
		}
	}
	if layer, _ := rep.LayerStatusOf("landlock"); layer.Status == StatusEnforced {
		if !res.AllowedConnectOK || !res.BindOK {
			t.Errorf("TCP on the allowed ports failed under stream-only: %+v", res)
		}
	}
}

// runBindHelper prints one "port ok" or "port denied" line per listed port.
func runBindHelper(ports string) int {
	for _, port := range strings.Split(ports, ",") {
		ln, err := net.Listen("tcp", "127.0.0.1:"+port)
		switch {
		case err == nil:
			_ = ln.Close()
			fmt.Println(port, "ok")
		case errors.Is(err, syscall.EACCES):
			fmt.Println(port, "denied")
		default:
			fmt.Println(port, err)
		}
	}
	return 0
}

func TestLinuxSandboxExtraBindPorts(t *testing.T) {
	var ports [3]uint16
	for i := range ports {
		p, err := allocateLoopbackPort("127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		ports[i] = p
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	var stdout, stderr strings.Builder
	cfg := Config{
		Command:        []string{os.Args[0]},
		DaemonStateDir: stateDir,
		BindPort:       ports[0],
		ExtraBindPorts: []uint16{ports[1]},
		CPUPct:         10,
		MemoryMiB:      64,
		TasksMax:       128,
		InnerBinary:    os.Args[0],
		Env:            setTestEnv(os.Environ(), "QM_SANDBOX_BINDS", fmt.Sprintf("%d,%d,%d", ports[0], ports[1], ports[2])),
		Stdout:         &stdout,
		Stderr:         &stderr,
	}
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v\nstderr:\n%s", err, stderr.String())
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		h.Stop(2 * time.Second)
		t.Fatalf("helper timed out; stderr=%s", stderr.String())
	}
	if layer, ok := h.Report().LayerStatusOf("landlock"); !ok || layer.Status != StatusEnforced {
		t.Skip("Landlock network rules are not enforced here")
	}
	want := fmt.Sprintf("%d ok\n%d ok\n%d denied\n", ports[0], ports[1], ports[2])
	if got := stdout.String(); got != want {
		t.Fatalf("binds = %q, want %q (stderr %q)", got, want, stderr.String())
	}
}

func TestMemoryLimitIsReadBackInWholePages(t *testing.T) {
	page := uint64(os.Getpagesize())
	for n, want := range map[uint64]uint64{3 * page: 3 * page, 3*page + 1: 3 * page, 4*page - 1: 3 * page} {
		if got := kernelMemoryMax(n); got != strconv.FormatUint(want, 10) {
			t.Errorf("kernelMemoryMax(%d) = %s, want %d", n, got, want)
		}
	}
}
