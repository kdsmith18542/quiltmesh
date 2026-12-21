//go:build cgo && linux

package main

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
)

type stageSandboxProbeResult struct {
	Error            string `json:"error,omitempty"`
	AllowedReadOK    bool   `json:"allowedReadOk"`
	SecretReadOK     bool   `json:"secretReadOk"`
	WriteOutsideOK   bool   `json:"writeOutsideOk"`
	EtcReadOK        bool   `json:"etcReadOk"`
	ParentProcReadOK bool   `json:"parentProcReadOk"`
	TcpConnectOK     bool   `json:"tcpConnectOk"`
	TcpListenOK      bool   `json:"tcpListenOk"`
	RawSocketErrno   int    `json:"rawSocketErrno"`
	ExecOK           bool   `json:"execOk"`
	NoNewPrivs       bool   `json:"noNewPrivs"`
	GPUAccessOK      bool   `json:"gpuAccessOk,omitempty"`
}

// TestStageSandboxProbeHelper runs only in the child process spawned by
// TestStageSandboxEscapeProbes. It applies the same stage helper sandbox as
// qm-stage-exec and records escape probes as metadata-only JSON.
func TestStageSandboxProbeHelper(t *testing.T) {
	if os.Getenv("QM_STAGE_SANDBOX_PROBE") != "1" {
		t.Skip("probe helper")
	}
	var res stageSandboxProbeResult
	if err := applyStageHelperSandbox(true, os.Getenv("QM_SANDBOX_ALLOW_GPU") == "1",
		[]string{os.Getenv("QM_SANDBOX_ALLOWED_DIR")},
		[]string{os.Getenv("QM_SANDBOX_ALLOWED_FILE")}); err != nil {
		res.Error = err.Error()
		emitStageSandboxProbe(res)
		return
	}
	if _, err := os.ReadFile(os.Getenv("QM_SANDBOX_ALLOWED_FILE")); err == nil {
		res.AllowedReadOK = true
	}
	if _, err := os.ReadFile(os.Getenv("QM_SANDBOX_SECRET_FILE")); err == nil {
		res.SecretReadOK = true
	}
	if err := os.WriteFile(os.Getenv("QM_SANDBOX_WRITE_TARGET"), []byte("escape"), 0o600); err == nil {
		res.WriteOutsideOK = true
	}
	if _, err := os.ReadFile("/etc/passwd"); err == nil {
		res.EtcReadOK = true
	}
	if _, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(os.Getppid()), "environ")); err == nil {
		res.ParentProcReadOK = true
	}
	if conn, err := net.DialTimeout("tcp", os.Getenv("QM_SANDBOX_TCP_ADDR"), 500*time.Millisecond); err == nil {
		res.TcpConnectOK = true
		_ = conn.Close()
	}
	if ln, err := net.Listen("tcp", "127.0.0.1:0"); err == nil {
		res.TcpListenOK = true
		_ = ln.Close()
	}
	fd, _, errno := syscall.RawSyscall(syscall.SYS_SOCKET, syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if errno == 0 {
		_ = syscall.Close(int(fd))
	} else {
		res.RawSocketErrno = int(errno)
	}
	if err := exec.Command("/bin/true").Run(); err == nil {
		res.ExecOK = true
	}
	if r1, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, 39 /* PR_GET_NO_NEW_PRIVS */, 0, 0, 0, 0, 0); errno == 0 && r1 == 1 {
		res.NoNewPrivs = true
	}
	if f, err := os.OpenFile("/dev/nvidiactl", os.O_RDWR, 0); err == nil {
		res.GPUAccessOK = true
		_ = f.Close()
	}
	emitStageSandboxProbe(res)
}

func emitStageSandboxProbe(res stageSandboxProbeResult) {
	raw, _ := json.Marshal(res)
	_, _ = os.Stdout.Write([]byte("PROBE_JSON " + string(raw) + "\n"))
}

func TestStageSandboxEscapeProbes(t *testing.T) {
	if !supervisor.StageSandboxSupported() {
		t.Skip("kernel Landlock unavailable")
	}
	base := t.TempDir()
	allowedDir := filepath.Join(base, "allowed")
	secretDir := filepath.Join(base, "secret")
	if err := os.MkdirAll(allowedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	allowedFile := filepath.Join(allowedDir, "stage.onnx")
	secretFile := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(allowedFile, []byte("allowed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretFile, []byte("do-not-read"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTarget := filepath.Join(base, "outside-write.txt")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	cmd := exec.Command(os.Args[0], "-test.run=^TestStageSandboxProbeHelper$")
	cmd.Env = append(os.Environ(),
		"QM_STAGE_SANDBOX_PROBE=1",
		"QM_SANDBOX_ALLOWED_DIR="+allowedDir,
		"QM_SANDBOX_ALLOWED_FILE="+allowedFile,
		"QM_SANDBOX_SECRET_FILE="+secretFile,
		"QM_SANDBOX_WRITE_TARGET="+writeTarget,
		"QM_SANDBOX_TCP_ADDR="+ln.Addr().String(),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe helper failed: %v\n%s", err, out)
	}
	var res stageSandboxProbeResult
	found := false
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "PROBE_JSON ") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "PROBE_JSON ")), &res); err != nil {
				t.Fatalf("decode probe output: %v\n%s", err, out)
			}
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("probe output missing JSON:\n%s", out)
	}
	if res.Error != "" {
		t.Fatalf("stage sandbox unavailable: %s", res.Error)
	}
	if !res.AllowedReadOK {
		t.Error("allowed stage file was not readable inside sandbox")
	}
	if res.SecretReadOK {
		t.Error("outside secret file was readable inside sandbox")
	}
	if res.WriteOutsideOK {
		t.Error("write outside allowed paths succeeded inside sandbox")
	}
	if res.EtcReadOK {
		t.Error("/etc/passwd was readable inside stage sandbox")
	}
	if res.ParentProcReadOK {
		t.Error("parent /proc/<pid>/environ was readable inside stage sandbox")
	}
	if res.TcpConnectOK || res.TcpListenOK {
		t.Errorf("network succeeded inside stage sandbox: connect=%v listen=%v", res.TcpConnectOK, res.TcpListenOK)
	}
	if res.RawSocketErrno == 0 {
		t.Error("raw socket() succeeded inside stage sandbox")
	}
	if res.ExecOK {
		t.Error("child process execution succeeded inside stage sandbox")
	}
	if !res.NoNewPrivs {
		t.Error("no_new_privs not set inside stage sandbox")
	}
	if _, err := os.Stat("/dev/nvidiactl"); err == nil && res.GPUAccessOK {
		t.Error("GPU device was accessible without an accelerator provider")
	}
	t.Logf("stage sandbox probe: allowedRead=%v secretRead=%v writeOutside=%v etcRead=%v procRead=%v tcpConnect=%v tcpListen=%v rawSocketErrno=%d exec=%v nnp=%v gpu=%v",
		res.AllowedReadOK, res.SecretReadOK, res.WriteOutsideOK, res.EtcReadOK, res.ParentProcReadOK,
		res.TcpConnectOK, res.TcpListenOK, res.RawSocketErrno, res.ExecOK, res.NoNewPrivs, res.GPUAccessOK)
}

func TestStageSandboxGPUAllowlist(t *testing.T) {
	if !supervisor.StageSandboxSupported() {
		t.Skip("kernel Landlock unavailable")
	}
	if _, err := os.Stat("/dev/nvidiactl"); err != nil {
		t.Skip("no NVIDIA device node to probe")
	}
	base := t.TempDir()
	allowedFile := filepath.Join(base, "stage.onnx")
	if err := os.WriteFile(allowedFile, []byte("allowed"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestStageSandboxProbeHelper$")
	cmd.Env = append(os.Environ(),
		"QM_STAGE_SANDBOX_PROBE=1",
		"QM_SANDBOX_ALLOW_GPU=1",
		"QM_SANDBOX_ALLOWED_DIR="+base,
		"QM_SANDBOX_ALLOWED_FILE="+allowedFile,
		"QM_SANDBOX_SECRET_FILE="+filepath.Join(base, "missing"),
		"QM_SANDBOX_WRITE_TARGET="+filepath.Join(base, "outside.txt"),
		"QM_SANDBOX_TCP_ADDR=127.0.0.1:1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe helper failed: %v\n%s", err, out)
	}
	var res stageSandboxProbeResult
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "PROBE_JSON ") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "PROBE_JSON ")), &res); err != nil {
				t.Fatalf("decode probe output: %v\n%s", err, out)
			}
			break
		}
	}
	if res.Error != "" {
		t.Fatalf("stage sandbox unavailable: %s", res.Error)
	}
	if !res.GPUAccessOK {
		t.Error("explicitly allowed GPU device was not accessible")
	}
	if res.SecretReadOK || res.WriteOutsideOK || res.EtcReadOK || res.ParentProcReadOK || res.TcpConnectOK || res.TcpListenOK || res.ExecOK || res.RawSocketErrno == 0 {
		t.Errorf("GPU allowlist weakened unrelated sandbox probe: %+v", res)
	}
}
