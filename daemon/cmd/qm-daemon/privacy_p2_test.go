package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"runtime"
)

// TestP2NoLocalPersistenceAcrossRestartAndCrash sweeps state, temp/crash and
// log outputs for unique Local chat canaries across a graceful app exit/restart
// and a hard process crash. Conversations live in memory only.
func TestP2NoLocalPersistenceAcrossRestartAndCrash(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	workDir := filepath.Join(dir, "work")
	crashDir := filepath.Join(dir, "crash")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(crashDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tempDir, err := os.MkdirTemp("", "qmp2-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempDir) })
	const promptCanary = "QM-P2-LOCAL-PROMPT-7e31c4"
	const replyCanary = "QM-P2-LOCAL-REPLY-b95a2f"

	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	modelPath := filepath.Join(stateDir, "models", entry.ID+".gguf")
	if err := os.MkdirAll(filepath.Dir(modelPath), 0o700); err != nil {
		t.Fatal(err)
	}
	modelBytes := minimalValidGGUF()
	if err := os.WriteFile(modelPath, modelBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{
		ID: entry.ID, Path: modelPath, Size: uint64(len(modelBytes)), SHA256: strings.Repeat("a", 64),
	}); err != nil {
		t.Fatal(err)
	}
	fakeLlama := buildFakeLlamaBinary(t, dir)

	type runningDaemon struct {
		cmd    *exec.Cmd
		stdin  io.WriteCloser
		output *bytes.Buffer
		cfg    daemonConfigFile
	}
	start := func() *runningDaemon {
		t.Helper()
		cmd := exec.Command(os.Args[0],
			"-state-dir", stateDir,
			"-addr", "127.0.0.1:0",
			"-sidecar", filepath.Join(dir, "no-sidecar"),
			"-llama-server", fakeLlama,
			"-requests-url", "",
			"-watch-stdin",
		)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.Stderr = &output
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"QM_DAEMON_TEST_SUBPROCESS=1",
			"QUILTMESH_METERED=0",
			"QUILTMESH_STATE_DIR="+stateDir,
			"QUILTMESH_GOVERNOR_STATE_DIR="+filepath.Join(dir, "no-governor"),
			"QM_FAKE_LLAMA=1",
			"QM_FAKE_LLAMA_REPLY="+replyCanary,
			"TMPDIR="+tempDir,
			"TMP="+tempDir,
			"TEMP="+tempDir,
			"HOME="+dir,
		)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cfg := waitForDaemonConfig(t, stateDir, &output)
		client := &http.Client{Timeout: 8 * time.Second}
		defer client.CloseIdleConnections()
		waitForDaemonHealth(t, client, cfg)
		return &runningDaemon{cmd: cmd, stdin: stdin, output: &output, cfg: cfg}
	}
	gracefulStop := func(d *runningDaemon) {
		t.Helper()
		_ = d.stdin.Close()
		done := make(chan error, 1)
		go func() { done <- d.cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("daemon graceful exit: %v output=%s", err, d.output.String())
			}
		case <-time.After(10 * time.Second):
			_ = d.cmd.Process.Kill()
			t.Fatalf("daemon did not exit on stdin close; output=%s", d.output.String())
		}
	}
	sendChat := func(d *runningDaemon) {
		t.Helper()
		client := &http.Client{Timeout: 8 * time.Second}
		defer client.CloseIdleConnections()
		body, _ := json.Marshal(map[string]any{
			"messages": []map[string]string{{"role": "user", "content": promptCanary}},
		})
		resp := daemonRequest(t, client, d.cfg, http.MethodPost, "/api/models/"+entry.ID+"/chat", string(body), nil)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), replyCanary) {
			t.Fatalf("local chat status=%d body=%s output=%s", resp.StatusCode, raw, d.output.String())
		}
		// The clear/new-chat action is client-side memory discard; the daemon
		// exposes no persisted conversation history or prompt echo in status.
		status := daemonRequest(t, client, d.cfg, http.MethodGet, "/api/status", "", nil)
		statusRaw, _ := io.ReadAll(status.Body)
		status.Body.Close()
		if status.StatusCode != http.StatusOK || strings.Contains(string(statusRaw), promptCanary) || strings.Contains(string(statusRaw), replyCanary) {
			t.Fatalf("status leaked/echoed chat canary: status=%d body=%s", status.StatusCode, statusRaw)
		}
	}

	// First run: normal Local chat, then app exit (graceful stop) and restart.
	first := start()
	sendChat(first)
	gracefulStop(first)

	// Simulated app restart: no conversation history or canaries reappear.
	second := start()
	client := &http.Client{Timeout: 8 * time.Second}
	statusResp := daemonRequest(t, client, second.cfg, http.MethodGet, "/api/status", "", nil)
	statusRaw, _ := io.ReadAll(statusResp.Body)
	statusResp.Body.Close()
	client.CloseIdleConnections()
	if strings.Contains(string(statusRaw), promptCanary) || strings.Contains(string(statusRaw), replyCanary) {
		t.Fatalf("restart resurrected chat canary in status: %s", statusRaw)
	}
	// Crash path: kill the daemon mid-session after another Local chat.
	sendChat(second)
	_ = second.cmd.Process.Kill()
	_ = second.cmd.Wait()
	if runtime.GOOS == "windows" {
		// A killed daemon cannot stop its child on Windows without the
		// supervisor job; stop the fake llama so t.TempDir can remove it.
		_ = exec.Command("taskkill", "/F", "/T", "/IM", filepath.Base(fakeLlama)).Run()
	}

	texts := map[string]string{
		"first daemon output":  first.output.String(),
		"second daemon output": second.output.String(),
	}
	for label, text := range texts {
		for _, canary := range []string{promptCanary, replyCanary} {
			if strings.Contains(text, canary) {
				t.Fatalf("%s leaked canary %q:\n%s", label, canary, text)
			}
		}
	}
	for _, root := range []string{stateDir, tempDir, crashDir, workDir} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			// Skip sockets/devices; read regular files and symlink targets in
			// the controlled roots only.
			info, err := d.Info()
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			for _, canary := range []string{promptCanary, replyCanary} {
				if strings.Contains(string(raw), canary) {
					t.Fatalf("%s persisted chat canary %q", path, canary)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
