//go:build windows

package skippy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
)

func TestMain(m *testing.M) {
	switch os.Getenv("QM_SKIPPY_WIN_FAKE_DAEMON") {
	case "1":
		os.Exit(runWindowsFakeChainDaemon())
	case "chain":
		os.Exit(runWindowsChainDaemon())
	}
	os.Exit(m.Run())
}

type windowsWorkerResult struct {
	Tensors int    `json:"tensors"`
	Err     string `json:"err"`
	PID     int    `json:"pid"`
	Started int    `json:"started"`
}

func windowsTestSelection() string {
	if s := os.Getenv("QM_TEST_SKIPPY_SELECTION"); s != "" {
		return s
	}
	return "cpu"
}

func windowsTestOptions() Options {
	o := Options{
		Binary: os.Getenv("QM_TEST_SKIPPY_BIN"), RuntimeDir: os.Getenv("QM_TEST_SKIPPY_RUNTIME"),
		Selection: windowsTestSelection(), Model: filepath.Join(os.Getenv("QM_TEST_STATE"), "model.gguf"),
		ModelID: "qwen3-0.6b",
	}
	if o.Selection == "vulkan" {
		o.GPU, o.GPULayers = true, -1
	}
	return o
}

func runWindowsFakeChainDaemon() int {
	state := os.Getenv("QM_TEST_STATE")
	resultPath := filepath.Join(state, "worker-result.json")
	write := func(r windowsWorkerResult) {
		raw, _ := json.Marshal(r)
		_ = os.WriteFile(resultPath, raw, 0o600)
	}
	res := windowsWorkerResult{}
	opts := windowsTestOptions()
	opts.WorkDir, opts.PortBase = filepath.Join(state, "chain"), 47300
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	names, err := ResidentTensors(ctx, opts, 28, 0, 14)
	if err != nil {
		res.Err = "planner: " + err.Error()
		write(res)
		return 1
	}
	res.Tensors = len(names)
	job := Job{
		Chain: "win-test", Stage: 1, Count: 2, Splits: []uint64{14},
		LayerStart: 14, LayerEnd: 28, Context: 128, MaxTokens: 8, Seed: 1,
		Started: func(pid int) (func(), error) {
			res.PID = pid
			res.Started++
			return func() {}, nil
		},
	}
	worker, err := Start(ctx, opts, job)
	if err != nil {
		res.Err = "start: " + err.Error()
		write(res)
		return 1
	}
	readyCtx, readyCancel := context.WithTimeout(ctx, 60*time.Second)
	defer readyCancel()
	if err := worker.Ready(readyCtx); err != nil {
		res.Err = "ready: " + err.Error()
		write(res)
		return 1
	}
	cancel()
	select {
	case <-worker.Exited():
	case <-time.After(10 * time.Second):
	}
	write(res)
	return 0
}

type windowsChainResult struct {
	Tensors int      `json:"tensors"`
	Reply   []uint64 `json:"reply"`
	Err     string   `json:"err"`
	PIDs    []int    `json:"pids"`
}

func runWindowsChainDaemon() int {
	state := os.Getenv("QM_TEST_STATE")
	resultPath := filepath.Join(state, "chain-result.json")
	write := func(r windowsChainResult) {
		raw, _ := json.Marshal(r)
		_ = os.WriteFile(resultPath, raw, 0o600)
	}
	res := windowsChainResult{}
	progressFile, _ := os.OpenFile(filepath.Join(state, "chain-progress.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	progress := func(format string, args ...any) {
		if progressFile != nil {
			fmt.Fprintf(progressFile, "%s "+format+"\n", append([]any{time.Now().Format("15:04:05.000")}, args...)...)
		}
	}
	defer func() {
		if progressFile != nil {
			_ = progressFile.Close()
		}
	}()
	progress("start")
	opts := windowsTestOptions()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	opts0, opts1 := opts, opts
	opts0.WorkDir, opts0.PortBase = filepath.Join(state, "chain0"), 47300
	opts1.WorkDir, opts1.PortBase = filepath.Join(state, "chain1"), 47310
	names0, err := ResidentTensors(ctx, opts0, 28, 0, 14)
	if err != nil {
		res.Err = "planner 0: " + err.Error()
		write(res)
		return 1
	}
	names1, err := ResidentTensors(ctx, opts1, 28, 14, 28)
	if err != nil {
		res.Err = "planner 1: " + err.Error()
		write(res)
		return 1
	}
	res.Tensors = len(names0) + len(names1)
	progress("planned %d %d", len(names0), len(names1))
	started := func(pid int) {
		res.PIDs = append(res.PIDs, pid)
		progress("stage started pid=%d", pid)
	}
	job0 := Job{
		Chain: "win-chain", Stage: 0, Count: 2, Splits: []uint64{14},
		LayerStart: 0, LayerEnd: 14, Context: 128, MaxTokens: 8, Seed: 1,
		Started: func(pid int) (func(), error) { started(pid); return func() {}, nil },
	}
	job1 := Job{
		Chain: "win-chain", Stage: 1, Count: 2, Splits: []uint64{14},
		LayerStart: 14, LayerEnd: 28, Context: 128, MaxTokens: 8, Seed: 1,
		Started: func(pid int) (func(), error) { started(pid); return func() {}, nil },
	}
	progress("starting stage 1")
	w1, err := Start(ctx, opts1, job1)
	if err != nil {
		res.Err = "start stage 1: " + err.Error()
		write(res)
		return 1
	}
	defer w1.Close()
	progress("waiting stage 1 ready")
	if err := w1.Ready(ctx); err != nil {
		res.Err = "ready stage 1: " + err.Error()
		write(res)
		return 1
	}
	progress("stage 1 ready; starting stage 0")
	w0, err := Start(ctx, opts0, job0)
	if err != nil {
		res.Err = "start stage 0: " + err.Error()
		write(res)
		return 1
	}
	defer w0.Close()
	// In a real chain the relay carries each link through the donors'
	// bridges: stage 0 sends activations over link 0-1 and the last stage
	// returns tokens over link 1-0. Here both donors are this machine, so
	// connect each bridge's send side to the other stage's listener. Each
	// receiving side gets the worker's ReceiveConn wrapper so the sessions on
	// the link are claimed by the chain. Wire both before waiting for Ready:
	// stage 0 preconnects its persistent downstream lane before it opens its
	// API listener.
	var w0Wrap, w1Wrap = func(c net.Conn) net.Conn { return c }, func(c net.Conn) net.Conn { return c }
	if w, ok := w0.(interface{ ReceiveConn(net.Conn) net.Conn }); ok {
		w0Wrap = w.ReceiveConn
	}
	if w, ok := w1.(interface{ ReceiveConn(net.Conn) net.Conn }); ok {
		w1Wrap = w.ReceiveConn
	}
	relay := func(ln net.Listener, addr string, wrap func(net.Conn) net.Conn) {
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				progress("bridge accepted connection")
				go relayStageConn(c, addr, wrap)
			}
		}()
	}
	relay(w0.SendListener("0-1"), w1.ReceiveAddr("0-1"), w1Wrap)
	relay(w1.SendListener("1-0"), w0.ReceiveAddr("1-0"), w0Wrap)
	progress("waiting stage 0 ready")
	if err := w0.Ready(ctx); err != nil {
		res.Err = "ready stage 0: " + err.Error()
		write(res)
		return 1
	}
	progress("stage 0 ready")
	runCtx, runCancel := context.WithTimeout(ctx, 90*time.Second)
	defer runCancel()
	progress("running completion")
	err = w0.Run(runCtx, []uint64{5, 6, 7}, func(ids []uint64) error {
		progress("got %d tokens", len(ids))
		res.Reply = append(res.Reply, ids...)
		return nil
	})
	if err != nil {
		res.Err = "run: " + err.Error()
	}
	progress("run done err=%v reply=%v", err, res.Reply)
	cancel()
	w0.Close()
	w1.Close()
	write(res)
	if res.Err != "" {
		return 1
	}
	return 0
}

func relayStageConn(c net.Conn, addr string, wrap func(net.Conn) net.Conn) {
	d, err := net.DialTimeout("tcp", addr, 15*time.Second)
	if err != nil {
		_ = c.Close()
		return
	}
	if wrap != nil {
		d = wrap(d)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	copyHalf := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}
	go copyHalf(d, c)
	go copyHalf(c, d)
	wg.Wait()
	_ = c.Close()
	_ = d.Close()
}

func TestWindowsChainGeneratesWithRealSkippy(t *testing.T) {
	skippyBin := os.Getenv("QM_TEST_SKIPPY_BIN")
	runtimeDir := os.Getenv("QM_TEST_SKIPPY_RUNTIME")
	model := os.Getenv("QM_TEST_MODEL")
	if skippyBin == "" || runtimeDir == "" || model == "" {
		t.Skip("set QM_TEST_SKIPPY_BIN, QM_TEST_SKIPPY_RUNTIME and QM_TEST_MODEL to run")
	}
	res := runWindowsFakeDaemonTest(t, "chain", skippyBin, runtimeDir, model, "chain-result.json", 140*time.Second)
	var out windowsChainResult
	if err := json.Unmarshal(res, &out); err != nil {
		t.Fatal(err)
	}
	if out.Err != "" {
		t.Fatalf("chain: %s", out.Err)
	}
	if out.Tensors == 0 || len(out.PIDs) != 2 || len(out.Reply) == 0 || len(out.Reply) > 8 {
		t.Fatalf("result = %+v", out)
	}
}

func runWindowsFakeDaemonTest(t *testing.T, mode, skippyBin, runtimeDir, model, resultFile string, wait time.Duration) []byte {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	state := filepath.Join(base, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(model, filepath.Join(state, "model.gguf")); err != nil {
		t.Fatal(err)
	}
	cmd := []string{exe, "-skippy", skippyBin, "-skippy-runtime", runtimeDir, "-state-dir", state, "-chain-port-base", "47300"}
	env := append(os.Environ(),
		"QM_SKIPPY_WIN_FAKE_DAEMON="+mode,
		"QM_TEST_STATE="+state,
		"QM_TEST_SKIPPY_BIN="+skippyBin,
		"QM_TEST_SKIPPY_RUNTIME="+runtimeDir,
	)
	cfg, err := supervisor.BuildConfig(cmd, env, supervisor.LaunchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Env = env
	cfg.Stdout = io.Discard
	cfg.Stderr = io.Discard
	h, err := supervisor.Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.Done():
	case <-time.After(wait):
		h.Stop(2 * time.Second)
		progress, _ := os.ReadFile(filepath.Join(state, "chain-progress.log"))
		t.Fatalf("fake daemon did not finish; progress:\n%s", progress)
	}
	raw, rerr := os.ReadFile(filepath.Join(state, resultFile))
	if err := h.Err(); err != nil {
		progress, _ := os.ReadFile(filepath.Join(state, "chain-progress.log"))
		t.Fatalf("fake daemon: %v result=%s progress:\n%s", err, raw, progress)
	}
	if rerr != nil {
		t.Fatal(rerr)
	}
	return raw
}

func TestWindowsWorkerUsesBrokerForRealSkippy(t *testing.T) {
	skippyBin := os.Getenv("QM_TEST_SKIPPY_BIN")
	runtimeDir := os.Getenv("QM_TEST_SKIPPY_RUNTIME")
	model := os.Getenv("QM_TEST_MODEL")
	if skippyBin == "" || runtimeDir == "" || model == "" {
		t.Skip("set QM_TEST_SKIPPY_BIN, QM_TEST_SKIPPY_RUNTIME and QM_TEST_MODEL to run")
	}
	raw := runWindowsFakeDaemonTest(t, "1", skippyBin, runtimeDir, model, "worker-result.json", 120*time.Second)
	var res windowsWorkerResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Err != "" {
		t.Fatalf("worker: %s", res.Err)
	}
	if res.Tensors == 0 || res.PID <= 0 || res.Started != 1 {
		t.Fatalf("result = %+v", res)
	}
	if _, err := net.ResolveTCPAddr("tcp", fmt.Sprintf("127.0.0.1:%d", 47300)); err != nil {
		t.Fatal(err)
	}
}
