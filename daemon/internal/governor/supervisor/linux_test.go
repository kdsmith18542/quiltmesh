//go:build linux

package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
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
	AllowedConnectOK  bool   `json:"allowedConnectOk"`
	AllowedConnectErr string `json:"allowedConnectErr"`
	ForbiddenErr      string `json:"forbiddenConnectErr"`
	BindOK            bool   `json:"bindOk"`
	BindErr           string `json:"bindErr"`
	ReportEnvOK       bool   `json:"reportEnvOk"`
	TmpDir            string `json:"tmpDir"`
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
	out, _ := json.Marshal(res)
	fmt.Println(string(out))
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
	} else if !ok || layer.Reason == "" {
		t.Errorf("seccomp layer not reported with reason: %+v", rep.Layers)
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
