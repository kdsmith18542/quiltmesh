package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
)

func TestMain(m *testing.M) {
	if os.Getenv("QM_GOVERNOR_TEST_SUBPROCESS") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type govProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	cfg    watchdog.ConfigFile
	config string
}

func startGovernor(t *testing.T, stateDir string) *govProc {
	t.Helper()
	cmd := exec.Command(os.Args[0],
		"-state-dir", stateDir,
		"-addr", "127.0.0.1:0",
		"-guard-ttl", "2s",
		"-watch-stdin",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.Env = append(os.Environ(), "QM_GOVERNOR_TEST_SUBPROCESS=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(stateDir, "governor.json")
	deadline := time.Now().Add(8 * time.Second)
	for {
		cfg, err := watchdog.ReadConfigFile(configPath)
		if err == nil && cfg.URL != "" && cfg.Token != "" {
			p := &govProc{cmd: cmd, stdin: stdin, cfg: cfg, config: configPath}
			t.Cleanup(func() { p.stop(true) })
			return p
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("governor did not write config. output:\n%s", output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (p *govProc) stop(graceful bool) {
	if p == nil || p.cmd == nil {
		return
	}
	if graceful {
		_ = p.stdin.Close()
		done := make(chan struct{})
		go func() {
			_ = p.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
			<-done
		}
	} else {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	}
	p.cmd = nil
}

func sharedEnvelope() governor.Envelope {
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.Network.Enabled = true
	return env
}

func TestGovernorProcessPersistenceAndFailClosedLeases(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "governor-state")
	daemonStateDir := filepath.Join(t.TempDir(), "daemon-state")
	if err := os.MkdirAll(daemonStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p1 := startGovernor(t, stateDir)

	// Config is 0600 and never contains the native approval token.
	cfgRaw, err := os.ReadFile(p1.config)
	if err != nil {
		t.Fatal(err)
	}
	nativePath := filepath.Join(stateDir, "native-approval.token")
	nativeRaw, err := os.ReadFile(nativePath)
	if err != nil {
		t.Fatal(err)
	}
	nativeToken := strings.TrimSpace(string(nativeRaw))
	if len(nativeToken) != 64 {
		t.Fatalf("native token len = %d", len(nativeToken))
	}
	if strings.Contains(string(cfgRaw), nativeToken) {
		t.Fatal("governor config leaked native approval token")
	}
	if st, err := os.Stat(nativePath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("native token mode = %v err=%v", st.Mode().Perm(), err)
	}
	if _, err := os.Stat(filepath.Join(daemonStateDir, "native-approval.token")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("governor wrote native token into daemon state dir")
	}

	client, err := watchdog.NewClient(watchdog.ClientConfig{URL: p1.cfg.URL, Token: p1.cfg.Token})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if env := client.Envelope(); env.SharedMode {
		t.Fatalf("fresh governor envelope = %+v", env)
	}
	if _, err := client.UpdateUI(sharedEnvelope()); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("UI Shared enable err = %v", err)
	}
	if _, err := client.UpdateNative(sharedEnvelope(), "wrong"); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("wrong native token err = %v", err)
	}
	updated, err := client.UpdateNative(sharedEnvelope(), nativeToken)
	if err != nil || !updated.SharedMode {
		t.Fatalf("native Shared enable = %+v err=%v", updated, err)
	}
	envPath := filepath.Join(stateDir, "envelope.json")
	if st, err := os.Stat(envPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("governor envelope file mode = %v err=%v", st.Mode().Perm(), err)
	}

	guards := governor.GuardState{IdleKnown: true, IdleFor: 10 * time.Minute, PowerKnown: true}
	if err := client.ReportGuards(guards); err != nil {
		t.Fatal(err)
	}
	lease, err := client.GrantLease(time.Now())
	if err != nil || lease.ID == "" {
		t.Fatalf("lease grant = %+v err=%v", lease, err)
	}

	// Restart the watchdog process: persisted envelope survives, old leases
	// do not, and the old API token is no longer valid.
	p1.stop(true)
	if _, err := os.Stat(p1.config); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("governor shutdown left stale config")
	}
	p2 := startGovernor(t, stateDir)
	if p2.cfg.Token == p1.cfg.Token {
		t.Fatal("restarted governor reused old API token")
	}
	oldClient, err := watchdog.NewClient(watchdog.ClientConfig{URL: p2.cfg.URL, Token: p1.cfg.Token})
	if err == nil {
		oldClient.Close()
		t.Fatal("restarted governor accepted old API token")
	}
	client2, err := watchdog.NewClient(watchdog.ClientConfig{URL: p2.cfg.URL, Token: p2.cfg.Token})
	if err != nil {
		t.Fatal(err)
	}
	defer client2.Close()
	env, err := client2.FetchEnvelope()
	if err != nil || !env.SharedMode || !env.Resources.Network.Enabled {
		t.Fatalf("restarted envelope = %+v err=%v", env, err)
	}
	// The native approval token persists across watchdog restarts so the OS
	// dialog path still matches what the Tauri shell reads.
	nativeRaw2, err := os.ReadFile(nativePath)
	if err != nil || strings.TrimSpace(string(nativeRaw2)) != nativeToken {
		t.Fatalf("native token changed across restart: %q err=%v", nativeRaw2, err)
	}
	// Old lease ID is gone after restart.
	if _, err := client2.RenewLease(lease.ID, time.Now()); err == nil {
		t.Fatal("old lease survived governor restart")
	}
	// Native token persisted across restart so the OS dialog path still works.
	client2.ReportGuards(guards)
	if _, err := client2.GrantLease(time.Now()); err != nil {
		t.Fatalf("grant after restart: %v", err)
	}

	// Killing the watchdog makes the daemon client fail closed immediately.
	p2.stop(false)
	if _, err := client2.FetchEnvelope(); !errors.Is(err, governor.ErrGovernorUnavailable) {
		t.Fatalf("fetch after kill err = %v", err)
	}
	if _, err := client2.RenewLease(lease.ID, time.Now()); err == nil {
		t.Fatal("renew succeeded after governor kill")
	}
}
