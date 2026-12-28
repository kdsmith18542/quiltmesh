//go:build windows

package supervisor

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/localexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stageprobe"
	"golang.org/x/sys/windows"
)

func TestMain(m *testing.M) {
	if os.Getenv("QM_WIN_CHAIN_HELPER") == "1" {
		os.Exit(runChainStageHelper())
	}
	if os.Getenv("QM_WIN_FAKE_DAEMON") == "1" {
		os.Exit(runFakeChainDaemon())
	}
	if len(os.Args) > 1 && os.Args[1] == "local-executor-helper" {
		os.Exit(localexec.RunHelper(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "balloon" {
		os.Exit(runBalloonHelper())
	}
	if os.Getenv(stageprobe.EnvChild) == "1" {
		// Confined stage-helper probe child (stage_helper_platform_test.go).
		stageprobe.Child(os.Stdout, VerifyStageConfinement)
		os.Exit(0)
	}
	if mode := os.Getenv("QM_WIN_SUPERVISOR_HELPER"); mode != "" {
		os.Exit(runWindowsHelper(mode))
	}
	os.Exit(m.Run())
}

func runBalloonHelper() int {
	buf := make([]byte, 96<<20)
	for i := range buf {
		buf[i] = byte(i)
	}
	// Keep the allocation above the 64 MiB test cap long enough for a
	// watchdog/job sampler to notice if it were in the capped scope.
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

type winHelperResult struct {
	SecretReadErr  string `json:"secretReadErr"`
	EscapeWriteErr string `json:"escapeWriteErr"`
	HomeListErr    string `json:"homeListErr"`
	StateWriteOK   bool   `json:"stateWriteOk"`
}

func runWindowsHelper(mode string) int {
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
	case "metered":
		if p := os.Getenv("QM_WIN_STATE"); p != "" {
			_ = os.WriteFile(filepath.Join(p, "metered.txt"), []byte(hardware.DetectMetered()), 0o600)
		}
		return 0
	case "probe":
		var res winHelperResult
		if p := os.Getenv("QM_WIN_SECRET"); p != "" {
			if _, err := os.ReadFile(p); err != nil {
				res.SecretReadErr = err.Error()
			}
		}
		if p := os.Getenv("QM_WIN_ESCAPE"); p != "" {
			if err := os.WriteFile(p, []byte("escape"), 0o600); err != nil {
				res.EscapeWriteErr = err.Error()
			}
		}
		home := os.Getenv("USERPROFILE")
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home != "" {
			if _, err := os.ReadDir(home); err != nil {
				res.HomeListErr = err.Error()
			}
		}
		if dir := os.Getenv("QM_WIN_STATE"); dir != "" {
			res.StateWriteOK = os.WriteFile(filepath.Join(dir, "helper-write.txt"), []byte("ok"), 0o600) == nil
		}
		raw, _ := json.Marshal(res)
		_, _ = os.Stdout.Write(append(raw, '\n'))
		return 0
	case "planner-over":
		// Touch memory above the planner job ceiling; the job watchdog should
		// end only this process.
		var held [][]byte
		const chunk = 32 << 20
		for i := 0; i < 120; i++ { // 3.75 GiB, above the 3 GiB ceiling
			buf := make([]byte, chunk)
			for j := 0; j < len(buf); j += 4096 {
				buf[j] = byte(i)
			}
			held = append(held, buf)
		}
		runtime.KeepAlive(held)
		return 3
	case "planner-sleep":
		time.Sleep(30 * time.Second)
		return 0
	case "spawn":
		child := exec.Command(os.Args[0])
		child.Env = envValueWith(append([]string(nil), os.Environ()...), "QM_WIN_SUPERVISOR_HELPER", "sleep")
		// Do not leave stdio nil: Go's default opens NUL, which is denied
		// inside an AppContainer. Pipes (os/exec with non-file targets) work.
		child.Stdin = strings.NewReader("")
		child.Stdout, child.Stderr = io.Discard, io.Discard
		if err := child.Start(); err != nil {
			if p := os.Getenv("QM_WIN_CHILD_PID"); p != "" {
				_ = os.WriteFile(p+".err", []byte(err.Error()), 0o600)
			}
			return 2
		}
		if p := os.Getenv("QM_WIN_CHILD_PID"); p != "" {
			_ = os.WriteFile(p, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		// Exit without killing the child: KILL_ON_JOB_CLOSE must reap it when
		// the supervisor closes the last Job Object handle.
		_, _ = io.Copy(io.Discard, os.Stdin)
		return 0
	}
	return 2
}

func TestWindowsJobLimitFlagsAndCPURate(t *testing.T) {
	flags := windowsJobLimitFlags(0)
	if flags&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE == 0 || flags&windows.JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION == 0 {
		t.Fatalf("missing release/exception flags: %#x", flags)
	}
	if flags&windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK != 0 || flags&windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK != 0 {
		t.Fatalf("breakaway must stay disabled: %#x", flags)
	}
	if flags&windows.JOB_OBJECT_LIMIT_JOB_MEMORY != 0 {
		t.Fatalf("memory limit flag set for zero limit: %#x", flags)
	}
	flags = windowsJobLimitFlags(64 << 20)
	if flags&windows.JOB_OBJECT_LIMIT_JOB_MEMORY == 0 {
		t.Fatalf("memory limit flag missing: %#x", flags)
	}
	if got := windowsCpuRate(10); got != 1000 {
		t.Fatalf("windowsCpuRate(10) = %d, want 1000", got)
	}
	if got := windowsCpuRate(0.5); got != 50 {
		t.Fatalf("windowsCpuRate(0.5) = %d, want 50", got)
	}
	if got := windowsCpuRate(200); got != 10000 {
		t.Fatalf("windowsCpuRate(200) = %d, want clamp 10000", got)
	}
	if got := windowsCpuRate(0); got != 0 {
		t.Fatalf("windowsCpuRate(0) = %d, want 0", got)
	}
}

func helperConfig(t *testing.T, mode string) Config {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "state")
	env := envValueWith(append([]string(nil), os.Environ()...), "QM_WIN_SUPERVISOR_HELPER", mode)
	env = envValueWith(env, "QM_WIN_STATE", stateDir)
	return Config{
		Command:           []string{os.Args[0]},
		DaemonStateDir:    stateDir,
		CPUPct:            10,
		MemoryBytes:       128 << 20,
		LocalExecutorPath: os.Args[0],
		Env:               env,
	}
}

func TestWindowsJobSupervisorReportsAndUpdatesLimits(t *testing.T) {
	cfg := helperConfig(t, "wait")
	var stdout, stderr strings.Builder
	cfg.Stdout, cfg.Stderr = &stdout, &stderr
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v stderr=%s", err, stderr.String())
	}
	rep := h.Report()
	if rep.Platform != "windows" {
		t.Fatalf("platform = %q", rep.Platform)
	}
	jobLayer, ok := rep.LayerStatusOf("job")
	if !ok {
		t.Fatalf("job layer missing: %+v", rep.Layers)
	}
	if jobLayer.Status != StatusEnforced {
		t.Fatalf("job layer = %+v, want enforced; report=%s stderr=%s", jobLayer, rep.Summary(), stderr.String())
	}
	iso, ok := rep.LayerStatusOf("isolation")
	if !ok || iso.Status != StatusEnforced || iso.Reason != "" {
		t.Fatalf("isolation layer = %+v, want enforced (AppContainer); report=%s stderr=%s", iso, rep.Summary(), stderr.String())
	}
	if rep.Mode != "enforced" {
		t.Fatalf("report mode = %q, want enforced (job+isolation+local-executor): %s", rep.Mode, rep.Summary())
	}
	if layer, ok := rep.LayerStatusOf("local-executor"); !ok || layer.Status != StatusEnforced || layer.Reason != "" {
		t.Fatalf("local-executor must report enforced: %+v", rep.Layers)
	}
	if rep.CPULimitPct != 10 || rep.MemoryLimitBytes != 128<<20 {
		t.Fatalf("report limits = %+v", rep)
	}
	if err := h.UpdateLimits(Limits{CPUPct: 5, MemoryBytes: 96 << 20}); err != nil {
		t.Fatalf("UpdateLimits: %v", err)
	}
	rep = h.Report()
	if rep.CPULimitPct != 5 || rep.MemoryLimitBytes != 96<<20 || rep.MemoryLimitMiB != 96 {
		t.Fatalf("updated report = %+v", rep)
	}
	if err := h.UpdateLimits(Limits{}); err == nil {
		t.Fatal("invalid limits accepted")
	}
	h.Stop(3 * time.Second)
	if err := h.Err(); err != nil {
		t.Fatalf("helper exit err = %v", err)
	}
}

func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

func TestWindowsAppContainerBlocksOutsideAccessAndAllowsState(t *testing.T) {
	cfg := helperConfig(t, "probe")
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("do-not-read"), 0o600); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(outside, "escape.txt")
	cfg.Env = append(cfg.Env,
		"QM_WIN_SECRET="+secret,
		"QM_WIN_ESCAPE="+escape,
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
	iso, ok := h.Report().LayerStatusOf("isolation")
	if !ok || iso.Status != StatusEnforced {
		t.Fatalf("isolation not enforced: report=%s stderr=%s", h.Report().Summary(), stderr.String())
	}
	line := strings.TrimSpace(stdout.String())
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	var res winHelperResult
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("parse helper output %q: %v stderr=%s", stdout.String(), err, stderr.String())
	}
	if res.SecretReadErr == "" {
		t.Errorf("AppContainer enforced but outside secret was readable: %+v", res)
	}
	if res.EscapeWriteErr == "" {
		t.Errorf("AppContainer enforced but outside write succeeded: %+v", res)
	}
	if res.HomeListErr == "" {
		t.Errorf("AppContainer enforced but user home was listable: %+v", res)
	}
	if !res.StateWriteOK {
		t.Errorf("state dir not writable inside AppContainer: %+v stderr=%s", res, stderr.String())
	}
	if _, err := os.Stat(escape); err == nil {
		t.Fatal("escape file was created outside the AppContainer state dir")
	}
	h.Stop(2 * time.Second)
}

func TestWindowsJobStopKillsChildProcesses(t *testing.T) {
	cfg := helperConfig(t, "spawn")
	childPIDFile := filepath.Join(cfg.DaemonStateDir, "child.pid")
	cfg.Env = append(cfg.Env, "QM_WIN_CHILD_PID="+childPIDFile)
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
			errRaw, _ := os.ReadFile(childPIDFile + ".err")
			t.Fatalf("helper could not report child pid (err=%s); report=%s", strings.TrimSpace(string(errRaw)), h.Report().Summary())
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !processAlive(childPID) {
		h.Stop(2 * time.Second)
		t.Fatalf("child helper %d was not observed alive before Stop", childPID)
	}
	h.Stop(2 * time.Second)
	deadline = time.Now().Add(3 * time.Second)
	for processAlive(childPID) {
		if time.Now().After(deadline) {
			t.Fatalf("child pid %d survived Job Object termination", childPID)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestWindowsLocalExecutorCapSeparation(t *testing.T) {
	cfg := helperConfig(t, "localexec-client")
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
	if rep.Mode != "enforced" {
		h.Stop(2 * time.Second)
		t.Fatalf("report mode = %q, want enforced: %s", rep.Mode, rep.Summary())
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
	if !processAlive(childPID) {
		h.Stop(2 * time.Second)
		t.Fatalf("local executor child %d not alive after writing result", childPID)
	}
	// The 96 MiB balloon survived the daemon's 64 MiB capped Job because it
	// ran in the separate uncapped local-executor job.
	h.Stop(3 * time.Second)
	deadline = time.Now().Add(5 * time.Second)
	for processAlive(childPID) {
		if time.Now().After(deadline) {
			t.Fatalf("local executor child %d survived supervisor stop", childPID)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
