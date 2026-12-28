package infer

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMain doubles as a tiny fake llama-server when the manager spawns this
// test binary as the executor. This tests the real process/socket/key/proxy
// lifecycle without loading a model or touching the GPU.
func TestMain(m *testing.M) {
	if os.Getenv("QM_FAKE_LLAMA") == "1" {
		runFakeLlama()
		os.Exit(0)
	}
	// Pin machine totals so the 10%-of-machine memory ceiling does not
	// depend on the test host's RAM or GPU.
	restore := governor.OverrideMachineMemory(governor.MachineMemory{RAMBytes: 64 << 30, VRAMBytes: 16 << 30})
	code := m.Run()
	restore()
	os.Exit(code)
}

func runFakeLlama() {
	if os.Args[len(os.Args)-1] == "--list-devices" {
		if os.Getenv("QM_FAKE_LLAMA_NO_CARD") == "1" {
			os.Exit(1)
		}
		os.Exit(0)
	}
	host, port := "", ""
	for i, arg := range os.Args {
		if arg == "--host" && i+1 < len(os.Args) {
			host = os.Args[i+1]
		}
		if arg == "--port" && i+1 < len(os.Args) {
			port = os.Args[i+1]
		}
	}
	if host == "" {
		fmt.Fprintln(os.Stderr, "fake llama: missing --host")
		os.Exit(2)
	}
	key := os.Getenv("LLAMA_API_KEY")
	if key == "" {
		fmt.Fprintln(os.Stderr, "fake llama: missing LLAMA_API_KEY")
		os.Exit(2)
	}
	ngl, free := "", ""
	for i, arg := range os.Args {
		if arg == "-ngl" && i+1 < len(os.Args) {
			ngl = os.Args[i+1]
		}
		if arg == "--fit-target" && i+1 < len(os.Args) {
			free = " free=" + os.Args[i+1]
		}
		if arg == "-c" && i+1 < len(os.Args) {
			if os.Getenv("QM_FAKE_LLAMA_MAX_CONTEXT") == "4096" && os.Args[i+1] == "8192" {
				os.Exit(1)
			}
		}
		if arg == "--reasoning-budget" && i+1 < len(os.Args) {
			free += " think=" + os.Args[i+1]
		}
	}
	if out := os.Getenv("QM_FAKE_LLAMA_ARGS_OUT"); out != "" {
		f, _ := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if f != nil {
			fmt.Fprintf(f, "ngl=%s%s backend=%s\n", ngl, free, os.Getenv("GGML_BACKEND_PATH"))
			f.Close()
		}
	}
	if os.Getenv("QM_FAKE_LLAMA_GPU_CRASH") == "1" && ngl != "0" {
		fmt.Fprintln(os.Stderr, "fake llama: GPU driver crashed")
		os.Exit(3)
	}
	if marker := os.Getenv("QM_FAKE_LLAMA_BIND_FAIL_ONCE"); marker != "" {
		if f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
			_ = f.Close()
			fmt.Fprintln(os.Stderr, "couldn't bind HTTP server socket: address already in use")
			os.Exit(1)
		}
	}
	var ln net.Listener
	var err error
	if port != "" && (host == "127.0.0.1" || host == "localhost" || host == "::1") {
		// Windows has no AF_UNIX in this path: qm-daemon passes loopback
		// --host 127.0.0.1 --port N instead of a Unix socket.
		ln, err = net.Listen("tcp", net.JoinHostPort(host, port))
	} else {
		_ = os.Remove(host)
		ln, err = net.Listen("unix", host)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake llama listen:", err)
		os.Exit(2)
	}
	defer ln.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"default_generation_settings":{"n_ctx":%s}}`, os.Getenv("QM_FAKE_LLAMA_FIT_CONTEXT"))
	})
	mux.HandleFunc("/tokenize", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len([]byte(req.Content)) > 8192 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		raw := []byte(req.Content)
		tokens := make([]uint64, len(raw))
		for i, b := range raw {
			tokens[i] = uint64(b) + 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tokens": tokens})
	})
	// /embeddings returns a fixed per-token hidden sequence after an optional
	// QM_FAKE_LLAMA_EMBED_DELAY_MS forward time.
	mux.HandleFunc("/embeddings", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if want := os.Getenv("QM_FAKE_LLAMA_EMBED_INPUT"); want != "" {
			var req struct {
				Input json.RawMessage `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || string(req.Input) != want {
				http.Error(w, "unexpected input", http.StatusBadRequest)
				return
			}
		}
		if raw := os.Getenv("QM_FAKE_LLAMA_EMBED_DELAY_MS"); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
				time.Sleep(time.Duration(ms) * time.Millisecond)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{{"embedding": [][]float32{{1, 0, 0, 0}, {0, 1, 0, 0}}}})
	})
	mux.HandleFunc("/detokenize", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Tokens []uint64 `json:"tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Tokens) == 0 || len(req.Tokens) > 8192 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		raw := make([]byte, len(req.Tokens))
		for i, tok := range req.Tokens {
			if tok == 0 || tok > 256 {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			raw[i] = byte(tok - 1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"content": string(raw)})
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Messages        []Message `json:"messages"`
			Stream          bool      `json:"stream"`
			Logprobs        bool      `json:"logprobs"`
			TopLogprobs     int       `json:"top_logprobs"`
			ReasoningFormat string    `json:"reasoning_format"`
			MaxTokens       uint64    `json:"max_tokens"`
			Temperature     *float64  `json:"temperature"`
			TopP            *float64  `json:"top_p"`
			TopK            *float64  `json:"top_k"`
			MinP            *float64  `json:"min_p"`
			PresencePenalty *float64  `json:"presence_penalty"`
			ThinkingTokens  uint64    `json:"reasoning_budget_tokens"`
			ThinkingStart   string    `json:"reasoning_budget_start_tag"`
			ThinkingEnd     string    `json:"reasoning_budget_end_tag"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Stream || len(req.Messages) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "QM_TRIGGER_ERROR") {
				http.Error(w, "server echoed: "+m.Content, http.StatusInternalServerError)
				return
			}
		}
		fmt.Fprintln(os.Stderr, "fake llama runtime output: request seen")
		delay := 3 * time.Millisecond
		if raw := os.Getenv("QM_FAKE_LLAMA_DELAY_MS"); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
				delay = time.Duration(ms) * time.Millisecond
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		pieces := []string{"Hello", " from", " fake", " llama"}
		if reply := os.Getenv("QM_FAKE_LLAMA_REPLY"); reply != "" {
			pieces = []string{reply}
		} else if raw := os.Getenv("QM_FAKE_LLAMA_PIECES"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				pieces = make([]string, 0, n)
				for i := 0; i < n; i++ {
					pieces = append(pieces, fmt.Sprintf(" tok%d", i))
				}
			}
		}
		// QM_FAKE_LLAMA_REASONING emulates a reasoning model whose token
		// budget ran out while thinking. Like llama-server's default
		// reasoning format, the thoughts go to delta.reasoning_content and
		// the visible content stays empty, unless the request asks for
		// reasoning_format "none" (raw generated text in delta.content).
		reasoning := os.Getenv("QM_FAKE_LLAMA_REASONING") != ""
		if raw := os.Getenv("QM_FAKE_LLAMA_WANT_MAX_TOKENS"); raw != "" && raw != strconv.FormatUint(req.MaxTokens, 10) {
			http.Error(w, "unexpected max_tokens", http.StatusBadRequest)
			return
		}
		if reasoning {
			pieces = []string{"<think>", "plan", "</think>"}
		}
		if os.Getenv("QM_FAKE_LLAMA_SHOW_SAMPLING") != "" {
			pieces = nil
			for _, v := range []*float64{req.Temperature, req.TopP, req.TopK, req.MinP, req.PresencePenalty} {
				if v == nil {
					pieces = append(pieces, "- ")
				} else {
					pieces = append(pieces, fmt.Sprintf("%g ", *v))
				}
			}
			if req.ThinkingStart != "" {
				pieces = append(pieces, fmt.Sprintf("%d %s %s", req.ThinkingTokens, req.ThinkingStart, req.ThinkingEnd))
			}
		}
		if raw := os.Getenv("QM_FAKE_LLAMA_PREFILL_MS"); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
				time.Sleep(time.Duration(ms) * time.Millisecond)
			}
		}
		logpBias := 0.0
		if raw := os.Getenv("QM_FAKE_LLAMA_LOGP_BIAS"); raw != "" {
			if v, err := strconv.ParseFloat(raw, 64); err == nil {
				logpBias = v
			}
		}
		// QM_FAKE_LLAMA_DROP_ID=n omits the id of generated token n.
		dropID := -1
		if raw := os.Getenv("QM_FAKE_LLAMA_DROP_ID"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				dropID = n
			}
		}
		// QM_FAKE_LLAMA_SKIP_LP=n drops the logprob entry of token n;
		// QM_FAKE_LLAMA_SKIP_LP_CHUNK=n drops every entry of chunk n;
		// QM_FAKE_LLAMA_NO_TIMINGS leaves out the final timings chunk.
		skipLP, skipChunk := -1, -1
		if n, err := strconv.Atoi(os.Getenv("QM_FAKE_LLAMA_SKIP_LP")); err == nil {
			skipLP = n
		}
		if n, err := strconv.Atoi(os.Getenv("QM_FAKE_LLAMA_SKIP_LP_CHUNK")); err == nil {
			skipChunk = n
		}
		alts := 1
		if req.TopLogprobs > 2 {
			alts = req.TopLogprobs - 1
		}
		step := 0
		for chunkIdx, piece := range pieces {
			choice := map[string]any{"delta": map[string]any{"content": piece}}
			if reasoning && req.ReasoningFormat != "none" {
				choice = map[string]any{"delta": map[string]any{"reasoning_content": piece}}
			}
			if req.Logprobs {
				content := make([]map[string]any, 0, len(piece))
				for _, b := range []byte(piece) {
					id := uint64(b) + 1
					lp := -0.01*float64(step+1) + logpBias
					tokText := string([]byte{b})
					tops := []map[string]any{{"id": id, "token": tokText, "logprob": lp}}
					for a := 0; a < alts; a++ {
						tops = append(tops, map[string]any{"id": uint64(10000 + a), "token": fmt.Sprintf("ALT%d", a),
							"logprob": lp - 0.5 - 0.1*float64(a)})
					}
					entry := map[string]any{"id": id, "token": tokText, "logprob": lp, "top_logprobs": tops}
					if step == dropID {
						delete(entry, "id")
					}
					if step != skipLP && chunkIdx != skipChunk {
						content = append(content, entry)
					}
					step++
				}
				choice["logprobs"] = map[string]any{"content": content}
			}
			rawChoice, _ := json.Marshal(map[string]any{"choices": []any{choice}})
			fmt.Fprintf(w, "data: %s\n\n", rawChoice)
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(delay)
		}
		if os.Getenv("QM_FAKE_LLAMA_NO_TIMINGS") == "" {
			rawFinal, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
				"timings": map[string]any{"predicted_n": step},
			})
			fmt.Fprintf(w, "data: %s\n\n", rawFinal)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	})
	srv := &http.Server{Handler: mux}
	_ = srv.Serve(ln)
}

func TestBuildArgsSafetyDefaults(t *testing.T) {
	m, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(m.buildArgs("/tmp/sock", "", "/models/m.gguf", false, m.offloadFor(true, false), contextPlan{size: 4096}), " ")
	if !strings.Contains(args, "--host /tmp/sock") || !strings.Contains(args, "-c 4096") || !strings.Contains(args, "-ngl 0") || !strings.Contains(args, "--log-disable") {
		t.Fatalf("unsafe or missing default args: %s", args)
	}
	if strings.Contains(args, "LLAMA_API_KEY") || strings.Contains(args, "Bearer") {
		t.Fatalf("secret leaked into argv: %s", args)
	}
	if _, err := New(Config{StateDir: t.TempDir(), ContextSize: 8192}); err == nil {
		t.Fatal("context > 4096 accepted")
	}
	for _, bad := range [][]string{
		{"--log-prompts-dir", "/tmp/prompts"},
		{"--log-file", "/tmp/llama.log"},
		{"--verbose"},
		{"-v"},
		{"--log-verbosity", "5"},
		{"--verbose-prompt"},
	} {
		if _, err := New(Config{StateDir: t.TempDir(), ExtraArgs: bad}); err == nil {
			t.Fatalf("accepted sensitive executor args: %v", bad)
		}
	}
	if _, err := New(Config{StateDir: t.TempDir(), ExtraArgs: []string{"--threads", "4"}}); err != nil {
		t.Fatalf("rejected benign executor args: %v", err)
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("accepted missing state dir")
	}
}

func TestChatStreamsOverPrivateSocket(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	t.Setenv("QM_FAKE_LLAMA", "1")
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{
		StateDir:        t.TempDir(),
		LlamaServerPath: os.Args[0],
		ContextSize:     1024,
		StartTimeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var got strings.Builder
	err = m.Chat(context.Background(), "m1", modelPath, []Message{{Role: "user", Content: "QM-CANARY-PROMPT-never-logged"}}, nil, Notices{}, func(delta string) error {
		got.WriteString(delta)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != "Hello from fake llama" {
		t.Fatalf("streamed reply = %q", got.String())
	}
	if retained := m.active.log.String(); retained != "" {
		t.Fatalf("runtime executor output was retained in memory: %q", retained)
	}
	dir := m.ActiveSocketDirForTest()
	if dir == "" {
		t.Fatal("no active socket dir recorded")
	}
	st, err := os.Stat(dir)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("socket dir mode = %v err=%v", st, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "llama.sock")); err != nil {
		t.Fatalf("socket missing: %v", err)
	}
	m.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("socket dir not cleaned up: %v", err)
	}
}

func TestChatErrorDoesNotEchoPromptContent(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	t.Setenv("QM_FAKE_LLAMA", "1")
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{
		StateDir:        t.TempDir(),
		LlamaServerPath: os.Args[0],
		ContextSize:     1024,
		StartTimeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	canary := "QM-CANARY-PROMPT-TRIGGER-4f8a2c"
	err = m.Chat(context.Background(), "m-error", modelPath,
		[]Message{{Role: "user", Content: canary + " QM_TRIGGER_ERROR"}}, nil, Notices{}, func(string) error { return nil })
	if err == nil {
		t.Fatal("expected executor error")
	}
	if strings.Contains(err.Error(), "QM-CANARY-PROMPT") || strings.Contains(err.Error(), "server echoed") {
		t.Fatalf("executor error echoed prompt content: %v", err)
	}
}

func TestGPURequestedButNotOnGPUFailsClosed(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	t.Setenv("QM_FAKE_LLAMA", "1")
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{
		StateDir:        t.TempDir(),
		LlamaServerPath: os.Args[0],
		ContextSize:     1024,
		GPU:             true,
		StartTimeout:    5 * time.Second,
		GPUVerify:       func(context.Context, int) bool { return false },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	err = m.Chat(context.Background(), "m1", modelPath, []Message{{Role: "user", Content: "hi"}}, nil, Notices{}, func(string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "silent CPU fallback") {
		t.Fatalf("expected fail-closed GPU error, got %v", err)
	}
}

func TestGPURequestedAndOnGPUPasses(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	t.Setenv("QM_FAKE_LLAMA", "1")
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{
		StateDir:        t.TempDir(),
		LlamaServerPath: os.Args[0],
		ContextSize:     1024,
		GPU:             true,
		StartTimeout:    5 * time.Second,
		GPUVerify:       func(context.Context, int) bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var got strings.Builder
	err = m.Chat(context.Background(), "m1", modelPath, []Message{{Role: "user", Content: "hi"}}, nil, Notices{}, func(delta string) error {
		got.WriteString(delta)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.String() == "" {
		t.Fatal("empty reply")
	}
}

func TestLocalChatReportsThinkingOnceWithoutItsText(t *testing.T) {
	t.Setenv("QM_FAKE_LLAMA", "1")
	t.Setenv("QM_FAKE_LLAMA_REASONING", "1")
	t.Setenv("QM_FAKE_LLAMA_WANT_MAX_TOKENS", strconv.Itoa(localReplyTokens))
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{StateDir: t.TempDir(), LlamaServerPath: os.Args[0], ContextSize: 1024, StartTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	calls := 0
	err = m.Chat(context.Background(), "m1", modelPath, []Message{{Role: "user", Content: "hi"}}, nil,
		Notices{Thinking: func() error { calls++; return nil }},
		func(delta string) error { return fmt.Errorf("thoughts passed on as text: %q", delta) })
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("Thinking called %d times, want 1", calls)
	}
}

func TestChatUsesTheModelsSampling(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc/self/exe on this platform")
	}
	t.Setenv("QM_FAKE_LLAMA", "1")
	t.Setenv("QM_FAKE_LLAMA_SHOW_SAMPLING", "1")
	modelPath := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(modelPath, []byte("fake model bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Config{StateDir: t.TempDir(), LlamaServerPath: os.Args[0], ContextSize: 1024, StartTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for _, c := range []struct {
		sampling *catalog.Sampling
		want     string
	}{
		{nil, "0.3 - - - - "},
		// Zeros are sent: they turn off filters that llama-server has on.
		{&catalog.Sampling{Temperature: 1, TopP: 1}, "1 1 0 0 0 "},
		{&catalog.Sampling{Temperature: 0.6, TopP: 0.95, TopK: 20, MinP: 0.01, PresencePenalty: 1.5}, "0.6 0.95 20 0.01 1.5 "},
		{&catalog.Sampling{Temperature: 1, TopP: 1, ThinkingStart: "<a>", ThinkingEnd: "<b>"}, "1 1 0 0 0 1024 <a> <b>"},
	} {
		var got strings.Builder
		if err := m.Chat(context.Background(), "m1", modelPath, []Message{{Role: "user", Content: "hi"}}, c.sampling, Notices{}, func(d string) error {
			got.WriteString(d)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got.String() != c.want {
			t.Errorf("sampling = %q, want %q", got.String(), c.want)
		}
	}
}
