//go:build darwin

package supervisor

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/localexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageprobe"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "local-executor-helper" {
		os.Exit(localexec.RunHelper(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "balloon" {
		os.Exit(runDarwinBalloon())
	}
	if os.Getenv(stageprobe.EnvChild) == "1" {
		// Confined stage-helper probe child (stage_helper_platform_test.go).
		stageprobe.Child(os.Stdout, VerifyStageConfinement)
		os.Exit(0)
	}
	if mode := os.Getenv("QM_DARWIN_SUPERVISOR_HELPER"); mode != "" {
		os.Exit(runDarwinHelper(mode))
	}
	os.Exit(m.Run())
}

func runDarwinBalloon() int {
	buf := make([]byte, 96<<20)
	for i := range buf {
		buf[i] = byte(i)
	}
	time.Sleep(300 * time.Millisecond)
	if p := os.Getenv("QM_LOCALEXEC_RESULT"); p != "" {
		if err := os.WriteFile(p, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			return 2
		}
	}
	time.Sleep(30 * time.Second)
	runtime.KeepAlive(buf)
	return 0
}

type darwinHelperResult struct {
	SecretReadErr    string `json:"secretReadErr"`
	StateWriteOK     bool   `json:"stateWriteOk"`
	AllowedConnectOK bool   `json:"allowedConnectOk"`
	AllowedErr       string `json:"allowedErr"`
	ForbiddenErr     string `json:"forbiddenErr"`
}

func runDarwinHelper(mode string) int {
	switch mode {
	case "wait":
		_, _ = io.Copy(io.Discard, os.Stdin)
		return 0
	case "sleep":
		time.Sleep(60 * time.Second)
		return 0
	case "localexec-client":
		endpoint := os.Getenv("QUILTMESH_LOCAL_EXECUTOR_ENDPOINT")
		resPath := os.Getenv("QM_LOCALEXEC_RESULT")
		fail := func(err error) int {
			if resPath != "" {
				_ = os.WriteFile(resPath, []byte("ERR: "+err.Error()), 0o600)
			}
			return 2
		}
		if endpoint == "" {
			return fail(fmt.Errorf("missing local executor endpoint"))
		}
		client, err := localexec.Dial(endpoint)
		if err != nil {
			return fail(err)
		}
		defer client.Close()
		if _, err := client.Spawn(os.Args[0], []string{"balloon"}, "test-key"); err != nil {
			return fail(err)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		return 0
	case "spawn":
		child := exec.Command(os.Args[0])
		child.Env = envValueWith(append([]string(nil), os.Environ()...), "QM_DARWIN_SUPERVISOR_HELPER", "sleep")
		child.Stdin = strings.NewReader("")
		child.Stdout, child.Stderr = io.Discard, io.Discard
		if err := child.Start(); err != nil {
			return 2
		}
		if p := os.Getenv("QM_DARWIN_CHILD_PID"); p != "" {
			_ = os.WriteFile(p, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		return 0
	case "probe":
		var res darwinHelperResult
		if p := os.Getenv("QM_DARWIN_SECRET"); p != "" {
			if _, err := os.ReadFile(p); err != nil {
				res.SecretReadErr = err.Error()
			}
		}
		if dir := os.Getenv("QM_DARWIN_STATE"); dir != "" {
			res.StateWriteOK = os.WriteFile(filepath.Join(dir, "helper-write.txt"), []byte("ok"), 0o600) == nil
		}
		if p := os.Getenv("QM_DARWIN_ALLOWED_PORT"); p != "" {
			c, err := net.DialTimeout("tcp", "127.0.0.1:"+p, time.Second)
			if err != nil {
				res.AllowedErr = err.Error()
			} else {
				res.AllowedConnectOK = true
				_ = c.Close()
			}
		}
		if p := os.Getenv("QM_DARWIN_FORBIDDEN_PORT"); p != "" {
			c, err := net.DialTimeout("tcp", "127.0.0.1:"+p, time.Second)
			if err != nil {
				res.ForbiddenErr = err.Error()
			} else {
				_ = c.Close()
			}
		}
		raw, _ := json.Marshal(res)
		_, _ = os.Stdout.Write(append(raw, '\n'))
		return 0
	}
	return 2
}

func darwinHelperConfig(t *testing.T, mode string) Config {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "state")
	return Config{
		Command:           []string{os.Args[0]},
		DaemonStateDir:    stateDir,
		CPUPct:            10,
		MemoryBytes:       64 << 20,
		LocalExecutorPath: os.Args[0],
		Env:               envValueWith(append([]string(nil), os.Environ()...), "QM_DARWIN_SUPERVISOR_HELPER", mode),
	}
}

func waitDarwinHelperResult(t *testing.T, stdout string) darwinHelperResult {
	t.Helper()
	line := strings.TrimSpace(stdout)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	var res darwinHelperResult
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("parse helper output %q: %v", stdout, err)
	}
	return res
}

func TestDarwinSupervisorSeatbeltAndWatchdog(t *testing.T) {
	cfg := darwinHelperConfig(t, "probe")
	secretDir := t.TempDir()
	secret := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("do-not-read"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = allowedLn.Close() })
	go func() {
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
	cfg.ConnectPorts = []uint16{uint16(allowedPort)}
	cfg.Env = append(cfg.Env,
		"QM_DARWIN_SECRET="+secret,
		"QM_DARWIN_STATE="+cfg.DaemonStateDir,
		"QM_DARWIN_ALLOWED_PORT="+strconv.Itoa(allowedPort),
		"QM_DARWIN_FORBIDDEN_PORT="+strconv.Itoa(forbiddenPort),
	)
	var stdout, stderr strings.Builder
	cfg.Stdout, cfg.Stderr = &stdout, &stderr
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v stderr=%s", err, stderr.String())
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		h.Stop(2 * time.Second)
		t.Fatalf("helper timed out; report=%s stderr=%s", h.Report().Summary(), stderr.String())
	}
	rep := h.Report()
	t.Logf("darwin supervisor report: %s", rep.Summary())
	if layer, ok := rep.LayerStatusOf("seatbelt"); !ok || layer.Status != StatusEnforced {
		t.Fatalf("seatbelt layer not enforced: %+v report=%s stderr=%s", rep.Layers, rep.Summary(), stderr.String())
	}
	if _, ok := rep.LayerStatusOf("qos"); !ok {
		t.Fatalf("qos layer missing: %+v", rep.Layers)
	}
	watchdog, ok := rep.LayerStatusOf("watchdog")
	if !ok {
		t.Fatalf("watchdog layer missing: %+v", rep.Layers)
	}
	if procMetricsAvailable && watchdog.Status != StatusEnforced {
		t.Fatalf("watchdog unavailable despite cgo metrics: %+v", watchdog)
	}
	if layer, ok := rep.LayerStatusOf("local-executor"); !ok || layer.Status != StatusEnforced || layer.Reason != "" {
		t.Fatalf("local-executor layer must report enforced: %+v", rep.Layers)
	}
	if watchdog.Status == StatusEnforced && rep.Mode != "enforced" {
		t.Fatalf("report mode = %q, want enforced: %s", rep.Mode, rep.Summary())
	}
	res := waitDarwinHelperResult(t, stdout.String())
	if res.SecretReadErr == "" {
		t.Errorf("Seatbelt enforced but secret file was readable: %+v", res)
	}
	if !res.StateWriteOK {
		t.Errorf("state dir not writable inside Seatbelt: %+v", res)
	}
	if !res.AllowedConnectOK {
		t.Errorf("allowed loopback port connect failed: %s", res.AllowedErr)
	}
	if res.ForbiddenErr == "" {
		t.Errorf("forbidden loopback port connect succeeded inside Seatbelt: %+v", res)
	}
}

func TestDarwinSupervisorUpdateLimitsAndStop(t *testing.T) {
	cfg := darwinHelperConfig(t, "wait")
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	rep := h.Report()
	if layer, ok := rep.LayerStatusOf("watchdog"); ok && layer.Status == StatusEnforced {
		if err := h.UpdateLimits(Limits{CPUPct: 20, MemoryBytes: 96 << 20}); err != nil {
			t.Fatalf("UpdateLimits: %v", err)
		}
		rep = h.Report()
		if rep.CPULimitPct != 20 || rep.MemoryLimitBytes != 96<<20 || rep.MemoryLimitMiB != 96 {
			t.Fatalf("updated report = %+v", rep)
		}
	} else if err := h.UpdateLimits(Limits{CPUPct: 20, MemoryBytes: 96 << 20}); err == nil {
		t.Fatal("UpdateLimits succeeded without watchdog")
	}
	h.Stop(3 * time.Second)
	select {
	case <-h.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("supervised helper did not stop")
	}
}

func TestDarwinSupervisorStopKillsTrackedChild(t *testing.T) {
	cfg := darwinHelperConfig(t, "spawn")
	if !procMetricsAvailable {
		t.Skip("watchdog unavailable (built without cgo)")
	}
	childPIDFile := filepath.Join(cfg.DaemonStateDir, "child.pid")
	cfg.Env = append(cfg.Env, "QM_DARWIN_CHILD_PID="+childPIDFile)
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var childPID int
	for {
		raw, err := os.ReadFile(childPIDFile)
		if err == nil {
			if n, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil && n > 0 {
				childPID = n
				break
			}
		}
		if time.Now().After(deadline) {
			h.Stop(2 * time.Second)
			t.Skip("helper could not spawn/report child")
		}
		time.Sleep(25 * time.Millisecond)
	}
	h.Stop(2 * time.Second)
	deadline = time.Now().Add(4 * time.Second)
	for {
		if err := syscall.Kill(childPID, 0); err == syscall.ESRCH {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("child pid %d survived supervisor stop", childPID)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestDarwinLocalExecutorCapSeparation(t *testing.T) {
	if !procMetricsAvailable {
		t.Skip("watchdog process metrics unavailable (built without cgo)")
	}
	cfg := darwinHelperConfig(t, "localexec-client")
	cfg.MemoryBytes = 64 << 20
	resultPath := filepath.Join(cfg.DaemonStateDir, "localexec-result.txt")
	cfg.Env = append(cfg.Env, "QM_LOCALEXEC_RESULT="+resultPath)
	var stdout, stderr strings.Builder
	cfg.Stdout, cfg.Stderr = &stdout, &stderr
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v stderr=%s", err, stderr.String())
	}
	rep := h.Report()
	layer, ok := rep.LayerStatusOf("local-executor")
	if !ok || layer.Status != StatusEnforced {
		h.Stop(2 * time.Second)
		t.Fatalf("local-executor layer = %+v, want enforced; report=%s stderr=%s", layer, rep.Summary(), stderr.String())
	}
	var raw []byte
	deadline := time.Now().Add(12 * time.Second)
	for {
		if b, err := os.ReadFile(resultPath); err == nil && len(b) > 0 {
			raw = b
			break
		}
		select {
		case <-h.Done():
			t.Fatalf("daemon helper exited before local executor result; err=%v output=%s", h.Err(), stdout.String()+stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			h.Stop(2 * time.Second)
			t.Fatalf("local executor child did not report; report=%s stderr=%s", h.Report().Summary(), stderr.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, "ERR:") {
		h.Stop(2 * time.Second)
		t.Fatalf("local executor broker error: %s", text)
	}
	childPID, err := strconv.Atoi(text)
	if err != nil || childPID <= 0 {
		h.Stop(2 * time.Second)
		t.Fatalf("local executor result %q: %v", text, err)
	}
	if err := syscall.Kill(childPID, 0); err != nil {
		h.Stop(2 * time.Second)
		t.Fatalf("local executor child %d not alive after result: %v", childPID, err)
	}
	// The 96 MiB balloon survived the daemon watchdog's 64 MiB limit because
	// the local-executor helper subtree is excluded from donation caps.
	h.Stop(3 * time.Second)
	deadline = time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(childPID, 0); err == syscall.ESRCH {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("local executor child %d survived supervisor stop", childPID)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
