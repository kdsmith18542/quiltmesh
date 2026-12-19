//go:build darwin

package supervisor

import (
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("QM_DARWIN_SUPERVISOR_HELPER"); mode != "" {
		os.Exit(runDarwinHelper(mode))
	}
	os.Exit(m.Run())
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
	case "spawn":
		child := exec.Command(os.Args[0])
		child.Env = envValueWith(append([]string(nil), os.Environ()...), "QM_DARWIN_SUPERVISOR_HELPER", "sleep")
		child.Stdout, child.Stderr = nil, nil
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
		Command:        []string{os.Args[0]},
		DaemonStateDir: stateDir,
		CPUPct:         10,
		MemoryBytes:    64 << 20,
		Env:            envValueWith(append([]string(nil), os.Environ()...), "QM_DARWIN_SUPERVISOR_HELPER", mode),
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
	if layer, ok := rep.LayerStatusOf("local-executor"); !ok || layer.Status != StatusUnavailable || layer.Reason == "" {
		t.Fatalf("local-executor layer must honestly report unavailable: %+v", rep.Layers)
	}
	if rep.Mode != "degraded" {
		t.Fatalf("report mode = %q, want degraded until Local-executor separation exists: %s", rep.Mode, rep.Summary())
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
