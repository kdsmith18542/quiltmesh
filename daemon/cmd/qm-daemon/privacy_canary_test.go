package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func minimalValidGGUF() []byte {
	buf := make([]byte, 24)
	copy(buf[0:4], "GGUF")
	binary.LittleEndian.PutUint32(buf[4:8], 3) // version 3; zero tensors/kvs
	return buf
}

func buildFakeLlamaBinary(t *testing.T, dir string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test source")
	}
	daemonRoot := filepath.Join(filepath.Dir(file), "..", "..")
	name := "fake-llama"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe := filepath.Join(dir, name)
	cmd := exec.Command("go", "test", "-c", "-o", exe, "./internal/infer")
	cmd.Dir = daemonRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake llama: %v\n%s", err, out)
	}
	return exe
}

func TestP3P6RealProcessCanarySweepAcrossDaemonGovernorSidecarShared(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake sidecar shell script is Unix-only")
	}
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	governorStateDir := filepath.Join(dir, "governor-state")
	tempDir, err := os.MkdirTemp("", "qmp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempDir) })
	const promptCanary = "QM-P3-REAL-PROMPT-6d2f81"
	const replyCanary = "QM-P6-REAL-REPLY-a39c47"

	// Prepare a valid minimal downloaded model so the daemon can validate and
	// run Local chat through the fake llama test binary.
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
	governorExe := buildGovernorBinary(t, dir)
	sidecarLog := filepath.Join(dir, "sidecar.log")
	sidecarCmds := filepath.Join(dir, "sidecar.cmds")
	scriptPath := filepath.Join(dir, "fake-sidecar.sh")
	script := "#!/bin/sh\n" +
		"printf 'started\\n' >> \"" + sidecarLog + "\"\n" +
		"while IFS= read -r line; do\n" +
		"  printf '%s\\n' \"$line\" >> \"" + sidecarCmds + "\"\n" +
		"  cmd=$(printf '%s\\n' \"$line\" | sed -n 's/.*\"cmd\":\"\\([a-z_]*\\)\".*/\\1/p')\n" +
		"  id=$(printf '%s\\n' \"$line\" | sed -n 's/.*\"id\":\\([0-9][0-9]*\\).*/\\1/p')\n" +
		"  if [ \"$cmd\" = \"seed\" ]; then\n" +
		"    printf '{\"ev\":\"seeding\",\"id\":%s,\"seed_id\":1,\"ticket\":{\"id\":\"fake\",\"addrs\":[]}}\\n' \"$id\"\n" +
		"  else\n" +
		"    printf '{\"ev\":\"ack\",\"id\":%s}\\n' \"$id\"\n" +
		"  fi\n" +
		"done\n" +
		"printf 'exited\\n' >> \"" + sidecarLog + "\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	gov, govCfg := startTestGovernor(t, governorExe, governorStateDir)
	defer gov.stop(true)

	cmd := exec.Command(os.Args[0],
		"-state-dir", stateDir,
		"-addr", "127.0.0.1:0",
		"-sidecar", scriptPath,
		"-llama-server", fakeLlama,
		"-requests-url", "",
		"-governor-config", filepath.Join(governorStateDir, "governor.json"),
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
		"QM_FAKE_LLAMA=1",
		"QM_FAKE_LLAMA_REPLY="+replyCanary,
		"TMPDIR="+tempDir,
		"TMP="+tempDir,
		"TEMP="+tempDir,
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
	client := &http.Client{Timeout: 8 * time.Second}
	defer client.CloseIdleConnections()
	waitForDaemonHealth(t, client, cfg)

	localChat := func() {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"messages": []map[string]string{{"role": "user", "content": promptCanary}},
		})
		resp := daemonRequest(t, client, cfg, http.MethodPost, "/api/models/"+entry.ID+"/chat", string(body), nil)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), replyCanary) {
			t.Fatalf("local chat status=%d body=%s output=%s", resp.StatusCode, raw, output.String())
		}
	}
	localChat()

	// Supervisor guards + native approval enter Shared mode and start the
	// fake sidecar/lease path; Local chat still uses the Local executor.
	for _, tc := range []struct{ path, body string }{
		{"/api/idle", `{"idleSeconds":600}`},
		{"/api/power", `{"onBattery":false}`},
	} {
		resp := daemonRequest(t, client, cfg, http.MethodPut, tc.path, tc.body, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT %s status = %d", tc.path, resp.StatusCode)
		}
	}
	nativeRaw, err := os.ReadFile(filepath.Join(governorStateDir, "native-approval.token"))
	if err != nil {
		t.Fatal(err)
	}
	nativeToken := strings.TrimSpace(string(nativeRaw))
	var env map[string]any
	decodeJSONToMap(t, daemonRequest(t, client, cfg, http.MethodGet, "/api/governor", "", nil), &env)
	env["sharedMode"] = true
	if resources, ok := env["resources"].(map[string]any); ok {
		if network, ok := resources["network"].(map[string]any); ok {
			network["enabled"] = true
		}
	}
	nativeBody, _ := json.Marshal(env)
	nativeResp := daemonRequest(t, client, cfg, http.MethodPut, "/api/governor/native", string(nativeBody), map[string]string{
		"X-QM-Native-Approval": nativeToken,
	})
	nativeResp.Body.Close()
	if nativeResp.StatusCode != http.StatusOK {
		t.Fatalf("native enable Shared status = %d output=%s", nativeResp.StatusCode, output.String())
	}
	waitForFileContains(t, sidecarLog, "started", 6*time.Second)
	var statusBody daemonStatusBody
	waitForActiveLease(t, client, cfg, &statusBody, true)
	localChat()

	// Canary metadata attempts against the real governor process are rejected
	// without echoing the canary into responses.
	badGovBody := fmt.Sprintf(`{"v":0,"sharedMode":true,"prompt":%q,"answer":%q}`, promptCanary, replyCanary)
	badReq, _ := http.NewRequest(http.MethodPut, govCfg.URL+"/v1/envelope", strings.NewReader(badGovBody))
	badReq.Header.Set("Authorization", "Bearer "+govCfg.Token)
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badRaw, _ := io.ReadAll(badResp.Body)
	badResp.Body.Close()
	if badResp.StatusCode == http.StatusOK || strings.Contains(string(badRaw), promptCanary) || strings.Contains(string(badRaw), replyCanary) {
		t.Fatalf("governor bad metadata response = %d %s", badResp.StatusCode, badRaw)
	}

	// Stop daemon then governor so all log writers are flushed before scanning.
	_ = stdin.Close()
	daemonDone := make(chan error, 1)
	go func() { daemonDone <- cmd.Wait() }()
	select {
	case err := <-daemonDone:
		stopped = true
		if err != nil {
			t.Fatalf("daemon exit: %v output=%s", err, output.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("daemon did not exit on stdin close; output=%s", output.String())
	}
	gov.stop(true)

	texts := map[string]string{
		"daemon output":   output.String(),
		"governor output": gov.output.String(),
	}
	for label, path := range map[string]string{
		"sidecar log":  sidecarLog,
		"sidecar cmds": sidecarCmds,
	} {
		if raw, err := os.ReadFile(path); err == nil {
			texts[label] = string(raw)
		}
	}
	for label, text := range texts {
		for _, canary := range []string{promptCanary, replyCanary} {
			if strings.Contains(text, canary) {
				t.Fatalf("%s leaked canary %q:\n%s", label, canary, text)
			}
		}
	}
	for _, root := range []string{stateDir, governorStateDir, tempDir} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return walkErr
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			for _, canary := range []string{promptCanary, replyCanary} {
				if strings.Contains(string(raw), canary) {
					t.Fatalf("%s persisted canary %q", path, canary)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
