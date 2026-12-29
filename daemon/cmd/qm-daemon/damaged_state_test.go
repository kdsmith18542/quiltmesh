package main

import (
	"bytes"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Files cut short by a power cut must not keep the governor or the daemon
// from starting, and both must say so in their logs.
func TestStartsWithDamagedFiles(t *testing.T) {
	dir := t.TempDir()
	stateDir, govDir := filepath.Join(dir, "state"), filepath.Join(dir, "governor-state")
	files := map[string]string{
		filepath.Join(govDir, "envelope.json"):                    `{"v":0,"shar`,
		filepath.Join(stateDir, "state.json"):                     "",
		filepath.Join(stateDir, "activity.json"):                  "\x00\x00\x00\x00",
		filepath.Join(stateDir, "reciprocity.json"):               `{"version":1,"peers":{`,
		filepath.Join(stateDir, "portable-receipts.json"):         "",
		filepath.Join(stateDir, "pending-governor-envelope.json"): `{"v":0,"shared`,
		filepath.Join(stateDir, "cache", "index.json"):            `{"schema":0,"entries":`,
	}
	for path, raw := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := securefile.Write(path, []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	gov, _ := startTestGovernor(t, buildGovernorBinary(t, dir), govDir)
	defer func() { gov.stop(true) }()

	cmd := exec.Command(os.Args[0],
		"-state-dir", stateDir, "-addr", "127.0.0.1:0",
		"-sidecar", filepath.Join(dir, "none"), "-tracker", "", "-requests-url", "",
		"-governor-config", filepath.Join(govDir, "governor.json"), "-watch-stdin")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.Env = append(os.Environ(), "QM_DAEMON_TEST_SUBPROCESS=1", "QUILTMESH_STATE_DIR="+stateDir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		timer := time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
		_ = cmd.Wait()
		timer.Stop()
	}()
	cfg := waitForDaemonConfig(t, stateDir, &output)
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	waitForDaemonHealth(t, client, cfg)
	var status daemonStatusBody
	decodeJSON(t, daemonRequest(t, client, cfg, http.MethodGet, "/api/status", "", nil), &status)
	if status.Mode != "local" {
		t.Fatalf("mode = %q, want local", status.Mode)
	}
	for path, raw := range files {
		if got, err := os.ReadFile(path + ".damaged"); err != nil || string(got) != raw {
			t.Errorf("%s not kept: %q, %v", filepath.Base(path), got, err)
		}
		log := filepath.Join(stateDir, "logs", "daemon.log")
		if filepath.Dir(path) == govDir {
			log = filepath.Join(govDir, "logs", "governor.log")
		}
		want := filepath.Base(path) + ".damaged"
		if text, err := os.ReadFile(log); err != nil || !strings.Contains(string(text), want) {
			t.Errorf("%s does not mention %s: %v", filepath.Base(log), want, err)
		}
	}
}
