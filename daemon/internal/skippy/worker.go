package skippy

import (
	"bufio"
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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
)

const (
	planTimeout    = 2 * time.Minute
	askTimeout     = 20 * time.Second
	maxErrorOutput = 2 << 10
	// gpuRetryWait gives the driver a moment after a failed load.
	gpuRetryWait = time.Second
)

type worker struct {
	pace   chain.Pacer
	window int // tokens one pass may check
	floor  int // least size of a message to the next stage
	opts   Options
	job    Job
	dir    string
	bridge net.Listener
	api    *http.Client

	// The bridge listener stays open for the life of the worker; each chain
	// gets a sink that ServeSend accepts from. Connections that arrive between
	// chains wait in bridgePending for the next sink.
	bridgeMu      sync.Mutex
	bridgeSink    *bridgeSink
	bridgePending []net.Conn
	bridgeClosed  bool

	cancel context.CancelFunc
	pid    atomic.Int64
	// How long the planner took, and planner and load together. Both are set
	// before loaded is closed.
	planned, loadedIn time.Duration
	// inMemory is set once the stage has loaded its model. Skippy opens its port
	// and then connects to the next stage only after that, so what goes wrong
	// later may be the next donor's doing.
	inMemory atomic.Bool
	// loaded is closed once the stage is listening or has failed to, and exited
	// when it has gone for good. If it failed, err is set and exited is closed
	// before that.
	loaded chan struct{}
	err    error
	exited chan struct{}
	done   chan struct{} // the launch goroutine has finished
	once   sync.Once
}

type bridgeSink struct {
	w        *worker
	ch       chan net.Conn
	done     chan struct{}
	addr     net.Addr
	once     sync.Once
	doneOnce sync.Once
}

func (s *bridgeSink) Accept() (net.Conn, error) {
	select {
	case c := <-s.ch:
		return c, nil
	case <-s.done:
		return nil, net.ErrClosed
	}
}

func (s *bridgeSink) Close() error {
	s.once.Do(func() {
		s.w.bridgeMu.Lock()
		s.w.closeBridgeSinkLocked(s)
		s.w.bridgeMu.Unlock()
	})
	return nil
}

func (s *bridgeSink) Addr() net.Addr { return s.addr }

// closeBridgeSinkLocked closes one sink; w.bridgeMu must be held.
func (w *worker) closeBridgeSinkLocked(s *bridgeSink) {
	if w.bridgeSink == s {
		w.bridgeSink = nil
	}
	s.doneOnce.Do(func() { close(s.done) })
	for {
		select {
		case c := <-s.ch:
			c.Close()
		default:
			return
		}
	}
}

func (w *worker) acceptBridge() {
	for {
		conn, err := w.bridge.Accept()
		if err != nil {
			w.bridgeMu.Lock()
			w.bridgeClosed = true
			if s := w.bridgeSink; s != nil {
				w.closeBridgeSinkLocked(s)
			}
			for _, c := range w.bridgePending {
				c.Close()
			}
			w.bridgePending = nil
			w.bridgeMu.Unlock()
			return
		}
		w.modelLoaded()
		w.bridgeMu.Lock()
		if s := w.bridgeSink; s != nil {
			select {
			case <-s.done:
				conn.Close()
			default:
				select {
				case s.ch <- conn:
				default:
					conn.Close()
				}
			}
		} else if !w.bridgeClosed && len(w.bridgePending) < 8 {
			w.bridgePending = append(w.bridgePending, conn)
		} else {
			conn.Close()
		}
		w.bridgeMu.Unlock()
	}
}

// attachBridge returns a fresh listener view for one chain. A previous view,
// if any, is closed; connections already accepted from the bridge listener are
// handed to the new view.
func (w *worker) attachBridge() *bridgeSink {
	w.bridgeMu.Lock()
	if old := w.bridgeSink; old != nil {
		w.closeBridgeSinkLocked(old)
	}
	s := &bridgeSink{w: w, ch: make(chan net.Conn, 8), done: make(chan struct{}), addr: w.bridge.Addr()}
	if !w.bridgeClosed {
		w.bridgeSink = s
	} else {
		s.doneOnce.Do(func() { close(s.done) })
	}
	pending := w.bridgePending
	w.bridgePending = nil
	w.bridgeMu.Unlock()
	for _, c := range pending {
		w.deliverBridge(s, c)
	}
	return s
}

func (w *worker) deliverBridge(s *bridgeSink, c net.Conn) {
	w.bridgeMu.Lock()
	defer w.bridgeMu.Unlock()
	if w.bridgeSink != s {
		c.Close()
		return
	}
	select {
	case <-s.done:
		c.Close()
	default:
		select {
		case s.ch <- c:
		default:
			c.Close()
		}
	}
}

// Start plans and launches one stage. It returns at once: Ready waits for the
// stage to load.
func Start(ctx context.Context, o Options, j Job) (sharednode.ChainWorker, error) {
	return newWorker(ctx, o, j)
}

func newWorker(ctx context.Context, o Options, j Job) (*worker, error) {
	if o.Binary == "" || o.RuntimeDir == "" || o.Model == "" || o.ModelID == "" || o.WorkDir == "" ||
		o.PortBase == 0 || int(o.PortBase)+Ports > 1<<16 ||
		j.Count < 2 || j.Stage < 0 || j.Stage >= j.Count || len(j.Splits) != j.Count-1 {
		return nil, errors.New("skippy: invalid stage")
	}
	if o.confine == nil {
		o.confine = defaultConfine()
	}
	// Another process on these ports would be handed the activations.
	for _, p := range []int{stagePort, apiPort} {
		ln, err := net.Listen("tcp", loopback(o.PortBase, p))
		if err != nil {
			return nil, fmt.Errorf("skippy: stage port is in use: %w", err)
		}
		ln.Close()
	}
	bridge, err := net.Listen("tcp", loopback(o.PortBase, bridgePort))
	if err != nil {
		return nil, fmt.Errorf("skippy: bridge port is in use: %w", err)
	}
	if err := os.MkdirAll(o.WorkDir, 0o700); err != nil {
		bridge.Close()
		return nil, err
	}
	dir, err := os.MkdirTemp(o.WorkDir, "chain-")
	if err != nil {
		bridge.Close()
		return nil, err
	}
	window, floor := 1, 0
	if width, err := modelWidth(o.Model); err == nil {
		window, floor = passShape(width, !o.NoGuess)
	}
	if j.Stage == j.Count-1 {
		floor = 0 // it sends tokens, not activations
	}
	j.ChatKey = nil // each chain brings its own
	run, cancel := context.WithCancel(ctx)
	w := &worker{opts: o, job: j, dir: dir, window: window, floor: floor, bridge: bridge, cancel: cancel,
		api:    &http.Client{Transport: &http.Transport{Proxy: nil}},
		loaded: make(chan struct{}), exited: make(chan struct{}), done: make(chan struct{})}
	go w.acceptBridge()
	go w.launch(run)
	return w, nil
}

// drafts reports whether this stage guesses with the small model.
func (w *worker) drafts() bool {
	return w.opts.Draft != "" && w.job.Stage == 0 && w.window > 1
}

// stageProc is one running planner or serving process.
type stageProc interface {
	pid() int
	wait() error
}

// preparedStage is the command line for one Skippy planner or serve run. The
// platform launcher adds the sandbox and process attributes.
type preparedStage struct {
	args          []string
	bind, connect []uint16
	platform      any
}

// startStage launches one stage process. output receives its combined stdout
// and stderr from the moment it starts.
func (w *worker) startStage(ctx context.Context, ps *preparedStage, output io.Writer) (stageProc, error) {
	return startStagePlatform(w, ctx, ps, output)
}

func (w *worker) launch(ctx context.Context) {
	defer close(w.done)
	// Pdeathsig follows the thread that started the child.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	began := time.Now()
	ps, err := w.prepare(ctx)
	w.planned = time.Since(began)
	if err == nil {
		var gpuError string
		gpuError, err = w.serve(ctx, ps, began)
		if gpuError != "" {
			log.Printf("skippy: stage %d did not load on the graphics card, trying again: %s", w.job.Stage, gpuError)
			select {
			case <-time.After(gpuRetryWait):
				gpuError, err = w.serve(ctx, ps, began)
			case <-ctx.Done():
				gpuError = ""
			}
		}
		if gpuError != "" {
			log.Printf("skippy: stage %d did not load on the graphics card: %s", w.job.Stage, gpuError)
			err = fmt.Errorf("%w: %w", ErrGPU, err)
		}
	}
	if err != nil && ctx.Err() == nil && (errors.Is(err, ErrGPU) || !w.inMemory.Load()) {
		w.report(err)
	}
	w.err = err
	close(w.exited)
	if err != nil {
		close(w.loaded)
	}
}

// modelLoaded notes that the running stage has its model in memory.
func (w *worker) modelLoaded() {
	if !w.inMemory.Swap(true) {
		w.report(nil)
	}
}

func (w *worker) report(err error) {
	if w.job.Loaded != nil {
		w.job.Loaded(err)
	}
}

// serve runs the stage until it exits and closes w.loaded once it listens. The
// error is that of a stage that did not get so far, and gpuError what the
// graphics driver said if that was why.
func (w *worker) serve(ctx context.Context, ps *preparedStage, began time.Time) (gpuError string, err error) {
	w.inMemory.Store(false)
	stderr, crash, gpu := &tail{max: maxErrorOutput}, &crashLine{re: crashRE}, &crashLine{re: gpuErrorRE}
	proc, err := w.startStage(ctx, ps, io.MultiWriter(stderr, crash, gpu))
	if err != nil {
		return "", err
	}
	pid := proc.pid()
	w.pid.Store(int64(pid))
	if w.job.Started != nil {
		release, err := w.job.Started(pid)
		if err != nil {
			w.cancel()
			_ = proc.wait()
			return "", err
		}
		if release != nil {
			defer release()
		}
	}
	gone, listening := make(chan struct{}), make(chan error, 1)
	go func() {
		err := w.listening(ctx, gone)
		if err == nil {
			w.loadedIn = time.Since(began)
			close(w.loaded)
		}
		listening <- err
	}()
	waitErr := proc.wait()
	close(gone)
	switch err := <-listening; {
	case err == nil:
		if ctx.Err() == nil {
			log.Printf("skippy: stage %d stopped after loading: %v %s", w.job.Stage, waitErr, crash)
		}
		return "", nil
	case ctx.Err() != nil:
		return "", err
	}
	if w.opts.GPU {
		gpuError = gpu.String()
	}
	return gpuError, fmt.Errorf("skippy: stage stopped while loading: %s", stderr)
}

// plan runs the planner for the job and returns each stage's config.
func (w *worker) plan(ctx context.Context) ([][]byte, error) {
	pctx, cancel := context.WithTimeout(ctx, planTimeout)
	defer cancel()
	out := filepath.Join(w.dir, "plan")
	stderr := &tail{max: maxErrorOutput}
	plan, err := w.startStage(pctx, &preparedStage{args: planArgs(w.opts, w.job, out)}, stderr)
	if err != nil {
		return nil, err
	}
	err = plan.wait()
	if err == nil && pctx.Err() != nil {
		err = pctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("skippy: planner: %w: %s", err, stderr)
	}
	configs := make([][]byte, w.job.Count)
	for i := range configs {
		if configs[i], err = os.ReadFile(filepath.Join(out, "stage-"+strconv.Itoa(i)+".json")); err != nil {
			return nil, fmt.Errorf("skippy: planner output: %w: %s", err, stderr)
		}
	}
	return configs, nil
}

// CanKeep reports whether the Skippy in o can keep prompts and forget them again.
// On Vulkan the answer is no: replies that build on kept state can come out
// wrong there, with flash attention on cooperative matrices.
func CanKeep(ctx context.Context, o Options) (bool, error) {
	if o.Selection == "vulkan" {
		return false, nil
	}
	if o.confine == nil {
		o.confine = defaultConfine()
	}
	if err := os.MkdirAll(o.WorkDir, 0o700); err != nil {
		return false, err
	}
	dir, err := os.MkdirTemp(o.WorkDir, "ask-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	// Pdeathsig follows the thread that started the child.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	help := &tail{max: 1 << 20}
	args := []string{"--runtime-bundle", o.RuntimeDir, "--runtime-selection", o.Selection, "serve", "--help"}
	proc, err := (&worker{opts: o, dir: dir}).startStage(ctx, &preparedStage{args: args}, help)
	if err != nil {
		return false, err
	}
	if err := proc.wait(); err != nil {
		return false, err
	}
	return strings.Contains(help.String(), keepFlag), nil
}

// ResidentTensors runs the planner on o.Model, a model of the given number of
// layers, and returns the tensors that layers start to end load. The whole model
// is refused. Only the header of the model has to be there.
func ResidentTensors(ctx context.Context, o Options, layers, start, end uint64) ([]string, error) {
	j, err := rangeJob(layers, start, end)
	if err != nil {
		return nil, err
	}
	if o.Binary == "" || o.RuntimeDir == "" || o.Model == "" || o.ModelID == "" || o.WorkDir == "" {
		return nil, errors.New("skippy: invalid stage")
	}
	if o.confine == nil {
		o.confine = defaultConfine()
	}
	if err := os.MkdirAll(o.WorkDir, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(o.WorkDir, "plan-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	// Pdeathsig follows the thread that started the child.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	configs, err := (&worker{opts: o, job: j, dir: dir}).plan(ctx)
	if err != nil {
		return nil, err
	}
	return residentTensors(configs[j.Stage], j)
}

// prepare runs the planner and returns the serving command.
func (w *worker) prepare(ctx context.Context) (*preparedStage, error) {
	configs, err := w.plan(ctx)
	if err != nil {
		return nil, err
	}
	config, topology, err := localize(configs, w.job, w.opts.PortBase)
	if err != nil {
		return nil, err
	}
	configPath, topologyPath := filepath.Join(w.dir, "stage.json"), filepath.Join(w.dir, "topology.json")
	if err := errors.Join(os.WriteFile(configPath, config, 0o600), os.WriteFile(topologyPath, topology, 0o600)); err != nil {
		return nil, err
	}
	threads := strconv.Itoa(max(1, w.opts.Threads))
	setup := strconv.Itoa(int(sharedflow.ChainSetupTimeout / time.Second))
	args := []string{"--runtime-bundle", w.opts.RuntimeDir, "--runtime-selection", w.opts.Selection,
		"serve", "--config", configPath, "--topology", topologyPath, "--stage-transport", "binary",
		"--threads", threads, "--threads-batch", threads,
		// Never on disk, where Skippy's own default is off too.
		"--kv-cache-disk", "off",
		"--activation-codec", activationCodec,
		// The next donor may load its layers for longer than Skippy's defaults
		// allow, and the first stage's start includes that wait.
		"--downstream-connect-timeout-secs", setup, "--startup-timeout-secs", setup}
	if w.job.Keep {
		// A prompt is found again only under its chat's key, so the speed of a
		// reply says nothing about what others asked. The state stays in the
		// memory the stage has for its context; the budget is for copies of
		// activations, which this does without.
		args = append(args, "--prefix-cache", "on", keepFlag, strconv.Itoa(int(KeepIdle/time.Second)),
			"--prefix-cache-budget", "1MiB")
	} else {
		// Skippy would keep each prompt's state and reply by default.
		args = append(args, "--prefix-cache", "off")
	}
	bind := []uint16{w.opts.PortBase + stagePort}
	if w.job.Stage == 0 {
		args = append(args, "--bind-addr", loopback(w.opts.PortBase, apiPort), "--model-id", w.opts.ModelID)
		if w.window > 1 {
			// Guesses come from the conversation itself, and one is kept only
			// where the model picks the same token.
			n := strconv.Itoa(w.window)
			args = append(args, "--speculative-strategy", "ngram", "--ngram-kind", "suffix",
				"--ngram-min", "3", "--ngram-max", "32", "--ngram-max-tokens", n, "--verify-max-tokens", n,
				// A pass over three tokens takes longer than one, and would
				// show how predictable the text is.
				"--verify-fill")
			if w.drafts() {
				// Always as many guesses, so that the time they take is the same.
				args = append(args, "--draft-model-path", w.opts.Draft, "--speculative-window", n,
					"--adaptive-speculative-window=false", "--draft-threads", threads)
			}
		}
		bind = append(bind, w.opts.PortBase+apiPort)
	} else {
		args = append(args, "--worker-only")
	}
	// Skippy probes its own readiness listener over loopback; the sandbox
	// allows outbound TCP only to listed ports, so include the bind ports
	// alongside the daemon bridge.
	connect := append(append([]uint16(nil), bind...), w.opts.PortBase+bridgePort)
	ps := &preparedStage{args: args, bind: bind, connect: connect}
	if err := prepareStagePlatform(w, ps); err != nil {
		return nil, err
	}
	return ps, nil
}

// listening waits until the stage accepts on its ports.
func (w *worker) listening(ctx context.Context, gone <-chan struct{}) error {
	ports := []int{stagePort}
	if w.job.Stage == 0 {
		ports = append(ports, apiPort)
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for _, p := range ports {
		for {
			conn, err := net.DialTimeout("tcp", loopback(w.opts.PortBase, p), time.Second)
			if err == nil {
				conn.Close()
				break
			}
			select {
			case <-tick.C:
			case <-gone:
				return errors.New("skippy: stage stopped while loading")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		w.modelLoaded()
	}
	return nil
}

func (w *worker) SendListener(string) net.Listener { return w.attachBridge() }

// SendFloor is the size every message to the next stage is padded as.
func (w *worker) SendFloor() int { return w.floor }

// SendWhole recognises what each generated token takes: the last stage sends
// replies, the others stage messages.
func (w *worker) SendWhole(sent []byte) bool {
	if w.job.Stage == w.job.Count-1 {
		return wholeReply(sent)
	}
	return wholeDecode(sent)
}

func (w *worker) Farewell(sent []byte) []byte { return stopAnswer(sent) }

func (w *worker) ReceiveAddr(string) string { return loopback(w.opts.PortBase, stagePort) }

func (w *worker) Ready(ctx context.Context) error {
	select {
	case <-w.loaded:
		return w.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// LoadTimes says how long this stage took to load after it was started, and how
// much of that was planning. Call it once Ready has returned nil.
func (w *worker) LoadTimes() (load, planning time.Duration, fresh bool) {
	return w.loadedIn, w.planned, true
}

func (w *worker) Exited() <-chan struct{} { return w.exited }

func (w *worker) alive() bool {
	select {
	case <-w.exited:
		return false
	default:
		return true
	}
}

func (w *worker) pidValue() int { return int(w.pid.Load()) }

// Pace is kept with the loaded stage, so only its first reply waits for a
// rehearsal.
func (w *worker) Pace() *chain.Pacer { return &w.pace }

// Rehearse runs a short, fixed list of token IDs that every model has. It is
// shorter than any prompt that is kept, so it leaves nothing behind.
func (w *worker) Rehearse(ctx context.Context, round, count int) error {
	tokens := make([]uint64, 8)
	for i := range tokens {
		tokens[i] = uint64(300 + 100*round + 7*i)
	}
	job := w.job
	job.MaxTokens, job.TemperatureMilli, job.TopPMilli, job.TopK, job.Seed = uint64(count), 0, 0, 0, 1
	return w.run(ctx, job, tokens, func([]uint64) error { return nil })
}

func (w *worker) Run(ctx context.Context, tokens []uint64, emit func([]uint64) error) error {
	return w.run(ctx, w.job, tokens, emit)
}

func (w *worker) run(ctx context.Context, job Job, tokens []uint64, emit func([]uint64) error) error {
	if job.Stage != 0 {
		return errors.New("skippy: only stage 0 generates")
	}
	body, err := json.Marshal(completionRequest(w.opts.ModelID, job, tokens))
	if err != nil {
		return err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+loopback(w.opts.PortBase, apiPort)+"/v1/completions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := w.api.Do(hreq)
	if err != nil {
		return fmt.Errorf("skippy: completion: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("skippy: completion status %d", resp.StatusCode)
	}
	if w.window <= 1 {
		return readCompletion(resp.Body, emit)
	}
	return gatherPasses(ctx, passGather, emit, func(send func([]uint64) error) error {
		return readCompletion(resp.Body, send)
	})
}

// readCompletion hands send the token IDs of each streamed event until the
// reply is complete.
func readCompletion(body io.Reader, send func([]uint64) error) error {
	lines := bufio.NewScanner(body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			return nil
		}
		var event struct {
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				TokenIDs []uint64 `json:"token_ids"`
			} `json:"choices"`
		}
		// The event holds generated text, so errors must not quote it.
		if json.Unmarshal([]byte(data), &event) != nil || event.Error != nil {
			return errors.New("skippy: completion failed")
		}
		for _, c := range event.Choices {
			if len(c.TokenIDs) > 0 {
				if err := send(c.TokenIDs); err != nil {
					return err
				}
			}
		}
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("skippy: completion: %w", err)
	}
	return fmt.Errorf("skippy: completion: %w", io.ErrUnexpectedEOF)
}

// Close stops the stage and removes its files.
func (w *worker) Close() {
	w.once.Do(func() {
		w.cancel()
		<-w.done
		w.bridge.Close()
		w.bridgeMu.Lock()
		w.bridgeClosed = true
		if s := w.bridgeSink; s != nil {
			w.closeBridgeSinkLocked(s)
		}
		for _, c := range w.bridgePending {
			c.Close()
		}
		w.bridgePending = nil
		w.bridgeMu.Unlock()
		os.RemoveAll(w.dir)
	})
}

// tail keeps the last max bytes written to it.
type tail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// crashRE matches the line in which Skippy or llama.cpp says where it failed.
// It holds source text and no value, so nothing of a conversation.
var crashRE = regexp.MustCompile(`GGML_ASSERT\([^\n]*\) failed|panicked at [\w./-]+:\d+:\d+`)

// gpuErrorRE matches a call to the graphics driver that failed, or Skippy
// finding no graphics card. It names the call and the error only.
var gpuErrorRE = regexp.MustCompile(`vk::[\w:]+: Error\w+|no usable GPU for the \w+ runtime`)

// crashLine keeps the first match of re in what is written to it. The
// other output of a stage that served somebody's reply is not for a log.
type crashLine struct {
	re    *regexp.Regexp
	mu    sync.Mutex
	line  []byte
	found string
}

func (c *crashLine) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range p {
		if c.found != "" {
			break
		}
		if b != '\n' {
			if len(c.line) < maxErrorOutput {
				c.line = append(c.line, b)
			}
			continue
		}
		c.found = string(c.re.Find(c.line))
		c.line = c.line[:0]
	}
	return len(p), nil
}

func (c *crashLine) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.found
}
