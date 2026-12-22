package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestP7FreshInstallTelemetryAbsence(t *testing.T) {
	var hits atomic.Int64
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "unexpected telemetry request", http.StatusInternalServerError)
	}))
	defer collector.Close()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	govDir := filepath.Join(dir, "gov")
	cmd := exec.Command(os.Args[0],
		"-state-dir", stateDir,
		"-addr", "127.0.0.1:0",
		"-requests-url", "",
		"-sidecar", filepath.Join(dir, "no-sidecar"),
		"-watch-stdin",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.Env = append(os.Environ(),
		"QM_DAEMON_TEST_SUBPROCESS=1",
		"QUILTMESH_METERED=0",
		"QUILTMESH_STATE_DIR="+stateDir,
		"QUILTMESH_GOVERNOR_STATE_DIR="+govDir,
		// Even if these opt-in-looking telemetry variables are set, the MVP
		// has no telemetry implementation and must make no collector request.
		"QUILTMESH_TELEMETRY=1",
		"QUILTMESH_TELEMETRY_ENABLED=1",
		"QUILTMESH_TELEMETRY_URL="+collector.URL,
		"QUILTMESH_TELEMETRY_ENDPOINT="+collector.URL,
		"QUILTMESH_INSTALL_ID=QM-P7-INSTALL-ID-CANARY",
		"DO_NOT_TRACK=0",
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()
	cfg := waitForDaemonConfig(t, stateDir, &output)
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	waitForDaemonHealth(t, client, cfg)

	for _, path := range []string{"/api/status", "/api/catalog", "/api/settings", "/api/governor"} {
		resp := daemonRequest(t, client, cfg, http.MethodGet, path, "", nil)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK && path != "/api/governor" {
			t.Fatalf("GET %s status = %d body=%s", path, resp.StatusCode, raw)
		}
		if strings.Contains(string(raw), "QM-P7-INSTALL-ID") || strings.Contains(strings.ToLower(string(raw)), "telemetry") {
			t.Fatalf("GET %s leaked telemetry marker: %s", path, raw)
		}
	}
	time.Sleep(500 * time.Millisecond)
	if got := hits.Load(); got != 0 {
		t.Fatalf("fresh install made %d telemetry request(s)", got)
	}
	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		stopped = true
		if err != nil {
			t.Fatalf("daemon exit: %v output=%s", err, output.String())
		}
	case <-time.After(8 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("daemon did not stop on stdin close")
	}
	if strings.Contains(output.String(), "QM-P7-INSTALL-ID") {
		t.Fatalf("daemon output leaked install-id canary: %s", output.String())
	}

	// No telemetry state/counters exist locally, so deleting local state
	// deletes nothing telemetry-related and leaves no telemetry files behind.
	if err := filepath.WalkDir(stateDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		base := strings.ToLower(d.Name())
		if strings.Contains(base, "telemetry") || strings.Contains(base, "analytics") {
			t.Errorf("unexpected telemetry state file %s", path)
		}
		if d.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// The daemon log records state paths, and this test's own temp
		// folder is named after the test; ignore that folder name.
		text := strings.ReplaceAll(strings.ToLower(string(raw)), strings.ToLower(dir), "")
		for _, term := range []string{"telemetry", "analytics", "qm-p7-install-id"} {
			if strings.Contains(text, term) {
				t.Errorf("state file %s contains telemetry marker %q", path, term)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
