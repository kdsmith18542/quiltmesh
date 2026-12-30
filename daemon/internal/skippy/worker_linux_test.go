//go:build linux

package skippy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
)

// TestMain lets the test binary stand in for skippy.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--runtime-bundle" {
		os.Exit(fakeSkippy(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func flagValue(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func fakeSkippy(args []string) int {
	if os.Getenv("SKIPPY_ANALYTICS") != "" || os.Getenv("DO_NOT_TRACK") != "1" {
		fmt.Fprintln(os.Stderr, "usage reporting not disabled")
		return 1
	}
	if slices.Contains(args, "--help") {
		fmt.Println("  --prefix-cache <MODE>")
		if strings.HasSuffix(flagValue(args, "--runtime-selection"), "-keeps") {
			fmt.Println("  --prefix-cache-idle-secs <SECS>")
		}
		return 0
	}
	if slices.Contains(args, "plan-split") {
		out := flagValue(args, "--output-dir")
		os.Mkdir(out, 0o700)
		// The fake model has 8 layers, or 20 under the name layers20.gguf.
		layers := 8
		if filepath.Base(flagValue(args, "--model-path")) == "layers20.gguf" {
			layers = 20
		}
		bounds := []int{0}
		for i, a := range args {
			if a == "--split-at" {
				n, _ := strconv.Atoi(args[i+1])
				bounds = append(bounds, n)
			}
		}
		bounds = append(bounds, layers)
		for i := range len(bounds) - 1 {
			var names []string
			// A model named nameless.gguf gets a plan without tensor names.
			if filepath.Base(flagValue(args, "--model-path")) != "nameless.gguf" {
				for l := bounds[i]; l < bounds[i+1]; l++ {
					names = append(names, fmt.Sprintf("blk.%d.w", l))
				}
			}
			list, _ := json.Marshal(names)
			os.WriteFile(filepath.Join(out, fmt.Sprintf("stage-%d.json", i)), fmt.Appendf(nil,
				`{"topology_id":"c","model_id":%q,"stage_id":"stage-%d","stage_index":%d,"layer_start":%d,"layer_end":%d,"resident_tensor_names":%s,"load_mode":"runtime-slice","bind_addr":"x"}`,
				filepath.Base(flagValue(args, "--model-path")), i, i, bounds[i], bounds[i+1], list), 0o600)
		}
		return 0
	}
	raw, err := os.ReadFile(flagValue(args, "--config"))
	if err != nil {
		return 1
	}
	// A model named fails-N.gguf does not load the first N times. It prints the
	// driver's error, or another one under the names fails-N-other.gguf and
	// fails-N-nocard.gguf.
	if name, ok := strings.CutPrefix(string(regexp.MustCompile(`fails-\d+(-other|-nocard)?`).Find(raw)), "fails-"); ok {
		n, other := strings.CutSuffix(name, "-other")
		n, noCard := strings.CutSuffix(n, "-nocard")
		tried, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), "tried"))
		os.WriteFile(filepath.Join(os.Getenv("HOME"), "tried"), append(tried, 'x'), 0o600)
		if times, _ := strconv.Atoi(n); len(tried) < times {
			if other {
				fmt.Fprintln(os.Stderr, "error: not a model")
			} else if noCard {
				fmt.Fprintln(os.Stderr, `{"type":"error","message":"no usable GPU for the vulkan runtime: its driver did not start or offers no device"}`)
			} else {
				fmt.Fprintln(os.Stderr, "ggml_vulkan: Found 1 Vulkan devices:")
				fmt.Fprintln(os.Stderr, "  what():  vk::PhysicalDevice::createDevice: ErrorInitializationFailed")
			}
			return 134
		}
	}
	var cfg struct {
		Bind   string `json:"bind_addr"`
		Stages []struct {
			Endpoint string `json:"endpoint"`
		} `json:"stages"`
	}
	json.Unmarshal(raw, &cfg)
	topology, _ := os.ReadFile(flagValue(args, "--topology"))
	json.Unmarshal(topology, &cfg)
	// Models named alone-*.gguf load, but their next stage never answers. The
	// second one is gone before anybody saw its port.
	if alone := regexp.MustCompile(`alone-(port|dial)`).Find(raw); alone != nil {
		if string(alone) == "alone-port" {
			if _, err := net.Listen("tcp", cfg.Bind); err != nil {
				return 1
			}
		} else if _, err := net.Dial("tcp", cfg.Stages[1].Endpoint); err != nil {
			return 1
		}
		time.Sleep(500 * time.Millisecond)
		fmt.Fprintln(os.Stderr, "error: next stage did not answer")
		return 1
	}
	stage, err := net.Listen("tcp", cfg.Bind)
	if err != nil {
		return 1
	}
	go func() {
		for {
			c, err := stage.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if slices.Contains(args, "--worker-only") {
		select {} // only the first stage has an API
	}
	http.ListenAndServe(flagValue(args, "--bind-addr"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Prompt    []uint64 `json:"prompt"`
			MaxTokens int      `json:"max_tokens"`
			Stream    bool     `json:"stream"`
			IDs       bool     `json:"return_token_ids"`
		}
		if json.Unmarshal(body, &req) != nil || !req.Stream || !req.IDs || req.MaxTokens != 16 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if slices.Contains(req.Prompt, 14) {
			fmt.Fprintln(os.Stderr, "prompt: my secret")
			fmt.Fprintln(os.Stderr, "/src/llama-graph.cpp:42: GGML_ASSERT(buffer) failed")
			fmt.Fprint(os.Stderr, strings.Repeat("frame\n", maxErrorOutput))
			os.Exit(3)
		}
		// Echo the prompt back, one token per event.
		for _, id := range req.Prompt {
			fmt.Fprintf(w, "data: {\"choices\":[{\"token_ids\":[%d]}]}\n\n", id)
		}
		if !slices.Contains(req.Prompt, 13) {
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	return 0
}

// freeBase finds three consecutive free loopback ports.
func freeBase(t *testing.T) uint16 {
	t.Helper()
	for base := 41000; base < 60000; base += 3 {
		var held []net.Listener
		for i := range 3 {
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", base+i))
			if err != nil {
				break
			}
			held = append(held, ln)
		}
		for _, ln := range held {
			ln.Close()
		}
		if len(held) == 3 {
			return uint16(base)
		}
	}
	t.Fatal("no free ports")
	return 0
}

func testOptions(t *testing.T, seen *[]supervisor.Config) Options {
	t.Helper()
	return Options{
		Binary: os.Args[0], RuntimeDir: t.TempDir(), Selection: "cpu", Model: "/models/m.gguf",
		ModelID: "m", Threads: 2, WorkDir: t.TempDir(), PortBase: freeBase(t),
		confine: func(cfg supervisor.Config) ([]string, error) {
			*seen = append(*seen, cfg)
			return cfg.Command, nil
		},
	}
}

func TestPrepareAllowsSkippyReadinessProbePorts(t *testing.T) {
	for _, stage := range []int{0, 1} {
		var seen []supervisor.Config
		opts := testOptions(t, &seen)
		w := &worker{opts: opts, job: testJob(stage), dir: t.TempDir()}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if _, err := w.prepare(ctx); err != nil {
			cancel()
			t.Fatalf("stage %d: %v", stage, err)
		}
		cancel()
		if len(seen) != 2 || len(seen[0].ConnectPorts) != 0 {
			t.Fatalf("stage %d: confined commands = %+v", stage, seen)
		}
		serve := seen[1]
		want := []uint16{opts.PortBase + stagePort, opts.PortBase + bridgePort}
		if stage == 0 {
			want = append(want, opts.PortBase+apiPort)
		}
		for _, p := range want {
			if !slices.Contains(serve.ConnectPorts, p) {
				t.Errorf("stage %d: connect ports %v miss port %d", stage, serve.ConnectPorts, p)
			}
		}
	}
}

func TestStagesKeepNoPromptBetweenReplies(t *testing.T) {
	for stage := range 2 {
		var seen []supervisor.Config
		w := &worker{opts: testOptions(t, &seen), job: testJob(stage), dir: t.TempDir()}
		if _, err := w.prepare(t.Context()); err != nil {
			t.Fatal(err)
		}
		serve := seen[len(seen)-1].Command
		i := slices.Index(serve, "--prefix-cache")
		if i < 0 || i+1 >= len(serve) || serve[i+1] != "off" {
			t.Errorf("stage %d keeps a prompt cache: %v", stage, serve)
		}
		i = slices.Index(serve, "--kv-cache-disk")
		if i < 0 || i+1 >= len(serve) || serve[i+1] != "off" {
			t.Errorf("stage %d may keep a prompt cache on disk: %v", stage, serve)
		}
		i = slices.Index(serve, "--activation-codec")
		if i < 0 || i+1 >= len(serve) || serve[i+1] != activationCodec {
			t.Errorf("stage %d sends activations in another format: %v", stage, serve)
		}
	}
}

func TestStagesWaitForASlowDonorToLoad(t *testing.T) {
	for stage := range 2 {
		var seen []supervisor.Config
		w := &worker{opts: testOptions(t, &seen), job: testJob(stage), dir: t.TempDir()}
		if _, err := w.prepare(t.Context()); err != nil {
			t.Fatal(err)
		}
		serve := seen[len(seen)-1].Command
		for _, flag := range []string{"--downstream-connect-timeout-secs", "--startup-timeout-secs"} {
			if i := slices.Index(serve, flag); i < 0 || i+1 >= len(serve) || serve[i+1] != "180" {
				t.Errorf("stage %d: %s is not the donor's setup limit: %v", stage, flag, serve)
			}
		}
	}
}

// Only the first stage guesses, and only when the window allows it. Where it
// does, every pass is as wide as the window.
func TestFirstStageGuessesWithinTheWindow(t *testing.T) {
	for _, c := range []struct {
		stage, window int
		want          string
	}{{0, 3, "3"}, {0, 1, ""}, {1, 3, ""}} {
		var seen []supervisor.Config
		w := &worker{opts: testOptions(t, &seen), job: testJob(c.stage), dir: t.TempDir(), window: c.window}
		if _, err := w.prepare(t.Context()); err != nil {
			t.Fatal(err)
		}
		serve, got := seen[len(seen)-1].Command, ""
		if i := slices.Index(serve, "--verify-max-tokens"); i >= 0 {
			got = serve[i+1]
		}
		if got != c.want || slices.Contains(serve, "ngram") != (c.want != "") || slices.Contains(serve, "--verify-fill") != (c.want != "") {
			t.Errorf("stage %d, window %d: %v", c.stage, c.window, serve)
		}
	}
}

// Only a first stage that guesses may use the small model, or read its file.
func TestOnlyTheFirstStageGuessesWithADraft(t *testing.T) {
	for _, c := range []struct {
		stage, window int
		want          bool
	}{{0, 3, true}, {0, 1, false}, {1, 3, false}} {
		var seen []supervisor.Config
		opts := testOptions(t, &seen)
		opts.Draft, opts.Threads = "/models/draft.gguf", 2
		w := &worker{opts: opts, job: testJob(c.stage), dir: t.TempDir(), window: c.window}
		if _, err := w.prepare(t.Context()); err != nil {
			t.Fatal(err)
		}
		serve := seen[len(seen)-1]
		if got := slices.Contains(serve.ExtraROFiles, opts.Draft); got != c.want {
			t.Errorf("stage %d, window %d: may read the draft = %v", c.stage, c.window, got)
		}
		if !c.want {
			if slices.Contains(serve.Command, "--draft-model-path") {
				t.Errorf("stage %d, window %d: %v", c.stage, c.window, serve.Command)
			}
			continue
		}
		for flag, want := range map[string]string{"--draft-model-path": opts.Draft, "--speculative-window": "3", "--draft-threads": "2"} {
			if i := slices.Index(serve.Command, flag); i < 0 || serve.Command[i+1] != want {
				t.Errorf("%s is not %s: %v", flag, want, serve.Command)
			}
		}
		for _, flag := range []string{"--verify-fill", "--adaptive-speculative-window=false"} {
			if !slices.Contains(serve.Command, flag) {
				t.Errorf("no %s: %v", flag, serve.Command)
			}
		}
	}
}

func TestWarmPoolReusesLoadedWorker(t *testing.T) {
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	pool := NewWarmPool(0)
	defer pool.Close()
	job := Job{Chain: "run-1", Stage: 0, Count: 2, Splits: []uint64{4}, LayerEnd: 4, Context: 512, MaxTokens: 16}
	started := 0
	job.Started = func(int) (func(), error) { started++; return func() {}, nil }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var resumed []int
	resume := func(pid int) error { resumed = append(resumed, pid); return nil }
	h1, err := pool.Acquire(opts, job, resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := h1.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	times := func(h any) (load, planning time.Duration, fresh bool) {
		return h.(interface {
			LoadTimes() (time.Duration, time.Duration, bool)
		}).LoadTimes()
	}
	if load, planning, fresh := times(h1); !fresh || planning <= 0 || load < planning {
		t.Fatalf("first load: %v, planning %v, fresh %v", load, planning, fresh)
	}
	if got := h1.SendListener("0-1").Addr().String(); got != fmt.Sprintf("127.0.0.1:%d", opts.PortBase+1) {
		t.Fatalf("send listener %s", got)
	}
	if err := h1.Run(ctx, []uint64{5, 6}, func([]uint64) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || started != 1 {
		t.Fatalf("commands=%d started=%d", len(seen), started)
	}
	h1.Close()

	h2, err := pool.Acquire(opts, job, resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := h2.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, fresh := times(h2); fresh {
		t.Fatal("a stage that was loaded already counts as loaded for this chain")
	}
	// A connection waits for the chain that its session belongs to.
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", opts.PortBase+1))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := h2.(*chat).w.lanes.claim(h2.(*chat).sink, 77); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(laneMessage(kindStop, 77, 0)); err != nil {
		t.Fatal(err)
	}
	ln := h2.SendListener("0-1")
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	select {
	case c := <-accepted:
		if c == nil {
			t.Fatal("bridge listener closed instead of handing over the connection")
		}
		c.Close()
	case <-time.After(3 * time.Second):
		t.Fatal("bridge connection was not delivered")
	}
	var out []uint64
	if err := h2.Run(ctx, []uint64{7, 8}, func(ids []uint64) error { out = append(out, ids...); return nil }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out, []uint64{7, 8}) {
		t.Fatalf("tokens %v", out)
	}
	h2.Close()

	if len(seen) != 2 || started != 1 {
		t.Fatalf("warm reuse reloaded: commands=%d started=%d", len(seen), started)
	}
	if len(resumed) != 2 || resumed[0] <= 0 || resumed[0] != resumed[1] {
		t.Fatalf("resumed pids %v", resumed)
	}

	// A changed stage geometry reloads the worker.
	other := job
	other.Context = 1024
	h3, err := pool.Acquire(opts, other, resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := h3.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	h3.Close()
	if len(seen) != 4 || started != 2 {
		t.Fatalf("changed stage did not reload: commands=%d started=%d", len(seen), started)
	}
	pool.Close()
	if left, _ := os.ReadDir(opts.WorkDir); len(left) != 0 {
		t.Fatalf("work files left behind: %v", left)
	}
}

func TestWarmPoolDiscardsIdleWorker(t *testing.T) {
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	pool := NewWarmPool(40 * time.Millisecond)
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	job := Job{Chain: "run-1", Stage: 0, Count: 2, Splits: []uint64{4}, LayerEnd: 4, Context: 512, MaxTokens: 16}
	h, err := pool.Acquire(opts, job, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	h.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		left, _ := os.ReadDir(opts.WorkDir)
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle worker not discarded: %v", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
	h2, err := pool.Acquire(opts, job, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := h2.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	h2.Close()
	if len(seen) != 4 {
		t.Fatalf("expected a fresh worker after idle discard, commands=%d", len(seen))
	}
}

func TestWorkerPlansServesAndGenerates(t *testing.T) {
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	job := Job{Chain: "chain-1", Stage: 0, Count: 2, Splits: []uint64{4}, LayerEnd: 4, Context: 512, MaxTokens: 16}
	pids, stopped := 0, 0
	job.Started = func(int) (func(), error) { pids++; return func() { stopped++ }, nil }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	w, err := Start(ctx, opts, job)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if got := w.SendListener("0-1").Addr().String(); got != fmt.Sprintf("127.0.0.1:%d", opts.PortBase+1) {
		t.Fatalf("send listener %s", got)
	}
	var out []uint64
	if err := w.Run(ctx, []uint64{5, 6, 7}, func(ids []uint64) error { out = append(out, ids...); return nil }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out, []uint64{5, 6, 7}) {
		t.Fatalf("tokens %v", out)
	}
	if err := w.Run(ctx, []uint64{13}, func([]uint64) error { return nil }); err == nil {
		t.Fatal("a cut-off stream passed as a full reply")
	}
	w.Close()
	if pids != 1 || stopped != 1 {
		t.Fatalf("tracked %d, released %d", pids, stopped)
	}
	if left, _ := os.ReadDir(opts.WorkDir); len(left) != 0 {
		t.Fatalf("work files left behind: %v", left)
	}
	if len(seen) != 2 {
		t.Fatalf("%d confined commands", len(seen))
	}
	for _, cfg := range seen {
		if !cfg.StreamSocketsOnly || !strings.HasPrefix(cfg.DaemonStateDir, opts.WorkDir) ||
			!slices.Contains(cfg.ExtraROFiles, opts.Model) {
			t.Fatalf("loose confinement: %+v", cfg)
		}
	}
	plan := strings.Join(seen[0].Command, " ")
	for _, want := range []string{"plan-split", "--split-at 4", "--run-id chain-1", "--ctx-size 512"} {
		if !strings.Contains(plan, want) {
			t.Errorf("planner command lacks %q: %s", want, plan)
		}
	}
	if seen[0].BindPort != 0 || len(seen[0].ConnectPorts) != 0 {
		t.Errorf("the planner got ports: %+v", seen[0])
	}
}

// The donor's log says where a stage crashed and nothing else it printed.
func TestCrashAfterLoadingIsLoggedWithoutTheRestOfTheOutput(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := func(prompt uint64) {
		var seen []supervisor.Config
		w, err := Start(ctx, testOptions(t, &seen), Job{Chain: "chain-1", Stage: 0, Count: 2, Splits: []uint64{4}, LayerEnd: 4, Context: 512, MaxTokens: 16})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		err = w.Run(ctx, []uint64{prompt}, func([]uint64) error { return nil })
		if prompt == 14 {
			if err == nil {
				t.Error("a crash passed as a reply")
			}
			<-w.(*chat).w.done
		}
		w.Close() // waits for the process
	}
	run(5)
	if logged.Len() != 0 {
		t.Errorf("closing a stage was logged as a crash: %s", &logged)
	}
	run(14)
	if got := logged.String(); !strings.Contains(got, "stage 0 stopped after loading: exit status 3 GGML_ASSERT(buffer) failed") ||
		strings.Contains(got, "secret") || strings.Contains(got, "frame") {
		t.Errorf("logged %q", got)
	}
}

func TestPlannerGetsTheSignedDigestWhenKnown(t *testing.T) {
	digest := strings.Repeat("5a", 32)
	args := planArgs(Options{ModelSHA256: digest}, testJob(0), "out")
	if got := flagValue(args, "--source-sha256"); got != digest {
		t.Errorf("planner got digest %q: %v", got, args)
	}
	if args := planArgs(Options{}, testJob(0), "out"); slices.Contains(args, "--source-sha256") {
		t.Errorf("planner got an empty digest: %v", args)
	}
}

func TestWorkerRefusesABusyPort(t *testing.T) {
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", opts.PortBase))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if w, err := Start(context.Background(), opts, testJob(0)); err == nil {
		w.Close()
		t.Fatal("started beside a stranger on the stage port")
	}
}

func TestReadyReportsAPlanThatDoesNotMatch(t *testing.T) {
	var seen []supervisor.Config
	job := Job{Chain: "c", Stage: 0, Count: 2, Splits: []uint64{4}, LayerEnd: 5, Context: 512, MaxTokens: 16}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w, err := Start(ctx, testOptions(t, &seen), job)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.Ready(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestResidentTensorsPlansTheRangeAsOneStage(t *testing.T) {
	for _, tc := range []struct {
		start, end uint64
		splits     []string
	}{
		{0, 8, []string{"8"}},
		{8, 12, []string{"8", "12"}},
		{12, 20, []string{"12"}},
	} {
		var seen []supervisor.Config
		opts := testOptions(t, &seen)
		opts.Model, opts.PortBase = "/models/layers20.gguf", 0
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		got, err := ResidentTensors(ctx, opts, 20, tc.start, tc.end)
		if err != nil {
			t.Fatalf("%d-%d: %v", tc.start, tc.end, err)
		}
		var want []string
		for l := tc.start; l < tc.end; l++ {
			want = append(want, fmt.Sprintf("blk.%d.w", l))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%d-%d: tensors %v", tc.start, tc.end, got)
		}
		if len(seen) != 1 {
			t.Fatalf("%d-%d: %d confined commands", tc.start, tc.end, len(seen))
		}
		cfg := seen[0]
		var splits []string
		for i, a := range cfg.Command {
			if a == "--split-at" {
				splits = append(splits, cfg.Command[i+1])
			}
		}
		if !slices.Equal(splits, tc.splits) {
			t.Errorf("%d-%d: splits %v", tc.start, tc.end, splits)
		}
		if cfg.BindPort != 0 || len(cfg.ExtraBindPorts) != 0 || len(cfg.ConnectPorts) != 0 {
			t.Errorf("the planner got ports: %+v", cfg)
		}
		if !cfg.StreamSocketsOnly || !strings.HasPrefix(cfg.DaemonStateDir, opts.WorkDir) ||
			!slices.Contains(cfg.ExtraROFiles, opts.Model) {
			t.Errorf("loose confinement: %+v", cfg)
		}
		if left, _ := os.ReadDir(opts.WorkDir); len(left) != 0 {
			t.Errorf("work files left behind: %v", left)
		}
	}
}

func TestResidentTensorsRefusesTheWholeModel(t *testing.T) {
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	opts.Model = "/models/layers20.gguf"
	for _, r := range [][2]uint64{{0, 20}, {8, 8}, {12, 8}, {12, 21}} {
		if _, err := ResidentTensors(context.Background(), opts, 20, r[0], r[1]); err == nil {
			t.Errorf("range %d-%d accepted", r[0], r[1])
		}
	}
	if len(seen) != 0 {
		t.Fatalf("the planner ran %d times", len(seen))
	}
}

func TestResidentTensorsRefusesAPlanItCannotUse(t *testing.T) {
	for name, tc := range map[string]struct {
		model  string
		layers uint64
	}{
		"another layer range": {"/models/layers20.gguf", 24},
		"no tensor names":     {"/models/nameless.gguf", 8},
	} {
		var seen []supervisor.Config
		opts := testOptions(t, &seen)
		opts.Model = tc.model
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if got, err := ResidentTensors(ctx, opts, tc.layers, 4, tc.layers); err == nil {
			t.Errorf("%s: tensors %v", name, got)
		}
		if left, _ := os.ReadDir(opts.WorkDir); len(left) != 0 {
			t.Errorf("%s: work files left behind: %v", name, left)
		}
	}
}

// Skippy's default is shorter than a long prompt can take.
func TestStageReplyTimeoutLastsAsLongAsALease(t *testing.T) {
	var seen []supervisor.Config
	w := &worker{opts: testOptions(t, &seen), dir: t.TempDir()}
	cfg := stageConfigFor(w, &preparedStage{args: []string{"serve"}})
	if !slices.Contains(cfg.Env, "SKIPPY_STAGE_REPLY_TIMEOUT_SECS=600") {
		t.Errorf("environment: %q", cfg.Env)
	}
	want := "GGML_VK_PIPELINE_CACHE_DIR=" + stagePipelineCacheDir(w.dir)
	if !slices.Contains(cfg.Env, want) {
		t.Errorf("environment has no %q: %q", want, cfg.Env)
	}
}

// Unless Vulkan is declared, Skippy runs vulkaninfo, whatever the runtime.
func TestVulkanIsDeclaredToSkippy(t *testing.T) {
	for _, selection := range []string{"vulkan", "cuda", "cpu"} {
		var seen []supervisor.Config
		opts := testOptions(t, &seen)
		opts.Selection = selection
		w := &worker{opts: opts, dir: t.TempDir()}
		cfg := stageConfigFor(w, &preparedStage{args: []string{"serve"}})
		if !slices.Contains(cfg.Env, "SKIPPY_VULKAN_AVAILABLE=1") {
			t.Errorf("%s: Vulkan is not declared: %v", selection, cfg.Env)
		}
	}
}

func TestStageLoadsAgainAfterTheGraphicsDriverFails(t *testing.T) {
	for _, tc := range []struct {
		name      string
		model     string
		gpu       bool
		starts    int
		gpuFailed bool
		loads     bool
	}{
		{"once", "fails-1", true, 2, false, true},
		{"twice", "fails-2", true, 2, true, false},
		{"no card", "fails-2-nocard", true, 2, true, false},
		{"another error", "fails-1-other", true, 1, false, false},
		{"on the processor", "fails-1", false, 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []supervisor.Config
			opts := testOptions(t, &seen)
			opts.GPU, opts.Model = tc.gpu, "/models/"+tc.model+".gguf"
			var starts, released int
			var reports []error
			job := Job{Chain: "chain-1", Stage: 1, Count: 2, Splits: []uint64{4}, LayerStart: 4, LayerEnd: 8, Context: 512, MaxTokens: 16,
				Started: func(int) (func(), error) { starts++; return func() { released++ }, nil },
				Loaded:  func(err error) { reports = append(reports, err) }}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			w, err := Start(ctx, opts, job)
			if err != nil {
				t.Fatal(err)
			}
			err = w.Ready(ctx)
			if (err == nil) != tc.loads {
				t.Errorf("loaded: %v", err)
			}
			if !tc.loads && w.(*chat).w.alive() {
				t.Error("a stage that did not load counts as running")
			}
			w.Close()
			if starts != tc.starts || released != starts {
				t.Errorf("%d starts, %d released", starts, released)
			}
			if len(reports) != 1 || (reports[0] == nil) != tc.loads || errors.Is(reports[0], ErrGPU) != tc.gpuFailed {
				t.Errorf("reported %v", reports)
			}
		})
	}
}

func TestANextDonorThatNeverAnswersIsNotAFailedLoad(t *testing.T) {
	for model, own := range map[string]bool{"alone-port": false, "alone-dial": false, "fails-9-other": true} {
		t.Run(model, func(t *testing.T) {
			var seen []supervisor.Config
			opts := testOptions(t, &seen)
			opts.Model = "/models/" + model + ".gguf"
			reports := make(chan error, 4)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			w, err := Start(ctx, opts, Job{Chain: "chain-1", Count: 2, Splits: []uint64{4}, LayerEnd: 4, Context: 512, MaxTokens: 16,
				Loaded: func(err error) { reports <- err }})
			if err != nil {
				t.Fatal(err)
			}
			if w.Ready(ctx) == nil {
				t.Error("the stage counts as ready")
			}
			w.Close()
			if len(reports) != 1 {
				t.Fatalf("%d reports", len(reports))
			}
			if err := <-reports; (err != nil) != own {
				t.Errorf("reported %v", err)
			}
		})
	}
}

func TestClosingDuringTheSecondLoadIsNotAFailedLoad(t *testing.T) {
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	opts.GPU, opts.Model = true, "/models/fails-9.gguf"
	released, told := make(chan struct{}, 2), false
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	w, err := Start(ctx, opts, Job{Chain: "chain-1", Stage: 1, Count: 2, Splits: []uint64{4}, LayerStart: 4, LayerEnd: 8, Context: 512, MaxTokens: 16,
		Started: func(int) (func(), error) { return func() { released <- struct{}{} }, nil },
		Loaded:  func(error) { told = true }})
	if err != nil {
		t.Fatal(err)
	}
	<-released
	w.Close()
	if told || w.Ready(ctx) == nil {
		t.Fatalf("reported %v, ready %v", told, w.Ready(ctx))
	}
}

func TestCanKeepAsksSkippy(t *testing.T) {
	for selection, want := range map[string]bool{"cpu": false, "cpu-keeps": true} {
		var seen []supervisor.Config
		opts := testOptions(t, &seen)
		opts.Selection = selection
		if got, err := CanKeep(context.Background(), opts); err != nil || got != want {
			t.Errorf("%s: %v, %v", selection, got, err)
		}
		if left, _ := os.ReadDir(opts.WorkDir); len(seen) != 1 || len(left) != 0 {
			t.Errorf("%s: %d confined commands, left %v", selection, len(seen), left)
		}
	}
	// Vulkan keeps nothing, whatever its Skippy offers, and is not asked.
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	opts.Selection = "vulkan"
	if got, err := CanKeep(context.Background(), opts); err != nil || got || len(seen) != 0 {
		t.Errorf("vulkan: %v, %v after %d commands", got, err, len(seen))
	}
}

func TestAKeptStageHasALimitAndItsOwnProcess(t *testing.T) {
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	pool := NewWarmPool(0)
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	job := Job{Chain: "run-1", Stage: 0, Count: 2, Splits: []uint64{4}, LayerEnd: 4, Context: 512, MaxTokens: 16}
	kept := job
	kept.Keep, kept.ChatKey = true, []byte("0123456789abcdef0123456789abcdef")
	for i, c := range []struct {
		job      Job
		commands int // planned and served so far
		cache    string
		idle     string
	}{{kept, 2, "on", "300"}, {kept, 2, "on", "300"}, {job, 4, "off", ""}} {
		h, err := pool.Acquire(opts, c.job, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		if pool.worker.job.ChatKey != nil {
			t.Errorf("chain %d: the loaded stage holds the chat's key", i)
		}
		h.Close()
		serve := seen[len(seen)-1].Command
		if len(seen) != c.commands || flagValue(serve, "--prefix-cache") != c.cache || flagValue(serve, keepFlag) != c.idle ||
			flagValue(serve, "--kv-cache-disk") != "off" {
			t.Errorf("chain %d: %d commands, last %v", i, len(seen), serve)
		}
	}
}

func TestGraphicsPromptSliceStaysSmall(t *testing.T) {
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	opts.GPU, opts.GPULayers, opts.Selection = true, -1, "vulkan"
	job := Job{Chain: "run-1", Stage: 0, Count: 2, Splits: []uint64{4}, LayerEnd: 4, Context: 512, MaxTokens: 16, Places: 2}
	w := &worker{opts: opts, job: job, dir: t.TempDir()}
	if _, err := w.prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	serve := strings.Join(seen[len(seen)-1].Command, " ")
	if !strings.Contains(serve, "--prefill-chunk-size 16") {
		t.Fatalf("graphics stage prefill slice: %q", serve)
	}
}

func TestWarmPoolServesSeveralChains(t *testing.T) {
	var seen []supervisor.Config
	opts := testOptions(t, &seen)
	pool := NewWarmPool(0)
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	job := Job{Chain: "run-1", Stage: 0, Count: 2, Splits: []uint64{4}, LayerEnd: 4, Context: 512, MaxTokens: 16, Places: 2}
	acquire := func() *chat {
		t.Helper()
		h, err := pool.Acquire(opts, job, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		return h.(*chat)
	}
	a, b := acquire(), acquire()
	if a.w != b.w || a.pace == b.pace {
		t.Fatal("two chains need one stage and a pacer each")
	}
	serve := strings.Join(seen[1].Command, " ")
	if plan := strings.Join(seen[0].Command, " "); !strings.Contains(plan, "--lanes 2") ||
		!strings.Contains(serve, "--continuous-batching=false") || !strings.Contains(serve, "--prefill-chunk-size 32") {
		t.Fatalf("plan %q, serve %q", plan, serve)
	}
	if _, err := pool.Acquire(opts, job, nil); !errors.Is(err, ErrFull) {
		t.Fatalf("a third chain: %v", err)
	}
	b.Close()
	b.Close() // gives back one place only
	other := job
	other.Context = 1024
	if _, err := pool.Acquire(opts, other, nil); !errors.Is(err, ErrFull) {
		t.Fatalf("another stage while one is in use: %v", err)
	}
	b = acquire()

	// After a failure the others go on, and the stage is gone with the last.
	pool.Retire()
	b.Close()
	if _, err := pool.Acquire(opts, job, nil); !errors.Is(err, ErrFull) {
		t.Fatalf("a chain joined a retired stage: %v", err)
	}
	if err := a.Run(ctx, []uint64{5, 6}, func([]uint64) error { return nil }); err != nil {
		t.Fatal(err)
	}
	a.Close()
	select {
	case <-a.w.Exited():
	case <-time.After(5 * time.Second):
		t.Fatal("the retired stage still runs")
	}
	if c := acquire(); c.w == a.w {
		t.Fatal("the retired stage was used again")
	}
}
