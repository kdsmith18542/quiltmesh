//go:build darwin

package supervisor

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func stageSeatbeltPolicyFor(spec StageHelperSpec) stageSeatbeltPolicy {
	return stageSeatbeltPolicy{
		Executors:     darwinPathVariants([]string{spec.Executor}),
		ReadOnlyDirs:  darwinPathVariants(spec.ReadOnlyDirs),
		ReadOnlyFiles: darwinPathVariants(spec.ReadOnlyFiles),
		GPU:           spec.AllowGPU,
	}
}

// StartStageHelper launches qm-stage-exec under its own Seatbelt profile via
// sandbox-exec: no network, no writes, no fork, read-only access to the
// stage files and runtime directory. The helper's stdin and stdout are one
// end of a Unix socketpair; the other end is returned as Stdin == Stdout.
// It fails if the caller is already sandboxed (Seatbelt cannot nest); the
// governor broker launches helpers for a supervised daemon.
func StartStageHelper(spec StageHelperSpec) (*StageHelper, error) {
	spec, err := validateStageHelperSpec(spec)
	if err != nil {
		return nil, err
	}
	if !darwinExecutable(darwinSandboxExec) {
		return nil, fmt.Errorf("%w: sandbox-exec not found", ErrStageSandboxUnavailable)
	}
	profile := BuildStageSeatbeltProfile(stageSeatbeltPolicyFor(spec))
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, fmt.Errorf("stage helper socketpair: %w", err)
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	child := os.NewFile(uintptr(fds[0]), "stage-helper-child")
	parent := os.NewFile(uintptr(fds[1]), "stage-helper-parent")
	argv := append([]string{"-p", profile, spec.Executor}, spec.Args...)
	cmd := exec.Command(darwinSandboxExec, argv...)
	cmd.Env = spec.Env
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	cmd.Dir = filepath.Dir(spec.Executor)
	cmd.Stdin = child
	cmd.Stdout = child
	if spec.Stderr != nil {
		cmd.Stderr = spec.Stderr
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = child.Close()
		_ = parent.Close()
		return nil, fmt.Errorf("%w: start: %v", ErrStageSandboxUnavailable, err)
	}
	_ = child.Close()
	pid := cmd.Process.Pid
	h := &StageHelper{Stdin: parent, Stdout: parent, pid: pid, done: make(chan struct{})}
	h.killFn = func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
	}
	go func() {
		_ = cmd.Wait()
		if cmd.ProcessState != nil {
			h.exitCode = cmd.ProcessState.ExitCode()
		}
		close(h.done)
	}()
	return h, nil
}

// VerifyStageConfinement is called by qm-stage-exec -sandbox on macOS. The
// parent applies Seatbelt before exec, so the helper checks the effect: a
// loopback TCP listen must be refused. An unconfined helper exits instead of
// serving.
func VerifyStageConfinement() error {
	if ln, err := net.Listen("tcp", "127.0.0.1:0"); err == nil {
		_ = ln.Close()
		return fmt.Errorf("%w: helper is not network-confined", ErrStageSandboxUnavailable)
	}
	if f, err := os.CreateTemp("", "qm-stage-probe-*"); err == nil {
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		return fmt.Errorf("%w: helper can write temporary files", ErrStageSandboxUnavailable)
	}
	return nil
}
