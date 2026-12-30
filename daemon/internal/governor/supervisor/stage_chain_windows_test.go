//go:build windows

package supervisor

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
	"golang.org/x/sys/windows"
)

type vkInstanceCreateInfo struct {
	sType                   uint32
	pad                     uint32
	pNext                   uintptr
	flags                   uint32
	pad2                    uint32
	pApplicationInfo        uintptr
	enabledLayerCount       uint32
	pad3                    uint32
	ppEnabledLayerNames     uintptr
	enabledExtensionCount   uint32
	pad4                    uint32
	ppEnabledExtensionNames uintptr
}

func probeVulkan() string {
	dll := windows.NewLazySystemDLL("vulkan-1.dll")
	if err := dll.Load(); err != nil {
		return "load: " + err.Error()
	}
	ci := vkInstanceCreateInfo{sType: 1}
	var inst uintptr
	r, _, _ := dll.NewProc("vkCreateInstance").Call(uintptr(unsafe.Pointer(&ci)), 0, uintptr(unsafe.Pointer(&inst)))
	if int32(r) == 0 && inst != 0 {
		dll.NewProc("vkDestroyInstance").Call(inst, 0)
	}
	return fmt.Sprintf("result=%d", int32(r))
}

type chainTestResult struct {
	DaemonSecretErr string `json:"daemonSecretErr"`
	HelperOutput    string `json:"helperOutput"`
	SpawnErr        string `json:"spawnErr"`
	PlannerExit     int    `json:"plannerExit"`
	PlannerSpawnErr string `json:"plannerSpawnErr"`
}

func runFakeChainDaemon() int {
	state := os.Getenv("QM_CHAIN_STATE")
	resultPath := filepath.Join(state, "result.json")
	writeResult := func(r chainTestResult) {
		raw, _ := json.Marshal(r)
		_ = os.WriteFile(resultPath, raw, 0o600)
	}
	res := chainTestResult{}
	if _, err := os.ReadFile(filepath.Join(state, "node.key")); err != nil {
		res.DaemonSecretErr = err.Error()
	}
	work := filepath.Join(state, "chain-work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		res.SpawnErr = "mkdir work: " + err.Error()
		writeResult(res)
		return 1
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		res.SpawnErr = "listen: " + err.Error()
		writeResult(res)
		return 1
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	acceptDone := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			acceptDone <- "accept err: " + err.Error()
			return
		}
		defer c.Close()
		buf := make([]byte, 4)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err = io.ReadFull(c, buf)
		if err == nil {
			_, _ = c.Write([]byte("pong"))
		}
		acceptDone <- fmt.Sprintf("read=%q err=%v", buf, err)
	}()
	client, ok, err := stagebroker.FromEnv()
	if err != nil || !ok {
		res.SpawnErr = fmt.Sprintf("broker: ok=%v err=%v", ok, err)
		writeResult(res)
		return 1
	}
	env := []string{
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"QM_WIN_CHAIN_HELPER=1",
		"QM_CHAIN_SECRET=" + filepath.Join(state, "node.key"),
		"QM_CHAIN_MODEL=" + filepath.Join(state, "model.gguf"),
		"QM_CHAIN_WORK=" + filepath.Join(work, "out.txt"),
		"QM_CHAIN_USERFILE=" + filepath.Join(os.Getenv("USERPROFILE"), "chain-user-secret.txt"),
		"QM_CHAIN_PORT=" + fmt.Sprint(port),
	}
	h, err := client.SpawnChainStage(stagebroker.ChainSpawnRequest{
		Args:          []string{"chain-helper"},
		Dir:           work,
		Env:           env,
		ReadOnlyDirs:  []string{filepath.Dir(os.Getenv("QM_CHAIN_EXE"))},
		ReadOnlyFiles: []string{filepath.Join(state, "model.gguf")},
	}, 20*time.Second)
	if err != nil {
		res.SpawnErr = err.Error()
		writeResult(res)
		return 1
	}
	if h.Stdin != nil {
		_ = h.Stdin.Close()
	}
	out, _ := io.ReadAll(h.Stdout)
	<-h.Done()
	res.HelperOutput = string(out)
	select {
	case got := <-acceptDone:
		res.HelperOutput += "\nloopback: " + got
	case <-time.After(3 * time.Second):
		res.HelperOutput += "\nloopback: timeout"
	}
	// A planner that allocates above its own job ceiling must die without
	// taking down this daemon (which runs under a much smaller job cap).
	planEnv := []string{
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"QM_WIN_SUPERVISOR_HELPER=planner-over",
	}
	ph, err := client.SpawnChainStage(stagebroker.ChainSpawnRequest{
		Args:         []string{"plan-split"},
		Dir:          work,
		Env:          planEnv,
		ReadOnlyDirs: []string{filepath.Dir(os.Getenv("QM_CHAIN_EXE"))},
	}, 20*time.Second)
	if err != nil {
		res.PlannerSpawnErr = err.Error()
	} else {
		if ph.Stdin != nil {
			_ = ph.Stdin.Close()
		}
		<-ph.Done()
		res.PlannerExit = ph.ExitCode()
	}
	writeResult(res)
	return 0
}

func runChainStageHelper() int {
	report := map[string]any{}
	tok := windows.GetCurrentProcessToken()
	var caps int
	buf := make([]uint64, 128)
	var n uint32
	if err := windows.GetTokenInformation(tok, 30, (*byte)(unsafe.Pointer(&buf[0])), uint32(len(buf)*8), &n); err == nil {
		tg := (*windows.Tokengroups)(unsafe.Pointer(&buf[0]))
		caps = int(tg.GroupCount)
	}
	report["capabilities"] = caps
	if os.Getenv("QM_CHAIN_VK") == "1" {
		report["vk"] = probeVulkan()
	}
	if _, err := os.ReadFile(os.Getenv("QM_CHAIN_SECRET")); err == nil {
		report["secret"] = "unexpectedly readable"
	} else {
		report["secret"] = "blocked: " + err.Error()
	}
	if b, err := os.ReadFile(os.Getenv("QM_CHAIN_MODEL")); err == nil && string(b) == "model-data" {
		report["model"] = "ok"
	} else {
		report["model"] = fmt.Sprintf("err=%v", err)
	}
	if err := os.WriteFile(os.Getenv("QM_CHAIN_WORK"), []byte("stage-wrote"), 0o600); err == nil {
		report["work"] = "ok"
	} else {
		report["work"] = err.Error()
	}
	if _, err := os.ReadFile(os.Getenv("QM_CHAIN_USERFILE")); err == nil {
		report["userfile"] = "unexpectedly readable"
	} else {
		report["userfile"] = "blocked: " + err.Error()
	}
	// Kernel objects created by the stage token must let the stage open them
	// again: the Vulkan loader/driver does this for its named events/sections.
	eventName, _ := windows.UTF16PtrFromString(fmt.Sprintf("Local\\qm-stage-event-%d-%d", os.Getpid(), time.Now().UnixNano()))
	if ev, err := windows.CreateEvent(nil, 0, 0, eventName); err != nil {
		report["event"] = "create: " + err.Error()
	} else {
		if ev2, err := windows.OpenEvent(windows.EVENT_ALL_ACCESS, false, eventName); err != nil {
			report["event"] = "open: " + err.Error()
		} else {
			report["event"] = "ok"
			_ = windows.CloseHandle(ev2)
		}
		_ = windows.CloseHandle(ev)
	}
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+os.Getenv("QM_CHAIN_PORT"), 4*time.Second)
	if err != nil {
		report["loopback"] = "dial: " + err.Error()
	} else {
		_, _ = c.Write([]byte("ping"))
		b := make([]byte, 4)
		_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
		_, err = io.ReadFull(c, b)
		report["loopback"] = fmt.Sprintf("read=%q err=%v", b, err)
		_ = c.Close()
	}
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(report)
	fmt.Print(sb.String())
	return 0
}

func TestChainStageBrokerConfinesAndConnects(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	state := filepath.Join(base, "state")
	runtimeDir := filepath.Join(base, "runtime")
	for _, d := range []string{state, runtimeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "node.key"), []byte("daemon-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "model.gguf"), []byte("model-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(os.Getenv("USERPROFILE"), "chain-user-secret.txt")
	_ = os.WriteFile(userFile, []byte("user-secret"), 0o600)
	cmd := []string{exe, "-skippy", exe, "-skippy-runtime", runtimeDir, "-state-dir", state, "-chain-port-base", "47300"}
	env := append(os.Environ(),
		"QM_WIN_FAKE_DAEMON=1",
		"QM_CHAIN_STATE="+state,
		"QM_CHAIN_EXE="+exe,
	)
	cfg, err := BuildConfig(cmd, env, LaunchOptions{MemoryBytes: 128 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChainSkippy == "" {
		t.Fatalf("BuildConfig did not record ChainSkippy: %+v", cfg)
	}
	cfg.Env = env
	cfg.Stdout = io.Discard
	cfg.Stderr = io.Discard
	h, err := Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(25 * time.Second)
	select {
	case <-h.Done():
	case <-time.After(time.Until(deadline)):
		h.Stop(2 * time.Second)
		t.Fatal("fake daemon did not finish")
	}
	if err := h.Err(); err != nil {
		t.Fatalf("fake daemon: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(state, "result.json"))
	if err != nil {
		t.Fatalf("result: %v", err)
	}
	var res chainTestResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.SpawnErr != "" {
		t.Fatalf("spawn: %s (helper output %q)", res.SpawnErr, res.HelperOutput)
	}
	if res.DaemonSecretErr != "" {
		t.Fatalf("daemon could not read its own state: %s (helper output %q)", res.DaemonSecretErr, res.HelperOutput)
	}
	if res.PlannerSpawnErr != "" {
		t.Fatalf("planner spawn: %s (helper output %q)", res.PlannerSpawnErr, res.HelperOutput)
	}
	if res.PlannerExit == 0 {
		t.Fatalf("planner over its ceiling exited successfully; daemon result=%+v", res)
	}
	for _, want := range []string{`"capabilities":0`, `"model":"ok"`, `"work":"ok"`, `"loopback":"read=\"pong\" err=<nil>"`, `"event":"ok"`, `"secret":"blocked`, `"userfile":"blocked`} {
		if !strings.Contains(res.HelperOutput, want) {
			t.Errorf("helper output missing %s: %s", want, res.HelperOutput)
		}
	}
	if strings.Contains(res.HelperOutput, "unexpectedly readable") {
		t.Errorf("helper read a private file: %s", res.HelperOutput)
	}
}

// A stage token must let the Vulkan loader/driver create its own objects. If
// the governor's normal token cannot create a Vulkan instance there is no
// driver to test, so skip instead of failing CI runners without a GPU.
func TestChainStageTokenAllowsVulkanWhenDriverDoes(t *testing.T) {
	if got := probeVulkan(); got != "result=0" {
		t.Skip("Vulkan unavailable in this session: " + got)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	state := filepath.Join(base, "state")
	work := filepath.Join(base, "work")
	for _, d := range []string{state, work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "node.key"), []byte("daemon-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "model.gguf"), []byte("model-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"QM_WIN_CHAIN_HELPER=1",
		"QM_CHAIN_SECRET=" + filepath.Join(state, "node.key"),
		"QM_CHAIN_MODEL=" + filepath.Join(state, "model.gguf"),
		"QM_CHAIN_WORK=" + filepath.Join(work, "out.txt"),
		"QM_CHAIN_USERFILE=" + filepath.Join(os.Getenv("USERPROFILE"), "chain-user-secret.txt"),
		"QM_CHAIN_PORT=1",
		"QM_CHAIN_VK=1",
	}
	h, err := startChainStage(stagebroker.ChainSpec{
		Executable:    exe,
		Args:          []string{"chain-helper"},
		Dir:           work,
		Env:           env,
		ReadOnlyDirs:  []string{filepath.Dir(exe)},
		ReadOnlyFiles: []string{filepath.Join(state, "model.gguf")},
	})
	if err != nil {
		t.Fatal(err)
	}
	files := h.Files()
	if len(files) != 2 {
		t.Fatalf("helper files = %d, want 2", len(files))
	}
	_ = files[0].Close()
	out, _ := io.ReadAll(files[1])
	<-h.Done()
	_ = files[1].Close()
	var report map[string]any
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatalf("helper output %q: %v", out, err)
	}
	if report["vk"] != "result=0" {
		t.Fatalf("Vulkan in chain stage: %v (output %s)", report["vk"], out)
	}
	if report["event"] != "ok" {
		t.Fatalf("stage-created event in chain stage: %v (output %s)", report["event"], out)
	}
	if report["secret"] == "unexpectedly readable" || report["userfile"] == "unexpectedly readable" {
		t.Fatalf("chain stage read a private file: %s", out)
	}
}
