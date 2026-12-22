//go:build linux

package supervisor

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLinuxSandboxHostileGGUFs feeds the S8 hostile GGUF set straight to a
// real llama-server running inside the governor sandbox, bypassing the
// validator, to check the second line of defence: if the validator ever
// missed a hostile file, llama-server must still fail closed inside an
// enforced Landlock + seccomp + cgroup sandbox and never come up serving.
//
// Opt-in: QM_LLAMA_SERVER is the llama-server binary and QM_HOSTILE_DIR holds
// the set written by gguf TestExportHostileSet (QM_HOSTILE_OUT).
func TestLinuxSandboxHostileGGUFs(t *testing.T) {
	llama, dir := os.Getenv("QM_LLAMA_SERVER"), os.Getenv("QM_HOSTILE_DIR")
	if llama == "" || dir == "" {
		t.Skip("QM_LLAMA_SERVER and QM_HOSTILE_DIR not set")
	}
	llama, err := filepath.Abs(llama)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.gguf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no hostile files in %s (%v)", dir, err)
	}
	sort.Strings(files)

	var rejected, crashed int
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".gguf")
		t.Run(name, func(t *testing.T) {
			f, err := filepath.Abs(f)
			if err != nil {
				t.Fatal(err)
			}
			stateDir := filepath.Join(t.TempDir(), "state")
			port, err := allocateLoopbackPort("127.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr strings.Builder
			cfg := Config{
				Command: []string{llama, "-m", f, "--host", "127.0.0.1", "--port", strconv.Itoa(int(port)),
					"-c", "64", "-t", "1"},
				DaemonStateDir: stateDir,
				BindPort:       port,
				ExtraROFiles:   []string{f},
				CPUPct:         50,
				MemoryMiB:      512,
				TasksMax:       64,
				InnerBinary:    os.Args[0],
				Env:            os.Environ(),
				Stdout:         &stdout,
				Stderr:         &stderr,
			}
			h, err := Start(cfg)
			if err != nil {
				t.Fatalf("Start: %v\nstderr:\n%s", err, stderr.String())
			}
			rep := h.Report()
			for _, layer := range []string{"landlock", "seccomp", "cgroup"} {
				if st, ok := rep.LayerStatusOf(layer); !ok || st.Status != StatusEnforced {
					h.Stop(2 * time.Second)
					t.Fatalf("%s not enforced: %s", layer, rep.Summary())
				}
			}
			select {
			case <-h.Done():
			case <-time.After(30 * time.Second):
				// Still running: it must not be serving a model.
				resp, herr := http.Get("http://127.0.0.1:" + strconv.Itoa(int(port)) + "/health")
				if herr == nil {
					resp.Body.Close()
				}
				h.Stop(2 * time.Second)
				if herr == nil && resp.StatusCode == http.StatusOK {
					t.Fatalf("llama-server loaded a hostile file and is serving")
				}
				t.Fatalf("llama-server neither exited nor served within 30s (health err=%v)", herr)
			}
			exitErr := h.Err()
			logs := stdout.String() + stderr.String()
			// Evidence the file reached llama.cpp's GGUF loader: a run that
			// fails earlier (bad flag, missing library, sandbox denial on
			// startup) proves nothing about hostile input.
			if !strings.Contains(logs, "llama_model_load") && !strings.Contains(logs, "gguf_init") {
				t.Fatalf("no evidence the model loader ran (exit %v)\nlog tail:\n%s", exitErr, tail(logs, 15))
			}
			if !strings.Contains(logs, "failed to load model") {
				t.Fatalf("loader did not reject the file (exit %v)\nlog tail:\n%s", exitErr, tail(logs, 15))
			}
			if exitErr != nil && (strings.Contains(exitErr.Error(), "signal") || strings.Contains(exitErr.Error(), "dumped")) {
				crashed++
				t.Logf("contained crash: %v", exitErr)
			} else {
				rejected++
			}
			t.Logf("exit: %v; loader: %s", exitErr, loaderLine(logs))
		})
	}
	t.Logf("hostile set: %d files, %d clean rejections, %d contained crashes", len(files), rejected, crashed)
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// loaderLine returns the first gguf/llama_model_load error line, for the log.
func loaderLine(logs string) string {
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "gguf_init") || strings.Contains(l, "llama_model_load") {
			return strings.TrimSpace(l)
		}
	}
	return ""
}
