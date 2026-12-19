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
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
)

func TestGovernorWindowsSupervisesDaemonInAppContainerWithPipeAPI(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows supervisor adapter test")
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test source")
	}
	daemonRoot := filepath.Join(filepath.Dir(file), "..", "..")
	binDir := t.TempDir()
	stateRoot := t.TempDir()
	daemonBin := buildTestBinary(t, daemonRoot, binDir, "./cmd/qm-daemon", "qm-daemon.exe")
	governorBin := buildTestBinary(t, daemonRoot, binDir, "./cmd/qm-governor", "qm-governor.exe")
	govState := filepath.Join(stateRoot, "gov-state")
	daemonState := filepath.Join(stateRoot, "daemon-state")
	cmd := exec.Command(governorBin,
		"-state-dir", govState,
		"-addr", "127.0.0.1:0",
		"-guard-ttl", "5s",
		"-watch-stdin",
		"-supervise-daemon", daemonBin,
		"--",
		"-state-dir", daemonState,
		"-watch-stdin",
		"-llama-server", governorBin,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.Env = envValueForGovTest(os.Environ(), "QUILTMESH_METERED", "0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	govCfgPath := filepath.Join(govState, "governor.json")
	deadline := time.Now().Add(12 * time.Second)
	var govCfg govConfigForWindowsTest
	for {
		raw, err := os.ReadFile(govCfgPath)
		if err == nil && json.Unmarshal(raw, &govCfg) == nil && govCfg.URL != "" && govCfg.Pipe != "" && govCfg.Token != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("governor config/pipe not ready; output:\n%s", output.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	daemonCfgPath := filepath.Join(daemonState, "daemon.json")
	var daemonCfg daemonConfigForTest
	deadline = time.Now().Add(12 * time.Second)
	for {
		raw, err := os.ReadFile(daemonCfgPath)
		if err == nil && json.Unmarshal(raw, &daemonCfg) == nil && daemonCfg.Pipe != "" && daemonCfg.Token != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon pipe config not ready; output:\n%s", output.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	if daemonCfg.URL != "" {
		t.Fatalf("daemon in AppContainer still published TCP url %q", daemonCfg.URL)
	}
	if !strings.HasPrefix(daemonCfg.Pipe, `\\.\pipe\Sessions\`) {
		t.Fatalf("daemon config pipe = %q, want AppContainerNamedObjects path", daemonCfg.Pipe)
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return winpipe.DialPipeContext(ctx, daemonCfg.Pipe)
			},
		},
	}
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+daemonCfg.Token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/status over AppContainer pipe: %v\noutput:\n%s", err, output.String())
	}
	rawStatus, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("daemon status = %d body=%s", resp.StatusCode, rawStatus)
	}
	var status struct {
		Mode    string `json:"mode"`
		Sandbox *struct {
			Platform string `json:"platform"`
			Mode     string `json:"mode"`
			Layers   []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"layers"`
		} `json:"sandbox"`
	}
	if err := json.Unmarshal(rawStatus, &status); err != nil {
		t.Fatalf("status JSON: %v body=%s", err, rawStatus)
	}
	if status.Mode != "local" {
		t.Fatalf("daemon mode = %q", status.Mode)
	}
	if status.Sandbox == nil || status.Sandbox.Platform != "windows" {
		t.Fatalf("sandbox report missing: %s", rawStatus)
	}
	layers := map[string]string{}
	for _, l := range status.Sandbox.Layers {
		layers[l.Name] = l.Status
	}
	if layers["job"] != "enforced" || layers["isolation"] != "enforced" {
		t.Fatalf("sandbox layers = %+v, want job+isolation enforced", status.Sandbox.Layers)
	}
	if layers["local-executor"] != "enforced" {
		t.Fatalf("local-executor layer = %+v, want enforced", status.Sandbox.Layers)
	}
	if status.Sandbox.Mode != "enforced" {
		t.Fatalf("sandbox mode = %q, want enforced (job+isolation+local-executor)", status.Sandbox.Mode)
	}
	if !strings.Contains(output.String(), "governor watchdog connected") {
		t.Fatalf("daemon did not connect to watchdog IPC over named pipe; output:\n%s", output.String())
	}
	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("governor exited with error after stdin close: %v\noutput:\n%s", err, output.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("governor did not stop after stdin close; output:\n%s", output.String())
	}
}

type govConfigForWindowsTest struct {
	URL   string `json:"url"`
	Pipe  string `json:"pipe"`
	Token string `json:"token"`
}

func envValueForGovTest(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+value)
}
