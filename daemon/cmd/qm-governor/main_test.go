package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
)

func TestMain(m *testing.M) {
	if os.Getenv("QM_GOVERNOR_TEST_SUBPROCESS") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type govProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	cfg    watchdog.ConfigFile
	config string
}

func startGovernor(t *testing.T, stateDir string) *govProc {
	t.Helper()
	cmd := exec.Command(os.Args[0],
		"-state-dir", stateDir,
		"-addr", "127.0.0.1:0",
		"-guard-ttl", "2s",
		"-watch-stdin",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.Env = append(os.Environ(), "QM_GOVERNOR_TEST_SUBPROCESS=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, "governor.json")
	deadline := time.Now().Add(8 * time.Second)
	for {
		cfg, err := watchdog.ReadConfigFile(configPath)
		if err == nil && cfg.URL != "" && cfg.Token != "" {
			p := &govProc{cmd: cmd, stdin: stdin, cfg: cfg, config: configPath}
			t.Cleanup(func() { p.stop(true) })
			return p
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("governor did not write config. output:\n%s", output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (p *govProc) stop(graceful bool) {
	if p == nil || p.cmd == nil {
		return
	}
	if graceful {
		_ = p.stdin.Close()
		done := make(chan struct{})
		go func() {
			_ = p.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
			<-done
		}
	} else {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	}
	p.cmd = nil
}

func sharedEnvelope() governor.Envelope {
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.Network.Enabled = true
	return env
}

func TestGovernorProcessPersistenceAndFailClosedLeases(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "governor-state")
	daemonStateDir := filepath.Join(t.TempDir(), "daemon-state")
	if err := os.MkdirAll(daemonStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p1 := startGovernor(t, stateDir)

	// Config is 0600 and never contains the native approval token.
	cfgRaw, err := os.ReadFile(p1.config)
	if err != nil {
		t.Fatal(err)
	}
	nativePath := filepath.Join(stateDir, "native-approval.token")
	nativeRaw, err := os.ReadFile(nativePath)
	if err != nil {
		t.Fatal(err)
	}
	nativeToken := strings.TrimSpace(string(nativeRaw))
	if len(nativeToken) != 64 {
		t.Fatalf("native token len = %d", len(nativeToken))
	}
	if strings.Contains(string(cfgRaw), nativeToken) {
		t.Fatal("governor config leaked native approval token")
	}
	if st, err := os.Stat(nativePath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("native token mode = %v err=%v", st.Mode().Perm(), err)
	}
	if _, err := os.Stat(filepath.Join(daemonStateDir, "native-approval.token")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("governor wrote native token into daemon state dir")
	}

	client, err := watchdog.NewClient(watchdog.ClientConfig{URL: p1.cfg.URL, Token: p1.cfg.Token})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if env := client.Envelope(); env.SharedMode {
		t.Fatalf("fresh governor envelope = %+v", env)
	}
	if _, err := client.UpdateUI(sharedEnvelope()); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("UI Shared enable err = %v", err)
	}
	if _, err := client.UpdateNative(sharedEnvelope(), "wrong"); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("wrong native token err = %v", err)
	}
	updated, err := client.UpdateNative(sharedEnvelope(), nativeToken)
	if err != nil || !updated.SharedMode {
		t.Fatalf("native Shared enable = %+v err=%v", updated, err)
	}
	envPath := filepath.Join(stateDir, "envelope.json")
	if st, err := os.Stat(envPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("governor envelope file mode = %v err=%v", st.Mode().Perm(), err)
	}

	guards := governor.GuardState{IdleKnown: true, IdleFor: 10 * time.Minute, PowerKnown: true}
	if err := client.ReportGuards(guards); err != nil {
		t.Fatal(err)
	}
	lease, err := client.GrantLease(time.Now())
	if err != nil || lease.ID == "" {
		t.Fatalf("lease grant = %+v err=%v", lease, err)
	}

	// Restart the watchdog process: persisted envelope survives, old leases
	// do not, and the old API token is no longer valid.
	p1.stop(true)
	if _, err := os.Stat(p1.config); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("governor shutdown left stale config")
	}
	p2 := startGovernor(t, stateDir)
	if p2.cfg.Token == p1.cfg.Token {
		t.Fatal("restarted governor reused old API token")
	}
	oldClient, err := watchdog.NewClient(watchdog.ClientConfig{URL: p2.cfg.URL, Token: p1.cfg.Token})
	if err == nil {
		oldClient.Close()
		t.Fatal("restarted governor accepted old API token")
	}
	client2, err := watchdog.NewClient(watchdog.ClientConfig{URL: p2.cfg.URL, Token: p2.cfg.Token})
	if err != nil {
		t.Fatal(err)
	}
	defer client2.Close()
	env, err := client2.FetchEnvelope()
	if err != nil || !env.SharedMode || !env.Resources.Network.Enabled {
		t.Fatalf("restarted envelope = %+v err=%v", env, err)
	}
	// The native approval token persists across watchdog restarts so the OS
	// dialog path still matches what the Tauri shell reads.
	nativeRaw2, err := os.ReadFile(nativePath)
	if err != nil || strings.TrimSpace(string(nativeRaw2)) != nativeToken {
		t.Fatalf("native token changed across restart: %q err=%v", nativeRaw2, err)
	}
	// Old lease ID is gone after restart.
	if _, err := client2.RenewLease(lease.ID, time.Now()); err == nil {
		t.Fatal("old lease survived governor restart")
	}
	// Native token persisted across restart so the OS dialog path still works.
	client2.ReportGuards(guards)
	if _, err := client2.GrantLease(time.Now()); err != nil {
		t.Fatalf("grant after restart: %v", err)
	}

	// Killing the watchdog makes the daemon client fail closed immediately.
	p2.stop(false)
	if _, err := client2.FetchEnvelope(); !errors.Is(err, governor.ErrGovernorUnavailable) {
		t.Fatalf("fetch after kill err = %v", err)
	}
	if _, err := client2.RenewLease(lease.ID, time.Now()); err == nil {
		t.Fatal("renew succeeded after governor kill")
	}
}

func buildTestBinary(t *testing.T, root, dir, pkg, name string) string {
	t.Helper()
	exe := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-p", "8", "-o", exe, pkg)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, out)
	}
	return exe
}

type daemonConfigForTest struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

func waitForDaemonConfigFile(t *testing.T, path string, timeout time.Duration, output *bytes.Buffer) daemonConfigForTest {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		raw, err := os.ReadFile(path)
		if err == nil {
			var cfg daemonConfigForTest
			if err := json.Unmarshal(raw, &cfg); err == nil && cfg.URL != "" && cfg.Token != "" {
				return cfg
			} else {
				lastErr = err
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon config %s not ready: %v\noutput:\n%s", path, lastErr, output.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestGovernorSupervisesDaemonUnderLinuxSandbox(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux supervisor adapter test")
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test source")
	}
	daemonRoot := filepath.Join(filepath.Dir(file), "..", "..")
	dir := t.TempDir()
	daemonBin := buildTestBinary(t, daemonRoot, dir, "./cmd/qm-daemon", "qm-daemon")
	governorBin := buildTestBinary(t, daemonRoot, dir, "./cmd/qm-governor", "qm-governor")
	govState := filepath.Join(dir, "gov-state")
	daemonState := filepath.Join(dir, "daemon-state")
	cmd := exec.Command(governorBin,
		"-state-dir", govState,
		"-addr", "127.0.0.1:0",
		"-guard-ttl", "5s",
		"-watch-stdin",
		"-supervise-daemon", daemonBin,
		"--",
		"-state-dir", daemonState,
		"-watch-stdin",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.Env = append(os.Environ(), "QUILTMESH_METERED=0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	// Wait for both configs: the governor starts its HTTP IPC before the
	// supervisor launches the sandboxed daemon.
	govCfgPath := filepath.Join(govState, "governor.json")
	deadline := time.Now().Add(10 * time.Second)
	var govCfg watchdog.ConfigFile
	for {
		cfg, err := watchdog.ReadConfigFile(govCfgPath)
		if err == nil && cfg.URL != "" {
			govCfg = cfg
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("governor config not ready: %v\n%s", err, output.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	daemonCfg := waitForDaemonConfigFile(t, filepath.Join(daemonState, "daemon.json"), 12*time.Second, &output)

	httpClient := &http.Client{Timeout: 5 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, daemonCfg.URL+"/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+daemonCfg.Token)
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("daemon status: %v\n%s", err, output.String())
	}
	rawStatus, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("daemon status = %d body=%s", resp.StatusCode, rawStatus)
	}
	var status struct {
		Mode    string `json:"mode"`
		Sandbox *struct {
			Platform string `json:"platform"`
			Mode     string `json:"mode"`
			Layers   []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"layers"`
		} `json:"sandbox"`
	}
	if err := json.Unmarshal(rawStatus, &status); err != nil {
		t.Fatalf("status JSON: %v body=%s", err, rawStatus)
	}
	if status.Mode != "local" {
		t.Fatalf("fresh supervised daemon mode = %q", status.Mode)
	}
	if status.Sandbox == nil || status.Sandbox.Platform != "linux" {
		t.Fatalf("daemon sandbox status missing: %s", rawStatus)
	}
	t.Logf("supervised daemon sandbox: mode=%s layers=%+v", status.Sandbox.Mode, status.Sandbox.Layers)
	if status.Sandbox.Mode == "enforced" {
		if len(status.Sandbox.Layers) != 3 {
			t.Fatalf("enforced sandbox layers = %+v", status.Sandbox.Layers)
		}
		for _, l := range status.Sandbox.Layers {
			if l.Status != "enforced" {
				t.Fatalf("enforced mode with layer %+v", l)
			}
		}
	} else {
		if status.Sandbox.Mode == "" {
			t.Fatal("degraded sandbox did not report mode")
		}
		for _, l := range status.Sandbox.Layers {
			if l.Status != "enforced" && l.Reason == "" {
				t.Fatalf("degraded layer missing reason: %+v", l)
			}
		}
	}
	// Governor /v1/status exposes the same metadata-only sandbox report.
	gReq, _ := http.NewRequest(http.MethodGet, govCfg.URL+"/v1/status", nil)
	gReq.Header.Set("Authorization", "Bearer "+govCfg.Token)
	gResp, err := httpClient.Do(gReq)
	if err != nil {
		t.Fatal(err)
	}
	var govStatus struct {
		Sandbox *json.RawMessage `json:"sandbox"`
	}
	_ = json.NewDecoder(gResp.Body).Decode(&govStatus)
	gResp.Body.Close()
	if gResp.StatusCode != http.StatusOK || govStatus.Sandbox == nil || len(*govStatus.Sandbox) == 0 {
		t.Fatalf("governor status sandbox missing: code=%d raw=%s", gResp.StatusCode, output.String())
	}
	// The daemon reached the governor IPC through the sandbox (GET envelope
	// returns the default Local envelope).
	greq, _ := http.NewRequest(http.MethodGet, daemonCfg.URL+"/api/governor", nil)
	greq.Header.Set("Authorization", "Bearer "+daemonCfg.Token)
	gresp, err := httpClient.Do(greq)
	if err != nil {
		t.Fatalf("daemon GET governor: %v", err)
	}
	rawGov, _ := io.ReadAll(gresp.Body)
	gresp.Body.Close()
	if gresp.StatusCode != http.StatusOK || !strings.Contains(string(rawGov), `"sharedMode":false`) {
		t.Fatalf("daemon governor envelope = %d %s", gresp.StatusCode, rawGov)
	}

	// Graceful governor stdin close stops the supervised daemon/unit and
	// removes both runtime config files.
	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("governor exit after stdin close: %v\n%s", err, output.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("governor did not stop supervised daemon\n%s", output.String())
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		_, err1 := os.Stat(filepath.Join(daemonState, "daemon.json"))
		_, err2 := os.Stat(govCfgPath)
		if errors.Is(err1, os.ErrNotExist) && errors.Is(err2, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("config files left after stop: daemon=%v gov=%v\n%s", err1, err2, output.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Ensure the supervised daemon process exited.
	if daemonCfg.PID > 0 {
		if err := exec.Command("kill", "-0", fmt.Sprintf("%d", daemonCfg.PID)).Run(); err == nil {
			// kill -0 can see a transient zombie; allow a short grace.
			time.Sleep(200 * time.Millisecond)
			if err := exec.Command("kill", "-0", fmt.Sprintf("%d", daemonCfg.PID)).Run(); err == nil {
				t.Fatalf("supervised daemon pid %d still alive after stop\n%s", daemonCfg.PID, output.String())
			}
		}
	}
}
