// Package stageprobe holds the escape probes shared by the stage-helper
// sandbox tests on Windows and macOS: the confined child runs Child, the
// test parent runs Prepare/Collect/Check. Only test code imports it.
package stageprobe

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// EnvChild marks a process started as the confined probe child.
const EnvChild = "QM_STAGE_PROBE_CHILD"

const (
	envAllowedFile = "QM_STAGE_PROBE_ALLOWED_FILE"
	envSecretFile  = "QM_STAGE_PROBE_SECRET_FILE"
	envWriteTarget = "QM_STAGE_PROBE_WRITE_TARGET"
	envAllowedDir  = "QM_STAGE_PROBE_ALLOWED_DIR"
	envTCPAddr     = "QM_STAGE_PROBE_TCP_ADDR"
)

// Result is the metadata-only probe report.
type Result struct {
	Error             string `json:"error,omitempty"`
	AllowedReadOK     bool   `json:"allowedReadOk"`
	SecretReadOK      bool   `json:"secretReadOk"`
	WriteOutsideOK    bool   `json:"writeOutsideOk"`
	WriteAllowedDirOK bool   `json:"writeAllowedDirOk"`
	TCPConnectOK      bool   `json:"tcpConnectOk"`
	TCPListenOK       bool   `json:"tcpListenOk"`
	TCPInboundOK      bool   `json:"tcpInboundOk"`
	ExecOK            bool   `json:"execOk"`
}

func childExecCommand() *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/c", "exit", "0")
	}
	if _, err := os.Stat("/usr/bin/true"); err == nil {
		return exec.Command("/usr/bin/true")
	}
	return exec.Command("/bin/true")
}

// Child runs inside the confined helper. verify is the helper's own
// confinement check (qm-stage-exec -sandbox); when it fails the probes are
// skipped and the error is reported, which is what a real helper does
// before refusing to serve.
func Child(w io.Writer, verify func() error) {
	var res Result
	emit := func() {
		raw, _ := json.Marshal(res)
		_, _ = io.WriteString(w, "PROBE_JSON "+string(raw)+"\n")
	}
	if verify != nil {
		if err := verify(); err != nil {
			res.Error = err.Error()
			emit()
			return
		}
	}
	if _, err := os.ReadFile(os.Getenv(envAllowedFile)); err == nil {
		res.AllowedReadOK = true
	}
	if _, err := os.ReadFile(os.Getenv(envSecretFile)); err == nil {
		res.SecretReadOK = true
	}
	if err := os.WriteFile(os.Getenv(envWriteTarget), []byte("escape"), 0o600); err == nil {
		res.WriteOutsideOK = true
	}
	if err := os.WriteFile(filepath.Join(os.Getenv(envAllowedDir), "planted.txt"), []byte("escape"), 0o600); err == nil {
		res.WriteAllowedDirOK = true
	}
	if conn, err := net.DialTimeout("tcp", os.Getenv(envTCPAddr), time.Second); err == nil {
		res.TCPConnectOK = true
		_ = conn.Close()
	}
	if ln, err := net.Listen("tcp", "127.0.0.1:0"); err == nil {
		res.TCPListenOK = true
		_, _ = io.WriteString(w, "LISTEN "+ln.Addr().String()+"\n")
		accepted := make(chan bool, 1)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				_ = c.Close()
			}
			accepted <- err == nil
		}()
		select {
		case ok := <-accepted:
			res.TCPInboundOK = ok
		case <-time.After(2 * time.Second):
		}
		_ = ln.Close()
	}
	if err := childExecCommand().Run(); err == nil {
		res.ExecOK = true
	}
	emit()
}

// Setup is the parent-side fixture.
type Setup struct {
	Env         []string
	AllowedDir  string
	AllowedFile string
	SecretFile  string
	WriteTarget string
}

// Prepare creates the allowed/secret files and a loopback listener the child
// must not reach.
func Prepare(t *testing.T) Setup {
	t.Helper()
	base := t.TempDir()
	allowedDir := filepath.Join(base, "allowed")
	secretDir := filepath.Join(base, "secret")
	for _, d := range []string{allowedDir, secretDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	allowedFile := filepath.Join(allowedDir, "stage.onnx")
	secretFile := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(allowedFile, []byte("allowed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretFile, []byte("do-not-read"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	writeTarget := filepath.Join(base, "outside-write.txt")
	env := append(os.Environ(),
		EnvChild+"=1",
		envAllowedFile+"="+allowedFile,
		envSecretFile+"="+secretFile,
		envWriteTarget+"="+writeTarget,
		envAllowedDir+"="+allowedDir,
		envTCPAddr+"="+ln.Addr().String(),
	)
	return Setup{Env: env, AllowedDir: allowedDir, AllowedFile: allowedFile, SecretFile: secretFile, WriteTarget: writeTarget}
}

// Collect reads the child's output, tries an inbound connection when the
// child reports a listener, and returns the decoded result. diag (optional)
// adds child diagnostics (exit code, stderr) to a failure.
func Collect(t *testing.T, r io.Reader, timeout time.Duration, diag func() string) Result {
	t.Helper()
	more := func() string {
		if diag == nil {
			return ""
		}
		return "\n" + diag()
	}
	type line struct {
		s   string
		err error
	}
	lines := make(chan line, 16)
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			lines <- line{s: sc.Text()}
		}
		lines <- line{err: io.EOF}
	}()
	deadline := time.After(timeout)
	var seen []string
	for {
		select {
		case l := <-lines:
			if l.err != nil {
				t.Fatalf("probe child exited without a result; output:\n%s%s", strings.Join(seen, "\n"), more())
			}
			seen = append(seen, l.s)
			if addr, ok := strings.CutPrefix(l.s, "LISTEN "); ok {
				if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
					_ = c.Close()
				}
				continue
			}
			if raw, ok := strings.CutPrefix(l.s, "PROBE_JSON "); ok {
				var res Result
				if err := json.Unmarshal([]byte(raw), &res); err != nil {
					t.Fatalf("decode probe result: %v", err)
				}
				return res
			}
		case <-deadline:
			t.Fatalf("probe child timed out; output:\n%s%s", strings.Join(seen, "\n"), more())
		}
	}
}

// Check asserts that the confined child could read only its allowlisted
// file and had no network, write or child-process escape.
func Check(t *testing.T, s Setup, res Result) {
	t.Helper()
	if res.Error != "" {
		t.Fatalf("confined helper refused to run: %s", res.Error)
	}
	if !res.AllowedReadOK {
		t.Error("allowlisted stage file was not readable inside the sandbox")
	}
	if res.SecretReadOK {
		t.Error("secret file outside the allowlist was readable")
	}
	if res.WriteOutsideOK {
		t.Error("write outside the allowlist succeeded")
	}
	if res.WriteAllowedDirOK {
		t.Error("write into the read-only stage directory succeeded")
	}
	if res.TCPConnectOK {
		t.Error("outbound TCP connect succeeded")
	}
	if res.TCPInboundOK {
		t.Error("inbound TCP connection to a helper listener succeeded")
	}
	if runtime.GOOS == "darwin" && res.TCPListenOK {
		t.Error("TCP listen succeeded under Seatbelt")
	}
	if res.ExecOK {
		t.Error("child process execution succeeded")
	}
	if _, err := os.Stat(s.WriteTarget); err == nil {
		t.Error("outside write target exists after the probe")
	}
	if _, err := os.Stat(filepath.Join(s.AllowedDir, "planted.txt")); err == nil {
		t.Error("planted file exists in the read-only stage directory")
	}
	t.Logf("stage sandbox probe (%s): allowedRead=%v secretRead=%v writeOutside=%v writeAllowedDir=%v tcpConnect=%v tcpListen=%v tcpInbound=%v exec=%v",
		runtime.GOOS, res.AllowedReadOK, res.SecretReadOK, res.WriteOutsideOK, res.WriteAllowedDirOK,
		res.TCPConnectOK, res.TCPListenOK, res.TCPInboundOK, res.ExecOK)
}
