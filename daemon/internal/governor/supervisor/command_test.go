//go:build linux

package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestBuildConfigDerivesSandboxPolicy(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	govCfg := filepath.Join(dir, "governor", "governor.json")
	env := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + dir,
		"QUILTMESH_GOVERNOR_CONFIG=" + govCfg,
		"QUILTMESH_TRUST_ROOTS=" + filepath.Join(dir, "roots", "trust.json"),
	}
	// Use a real executable as the resolved binary path; /bin/sh is present
	// on every Linux test host (unit tests also run on non-Linux where the
	// path is irrelevant to BuildConfig).
	bin := "/bin/sh"
	if _, err := os.Stat(bin); err != nil {
		bin = os.Args[0]
	}
	command := []string{
		bin,
		"-state-dir", stateDir,
		"-addr", "127.0.0.1:0",
		"-tracker", "http://tracker.example:9999",
		"-requests-url", "http://127.0.0.1:8788",
		"-llama-server", "/opt/llama/bin/llama-server",
		"-sidecar", "/opt/qm/bin/qm-transfer",
		"-gpu",
		"-watch-stdin",
	}
	cfg, err := BuildConfig(command, env, LaunchOptions{
		CPUPct:            10,
		MemoryMiB:         512,
		TasksMax:          128,
		ExtraConnectPorts: []uint16{8443},
		ExtraReadOnly:     []string{"/opt/extra-ro"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BindPort == 0 {
		t.Fatal("bind port was not allocated")
	}
	joined := strings.Join(cfg.Command, " ")
	wantAddr := "127.0.0.1:" + itoa(int(cfg.BindPort))
	if !strings.Contains(joined, wantAddr) || strings.Contains(joined, "127.0.0.1:0") {
		t.Fatalf("rewritten command = %v, want addr %s", cfg.Command, wantAddr)
	}
	if !cfg.GPU {
		t.Fatal("gpu flag not derived")
	}
	if cfg.DaemonStateDir != stateDir {
		t.Fatalf("state dir = %q, want %q", cfg.DaemonStateDir, stateDir)
	}
	if cfg.LocalExecutorPath != "/opt/llama/bin/llama-server" {
		t.Fatalf("local executor path = %q", cfg.LocalExecutorPath)
	}
	wantPorts := []uint16{443, 8788, 8443, 9999}
	sortPorts(wantPorts)
	if !reflect.DeepEqual(cfg.ConnectPorts, wantPorts) {
		t.Fatalf("connect ports = %v, want %v", cfg.ConnectPorts, wantPorts)
	}
	ro := map[string]bool{}
	for _, p := range cfg.ExtraReadOnly {
		ro[p] = true
	}
	for _, want := range []string{"/opt/llama/bin", "/opt/qm/bin", "/opt/extra-ro", filepath.Dir(bin), filepath.Dir(filepath.Join(dir, "roots", "trust.json"))} {
		if !ro[want] {
			t.Errorf("read-only path %q missing from %v", want, cfg.ExtraReadOnly)
		}
	}
	// The governor config file itself is a read-only file rule, not a whole
	// directory (the governor state dir also holds the native token).
	if !reflect.DeepEqual(cfg.ExtraROFiles, []string{govCfg}) {
		t.Fatalf("extra RO files = %v, want [%s]", cfg.ExtraROFiles, govCfg)
	}
	// macOS Seatbelt may exec only binaries from the daemon/executor dirs.
	exec := map[string]bool{}
	for _, p := range cfg.ExecDirs {
		exec[p] = true
	}
	for _, want := range []string{filepath.Dir(bin), "/opt/llama/bin", "/opt/qm/bin"} {
		if !exec[want] {
			t.Errorf("exec dir %q missing from %v", want, cfg.ExecDirs)
		}
	}
	for _, unexpected := range []string{"/opt/extra-ro"} {
		if exec[unexpected] {
			t.Errorf("read-only data dir %q should not be an exec dir: %v", unexpected, cfg.ExecDirs)
		}
	}
}

func TestBuildConfigFixedPortAndNoAddr(t *testing.T) {
	stateDir := t.TempDir()
	env := []string{"QUILTMESH_STATE_DIR=" + stateDir}
	online := []string{"/bin/sh", "-addr=127.0.0.1:18765", "-gpu=false"}
	cfg, err := BuildConfig(online, env, LaunchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BindPort != 18765 || cfg.GPU {
		t.Fatalf("fixed config bind=%d gpu=%v", cfg.BindPort, cfg.GPU)
	}
	if !strings.Contains(strings.Join(cfg.Command, " "), "-addr=127.0.0.1:18765") {
		t.Fatalf("fixed addr rewritten: %v", cfg.Command)
	}
	noAddr := []string{"/bin/sh", "-state-dir", stateDir}
	cfg2, err := BuildConfig(noAddr, env, LaunchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.BindPort == 0 {
		t.Fatal("missing addr did not allocate a port")
	}
	if !strings.Contains(strings.Join(cfg2.Command, " "), "-addr 127.0.0.1:"+itoa(int(cfg2.BindPort))) {
		t.Fatalf("missing addr not appended/rewritten: %v", cfg2.Command)
	}
	if cfg2.DaemonStateDir == "" || filepath.Base(cfg2.DaemonStateDir) != filepath.Base(stateDir) {
		t.Fatalf("state dir = %q", cfg2.DaemonStateDir)
	}
}

func TestBuildConfigErrors(t *testing.T) {
	if _, err := BuildConfig(nil, nil, LaunchOptions{}); err == nil {
		t.Fatal("empty command accepted")
	}
	if _, err := BuildConfig([]string{"/bin/sh", "-addr", "bad-addr"}, nil, LaunchOptions{}); err == nil {
		t.Fatal("bad addr accepted")
	}
	if _, err := BuildConfig([]string{"/bin/sh", "-addr", "127.0.0.1:70000"}, nil, LaunchOptions{}); err == nil {
		t.Fatal("bad port accepted")
	}
}

func TestCgroupProbeUnavailableAndReason(t *testing.T) {
	_, reason, ok := cgroupProbe(func(string) (string, error) { return "", errors.New("missing") }, nil)
	if ok || reason == "" {
		t.Fatalf("missing systemd-run probe ok=%v reason=%q", ok, reason)
	}
	_, reason, ok = cgroupProbe(func(string) (string, error) { return "/usr/bin/systemd-run", nil }, func(string) error { return errors.New("bus down") })
	if ok || !strings.Contains(reason, "bus down") {
		t.Fatalf("failed probe ok=%v reason=%q", ok, reason)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func sortPorts(p []uint16) {
	for i := 1; i < len(p); i++ {
		for j := i; j > 0 && p[j] < p[j-1]; j-- {
			p[j], p[j-1] = p[j-1], p[j]
		}
	}
}

// A chain donor's Skippy child runs inside the daemon's sandbox, so the daemon
// needs its ports and may run its files.
func TestBuildConfigOpensChainDonorPaths(t *testing.T) {
	command := []string{"/bin/sh", "-state-dir", t.TempDir(), "-addr", "127.0.0.1:18765",
		"-skippy", "/opt/skippy/bin/skippy", "-skippy-runtime=/opt/skippy/runtimes",
		"-skippy-gpu-runtime=/opt/skippy/gpu-runtimes", "-chain-draft", "-chain-port-base", "7300"}
	cfg, err := BuildConfig(command, nil, LaunchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []uint16{7300, 7301, 7302} {
		if !slices.Contains(cfg.ExtraBindPorts, p) || !slices.Contains(cfg.ConnectPorts, p) {
			t.Errorf("port %d: bind %v connect %v", p, cfg.ExtraBindPorts, cfg.ConnectPorts)
		}
	}
	for _, d := range []string{"/opt/skippy/bin", "/opt/skippy/runtimes", "/opt/skippy/gpu-runtimes"} {
		if !slices.Contains(cfg.ExtraReadOnly, d) || !slices.Contains(cfg.ExecDirs, d) {
			t.Errorf("dir %s: read %v exec %v", d, cfg.ExtraReadOnly, cfg.ExecDirs)
		}
	}
}

func TestBuildConfigRefusesABadChainPort(t *testing.T) {
	for _, port := range []string{"80", "65534", "x"} {
		command := []string{"/bin/sh", "-state-dir", t.TempDir(), "-addr", "127.0.0.1:18765", "-chain-port-base", port}
		if _, err := BuildConfig(command, nil, LaunchOptions{}); err == nil {
			t.Errorf("port base %s accepted", port)
		}
	}
}
