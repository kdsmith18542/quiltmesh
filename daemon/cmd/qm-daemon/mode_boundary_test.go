package main

import (
	"bytes"
	"encoding/json"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
)

// TestMain doubles as the qm-daemon executable when spawned by the mode-boundary
// test below, so the test exercises the real daemon process/socket/wiring
// without building a separate binary first.
func TestMain(m *testing.M) {
	// The sandbox starts this binary again to set itself up inside.
	if os.Getenv("QM_DAEMON_TEST_SUBPROCESS") == "1" || len(os.Args) > 1 && os.Args[1] == "sandbox-exec" {
		main()
		os.Exit(0)
	}
	// Pin machine totals so the 10%-of-machine memory ceiling does not
	// depend on the test host's RAM or GPU.
	restore := governor.OverrideMachineMemory(governor.MachineMemory{RAMBytes: 64 << 30, VRAMBytes: 16 << 30})
	// The daemons that tests start must not measure against the real server.
	os.Setenv("QUILTMESH_MIRROR", "")
	code := m.Run()
	restore()
	os.Exit(code)
}

type daemonConfigFile struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

type processSockets struct {
	tcpListen []string
	udp       []string
}

// inspectProcessSockets maps this process's socket inodes from /proc/<pid>/fd
// to network-namespace tables and returns listening TCP endpoints and all UDP
// endpoints owned by the daemon process.
func inspectProcessSockets(pid int) (processSockets, error) {
	fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return processSockets{}, err
	}
	inodes := map[string]bool{}
	for _, entry := range entries {
		link, err := os.Readlink(filepath.Join(fdDir, entry.Name()))
		if err != nil {
			continue
		}
		if strings.HasPrefix(link, "socket:[") && strings.HasSuffix(link, "]") {
			inodes[strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")] = true
		}
	}
	var out processSockets
	for _, name := range []string{"tcp", "tcp6"} {
		rows, err := readProcNet(pid, name)
		if err != nil {
			return out, err
		}
		for _, fields := range rows {
			if len(fields) < 10 || !inodes[fields[9]] {
				continue
			}
			if fields[3] == "0A" {
				out.tcpListen = append(out.tcpListen, fields[1])
			}
		}
	}
	for _, name := range []string{"udp", "udp6"} {
		rows, err := readProcNet(pid, name)
		if err != nil {
			return out, err
		}
		for _, fields := range rows {
			if len(fields) < 10 || !inodes[fields[9]] {
				continue
			}
			out.udp = append(out.udp, fields[1])
		}
	}
	return out, nil
}

func readProcNet(pid int, table string) ([][]string, error) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "net", table))
	if err != nil {
		return nil, err
	}
	var rows [][]string
	for i, line := range strings.Split(string(raw), "\n") {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		rows = append(rows, strings.Fields(line))
	}
	return rows, nil
}

func makeTestTracker(hits *atomic.Int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "tracker must not be called", http.StatusInternalServerError)
	}))
}

type daemonStatusBody struct {
	Mode     string `json:"mode"`
	Governor *struct {
		Envelope struct {
			SharedMode bool `json:"sharedMode"`
			Resources  struct {
				Network struct {
					Enabled bool `json:"enabled"`
				} `json:"network"`
			} `json:"resources"`
		} `json:"envelope"`
		ActiveLeases int `json:"activeLeases"`
	} `json:"governor"`
}

func buildGovernorBinary(t *testing.T, dir string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test source path")
	}
	daemonRoot := filepath.Join(filepath.Dir(file), "..", "..")
	name := "qm-governor"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-p", "8", "-o", exe, "./cmd/qm-governor")
	cmd.Dir = daemonRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build qm-governor: %v\n%s", err, out)
	}
	return exe
}

type runningTestGovernor struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	output *bytes.Buffer
}

func (g *runningTestGovernor) stop(graceful bool) {
	if g == nil || g.cmd == nil {
		return
	}
	if graceful {
		_ = g.stdin.Close()
		done := make(chan struct{})
		go func() {
			_ = g.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = g.cmd.Process.Kill()
			<-done
		}
	} else {
		_ = g.cmd.Process.Kill()
		_ = g.cmd.Wait()
	}
	g.cmd = nil
}

func startTestGovernor(t *testing.T, exe, stateDir string) (*runningTestGovernor, watchdog.ConfigFile) {
	t.Helper()
	cmd := exec.Command(exe,
		"-state-dir", stateDir,
		"-addr", "127.0.0.1:0",
		"-guard-ttl", "5s",
		"-watch-stdin",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	proc := &runningTestGovernor{cmd: cmd, stdin: stdin, output: &output}
	configPath := filepath.Join(stateDir, "governor.json")
	deadline := time.Now().Add(8 * time.Second)
	for {
		cfg, err := watchdog.ReadConfigFile(configPath)
		if err == nil && cfg.URL != "" && cfg.Token != "" {
			return proc, cfg
		}
		if time.Now().After(deadline) {
			proc.stop(false)
			t.Fatalf("governor did not write config. output:\n%s", output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLocalModeBoundaryNetworkCaptureAndSharedToLocalStop(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process socket capture uses Linux /proc")
	}
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	governorStateDir := filepath.Join(dir, "governor-state")
	governorExe := buildGovernorBinary(t, dir)
	gov, govCfg := startTestGovernor(t, governorExe, governorStateDir)
	defer func() { gov.stop(true) }()
	logPath := filepath.Join(dir, "sidecar.log")
	scriptPath := filepath.Join(dir, "fake-sidecar.sh")
	script := "#!/bin/sh\n" +
		"printf 'start\\n' >> \"" + logPath + "\"\n" +
		"while IFS= read -r line; do\n" +
		"  id=$(printf '%s\\n' \"$line\" | sed -n 's/.*\"id\":\\([0-9][0-9]*\\).*/\\1/p')\n" +
		"  printf '{\"ev\":\"ack\",\"id\":%s}\\n' \"$id\"\n" +
		"done\n" +
		"printf 'exit\\n' >> \"" + logPath + "\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var trackerHits atomic.Int64
	tracker := makeTestTracker(&trackerHits)
	defer tracker.Close()

	cmd := exec.Command(os.Args[0],
		"-state-dir", stateDir,
		"-addr", "127.0.0.1:0",
		"-sidecar", scriptPath,
		"-tracker", tracker.URL,
		"-requests-url", "",
		"-governor-config", filepath.Join(governorStateDir, "governor.json"),
		"-watch-stdin",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.Env = append(os.Environ(),
		"QM_DAEMON_TEST_SUBPROCESS=1",
		"QUILTMESH_METERED=0",
		"QUILTMESH_STATE_DIR="+stateDir,
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()

	cfg := waitForDaemonConfig(t, stateDir, &output)
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	waitForDaemonHealth(t, client, cfg)

	// Fresh install defaults to Local inference.
	var statusBody daemonStatusBody
	status := daemonRequest(t, client, cfg, http.MethodGet, "/api/status", "", nil)
	decodeJSON(t, status, &statusBody)
	if statusBody.Mode != "local" || statusBody.Governor == nil || statusBody.Governor.Envelope.SharedMode ||
		statusBody.Governor.Envelope.Resources.Network.Enabled || statusBody.Governor.ActiveLeases != 0 {
		t.Fatalf("Local status = %+v", statusBody)
	}

	// Allow several governor guard ticks; Local inference must never start the
	// P2P sidecar, contact the tracker, or bind non-loopback sockets/UDP.
	time.Sleep(700 * time.Millisecond)
	if raw, err := os.ReadFile(logPath); err == nil && len(raw) != 0 {
		t.Fatalf("Local inference started the sidecar: %q", raw)
	}
	if hits := trackerHits.Load(); hits != 0 {
		t.Fatalf("Local inference contacted tracker %d time(s)", hits)
	}
	sockets, err := inspectProcessSockets(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	assertBoundarySockets(t, sockets, cfg.URL, "Local inference")

	// Supervisor reports idle/power; the watchdog requires fresh guards before
	// granting a donor lease.
	idleResp := daemonRequest(t, client, cfg, http.MethodPut, "/api/idle", `{"idleSeconds":600}`, nil)
	if idleResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(idleResp.Body)
		t.Fatalf("idle report status = %d body=%s", idleResp.StatusCode, body)
	}
	idleResp.Body.Close()
	powerResp := daemonRequest(t, client, cfg, http.MethodPut, "/api/power", `{"onBattery":false}`, nil)
	if powerResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(powerResp.Body)
		t.Fatalf("power report status = %d body=%s", powerResp.StatusCode, body)
	}
	powerResp.Body.Close()

	// Native approval enables Shared mode + seeding (simulates the native
	// dialog path), starting the sidecar. The 0600 native token lives in the
	// governor-owned state dir, never the daemon state dir.
	if _, err := os.Stat(filepath.Join(stateDir, "native-approval.token")); !os.IsNotExist(err) {
		t.Fatalf("daemon state dir unexpectedly contains native token: %v", err)
	}
	tokenRaw, err := os.ReadFile(filepath.Join(governorStateDir, "native-approval.token"))
	if err != nil {
		t.Fatalf("read governor native approval token: %v", err)
	}
	nativeToken := strings.TrimSpace(string(tokenRaw))
	// Use the raw JSON envelope for the native update after enabling mode/network.
	var env map[string]any
	rawGov := daemonRequest(t, client, cfg, http.MethodGet, "/api/governor", "", nil)
	decodeJSONToMap(t, rawGov, &env)
	env["sharedMode"] = true
	if resources, ok := env["resources"].(map[string]any); ok {
		if network, ok := resources["network"].(map[string]any); ok {
			network["enabled"] = true
		}
	}
	nativeBody, _ := json.Marshal(env)
	nativeResp := daemonRequest(t, client, cfg, http.MethodPut, "/api/governor/native", string(nativeBody), map[string]string{
		"X-QM-Native-Approval": nativeToken,
	})
	if nativeResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(nativeResp.Body)
		t.Fatalf("native enable Shared status = %d body=%s", nativeResp.StatusCode, body)
	}
	nativeResp.Body.Close()
	waitForFileContains(t, logPath, "start", 5*time.Second)
	waitForActiveLease(t, client, cfg, &statusBody, true)
	if statusBody.Governor == nil || statusBody.Governor.ActiveLeases < 1 {
		t.Fatalf("Shared status without active governor lease: %+v", statusBody)
	}
	if st, err := os.Stat(filepath.Join(governorStateDir, "envelope.json")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("governor envelope file mode = %v err=%v", st.Mode().Perm(), err)
	}
	assertGovernorLeaseCount(t, govCfg, 1, true)

	// Shared mode still exposes only the loopback API socket (the fake sidecar
	// has no network sockets; the daemon must not open P2P ports itself).
	sockets, err = inspectProcessSockets(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	assertBoundarySockets(t, sockets, cfg.URL, "Shared mode before Local switch")

	// Leaving Shared mode through the lower-only UI API stops the sidecar and
	// revokes leases before Local is reported.
	settingsRaw := daemonRequest(t, client, cfg, http.MethodGet, "/api/settings", "", nil)
	var settings map[string]any
	decodeJSONToMap(t, settingsRaw, &settings)
	if settings["sharedMode"] != true || settings["seeding"] != true {
		t.Fatalf("settings after native enable = %+v", settings)
	}
	settings["sharedMode"] = false
	settings["seeding"] = true // stale toggle must be normalized away
	leaveBody, _ := json.Marshal(settings)
	leaveResp := daemonRequest(t, client, cfg, http.MethodPut, "/api/settings", string(leaveBody), nil)
	if leaveResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(leaveResp.Body)
		t.Fatalf("leave Shared status = %d body=%s", leaveResp.StatusCode, body)
	}
	leaveResp.Body.Close()
	waitForFileContains(t, logPath, "exit", 5*time.Second)
	waitForDaemonLocal(t, client, cfg, &statusBody)
	waitForActiveLease(t, client, cfg, &statusBody, false)
	if statusBody.Governor == nil || statusBody.Governor.ActiveLeases != 0 || statusBody.Governor.Envelope.SharedMode ||
		statusBody.Governor.Envelope.Resources.Network.Enabled {
		t.Fatalf("Local status after Shared->Local = %+v", statusBody)
	}
	assertGovernorLeaseCount(t, govCfg, 0, false)
	sockets, err = inspectProcessSockets(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	assertBoundarySockets(t, sockets, cfg.URL, "Shared->Local")
	if hits := trackerHits.Load(); hits != 0 {
		t.Fatalf("daemon contacted tracker %d time(s) without a seed", hits)
	}

	// Re-enable Shared via native approval, then kill the watchdog: donor work
	// fails closed (leases cannot renew), and the lower-only leave-Shared API
	// still stops the sidecar and queues a pending local envelope for
	// reconciliation on the next watchdog start.
	reenable := daemonRequest(t, client, cfg, http.MethodGet, "/api/governor", "", nil)
	decodeJSONToMap(t, reenable, &env)
	env["sharedMode"] = true
	if resources, ok := env["resources"].(map[string]any); ok {
		if network, ok := resources["network"].(map[string]any); ok {
			network["enabled"] = true
		}
	}
	reenableBody, _ := json.Marshal(env)
	reenableResp := daemonRequest(t, client, cfg, http.MethodPut, "/api/governor/native", string(reenableBody), map[string]string{
		"X-QM-Native-Approval": nativeToken,
	})
	if reenableResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(reenableResp.Body)
		t.Fatalf("re-enable Shared status = %d body=%s", reenableResp.StatusCode, body)
	}
	reenableResp.Body.Close()
	waitForOccurrences(t, logPath, "start", 2, 5*time.Second)
	waitForActiveLease(t, client, cfg, &statusBody, true)

	gov.stop(false)
	waitForActiveLease(t, client, cfg, &statusBody, false)

	offlineLeave := daemonRequest(t, client, cfg, http.MethodGet, "/api/settings", "", nil)
	var offlineSettings map[string]any
	decodeJSONToMap(t, offlineLeave, &offlineSettings)
	if offlineSettings["sharedMode"] != true || offlineSettings["seeding"] != true {
		t.Fatalf("settings before offline leave = %+v", offlineSettings)
	}
	offlineSettings["sharedMode"] = false
	offlineLeaveBody, _ := json.Marshal(offlineSettings)
	offlineLeaveResp := daemonRequest(t, client, cfg, http.MethodPut, "/api/settings", string(offlineLeaveBody), nil)
	if offlineLeaveResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(offlineLeaveResp.Body)
		t.Fatalf("offline leave Shared status = %d body=%s", offlineLeaveResp.StatusCode, body)
	}
	offlineLeaveResp.Body.Close()
	waitForOccurrences(t, logPath, "exit", 2, 5*time.Second)
	waitForDaemonLocal(t, client, cfg, &statusBody)
	if statusBody.Governor == nil || statusBody.Governor.ActiveLeases != 0 || statusBody.Governor.Envelope.SharedMode {
		t.Fatalf("Local status after offline leave = %+v", statusBody)
	}
	pendingPath := filepath.Join(stateDir, "pending-governor-envelope.json")
	if st, err := os.Stat(pendingPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("pending governor envelope mode = %v err=%v", st, err)
	}
	// The watchdog-owned envelope still says Shared (it was dead when the user
	// left); reconciliation is what will apply the lower-only leave on restart.
	if raw, err := os.ReadFile(filepath.Join(governorStateDir, "envelope.json")); err != nil || !strings.Contains(string(raw), `"sharedMode": true`) {
		t.Fatalf("watchdog envelope unexpectedly changed offline: %s err=%v", raw, err)
	}
	sockets, err = inspectProcessSockets(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	assertBoundarySockets(t, sockets, cfg.URL, "offline Shared->Local")
	if hits := trackerHits.Load(); hits != 0 {
		t.Fatalf("daemon contacted tracker %d time(s) after offline leave", hits)
	}
}

func assertBoundarySockets(t *testing.T, sockets processSockets, cfgURL, phase string) {
	t.Helper()
	if len(sockets.udp) != 0 {
		t.Fatalf("%s opened UDP socket(s): %v", phase, sockets.udp)
	}
	if len(sockets.tcpListen) != 1 {
		t.Fatalf("%s listening TCP sockets = %v, want exactly the loopback API", phase, sockets.tcpListen)
	}
	// /proc/net/tcp encodes 127.0.0.1 as 0100007F.
	if !strings.HasPrefix(sockets.tcpListen[0], "0100007F:") {
		t.Fatalf("%s API socket not loopback: %s (cfg %s)", phase, sockets.tcpListen[0], cfgURL)
	}
}

func waitForDaemonConfig(t *testing.T, stateDir string, output *bytes.Buffer) daemonConfigFile {
	t.Helper()
	path := filepath.Join(stateDir, "daemon.json")
	deadline := time.Now().Add(8 * time.Second)
	for {
		raw, err := os.ReadFile(path)
		if err == nil {
			var cfg daemonConfigFile
			if json.Unmarshal(raw, &cfg) == nil && cfg.URL != "" && cfg.Token != "" {
				return cfg
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon did not write config. output:\n%s", output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func daemonRequest(t *testing.T, client *http.Client, cfg daemonConfigFile, method, path, body string, headers map[string]string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, cfg.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func decodeJSON(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status %d: %s", resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

func decodeJSONToMap(t *testing.T, resp *http.Response, dst *map[string]any) {
	t.Helper()
	decodeJSON(t, resp, dst)
}

func waitForOccurrences(t *testing.T, path, needle string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		raw, _ := os.ReadFile(path)
		if strings.Count(string(raw), needle) >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d occurrence(s) of %q in %s (have %q)", want, needle, path, raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitForFileContains(t *testing.T, path, needle string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		raw, _ := os.ReadFile(path)
		if strings.Contains(string(raw), needle) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q in %s (have %q)", needle, path, raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitForDaemonHealth(t *testing.T, client *http.Client, cfg daemonConfigFile) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, _ := http.NewRequest(http.MethodGet, cfg.URL+"/api/health", nil)
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		if r, err := client.Do(req); err == nil {
			_ = r.Body.Close()
			if r.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon API did not become healthy")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitForActiveLease(t *testing.T, client *http.Client, cfg daemonConfigFile, dst *daemonStatusBody, wantActive bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp := daemonRequest(t, client, cfg, http.MethodGet, "/api/status", "", nil)
		decodeJSON(t, resp, dst)
		active := dst.Governor != nil && dst.Governor.ActiveLeases > 0
		if active == wantActive {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("active lease state did not become %v: %+v", wantActive, dst)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func assertGovernorLeaseCount(t *testing.T, cfg watchdog.ConfigFile, want int, atLeast bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, _ := http.NewRequest(http.MethodGet, cfg.URL+"/v1/status", nil)
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("governor status: %v", err)
		}
		var body struct {
			Governor struct {
				ActiveLeases int `json:"activeLeases"`
			} `json:"governor"`
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			got := body.Governor.ActiveLeases
			if (atLeast && got >= want) || (!atLeast && got == want) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("governor activeLeases did not reach %d (atLeast=%v): %s", want, atLeast, raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitForDaemonLocal(t *testing.T, client *http.Client, cfg daemonConfigFile, dst *daemonStatusBody) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp := daemonRequest(t, client, cfg, http.MethodGet, "/api/status", "", nil)
		decodeJSON(t, resp, dst)
		if dst.Mode == "local" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon did not report local mode: %+v", dst)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
