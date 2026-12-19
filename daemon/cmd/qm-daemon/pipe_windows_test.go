//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
)

type daemonConfigPipe struct {
	URL   string `json:"url"`
	Pipe  string `json:"pipe"`
	Token string `json:"token"`
}

func TestWindowsDaemonNamedPipeAPIWhenConfigured(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	govDir := filepath.Join(dir, "gov")
	pipeName := "qm-daemon-test-" + strings.TrimSpace(strings.ReplaceAll(t.Name(), "/", "-"))
	cmd := exec.Command(os.Args[0],
		"-state-dir", stateDir,
		"-api-pipe", pipeName,
		"-watch-stdin",
	)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	env := envValueForTest(os.Environ(), "QM_DAEMON_TEST_SUBPROCESS", "1")
	env = envValueForTest(env, "QUILTMESH_GOVERNOR_STATE_DIR", govDir)
	env = envValueForTest(env, "QUILTMESH_METERED", "0")
	env = envValueForTest(env, "QUILTMESH_APPCONTAINER_SID", "")
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	cfgPath := filepath.Join(stateDir, "daemon.json")
	var cfg daemonConfigPipe
	deadline := time.Now().Add(10 * time.Second)
	for {
		raw, err := os.ReadFile(cfgPath)
		if err == nil && json.Unmarshal(raw, &cfg) == nil && cfg.Pipe != "" && cfg.Token != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon named-pipe config not ready; output:\n%s", output.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cfg.URL != "" {
		t.Fatalf("pipe-mode daemon config URL = %q, want empty", cfg.URL)
	}
	if !strings.HasPrefix(cfg.Pipe, `\\.\pipe\`) {
		t.Fatalf("daemon config pipe = %q", cfg.Pipe)
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return winpipe.DialPipeContext(ctx, cfg.Pipe)
			},
		},
	}
	// The URL host/port stands in for Tauri's loopback bridge: the transport
	// dials the named pipe while the daemon still enforces loopback Host,
	// Origin and bearer-token checks.
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:54321/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/status over pipe: %v\noutput:\n%s", err, output.String())
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status over pipe = %d body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"mode":"local"`) {
		t.Fatalf("unexpected status body: %s", raw)
	}
	// Without the bearer token the pipe API is still unauthorized.
	req, _ = http.NewRequest(http.MethodGet, "http://127.0.0.1:54321/api/status", nil)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("unauthenticated GET over pipe: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated pipe status = %d, want 401", resp.StatusCode)
	}
	// Non-loopback Host is rejected even through the pipe.
	req, _ = http.NewRequest(http.MethodGet, "http://evil.example:54321/api/status", nil)
	req.Host = "evil.example:54321"
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("bad-host GET over pipe: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("bad-host pipe status = %d, want 421", resp.StatusCode)
	}
	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("daemon exit after stdin close: %v\noutput:\n%s", err, output.String())
		}
	case <-time.After(8 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("daemon did not stop on stdin close; output:\n%s", output.String())
	}
}

func envValueForTest(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	if value != "" {
		out = append(out, prefix+value)
	}
	return out
}
