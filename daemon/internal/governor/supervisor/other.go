//go:build !linux && !windows && !darwin

package supervisor

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Config uses io.Writer fields; see command.go. On platforms without a
// native supervisor adapter (anything other than Linux, Windows or macOS) it
// reports the adapter as unavailable and launches directly.
func Start(cfg Config) (*Handle, error) {
	if len(cfg.Command) == 0 {
		return nil, errors.New("supervisor: empty command")
	}
	bin := cfg.Command[0]
	if !filepath.IsAbs(bin) {
		if p, err := exec.LookPath(bin); err == nil {
			bin = p
		}
	}
	memBytes := cfg.MemoryBytes
	if memBytes == 0 && cfg.MemoryMiB > 0 {
		memBytes = cfg.MemoryMiB << 20
	}
	memMiB := cfg.MemoryMiB
	if memMiB == 0 && memBytes > 0 {
		memMiB = memBytes >> 20
	}
	rep := FinalizeReport(Report{
		Platform:         runtime.GOOS,
		Layers:           []Layer{{Name: "platform", Status: StatusUnavailable, Reason: "OS supervisor adapter is not implemented on this system"}},
		CPULimitPct:      cfg.CPUPct,
		MemoryLimitMiB:   memMiB,
		MemoryLimitBytes: memBytes,
		TasksMax:         cfg.TasksMax,
		BindPort:         cfg.BindPort,
		ConnectPorts:     append([]uint16(nil), cfg.ConnectPorts...),
		GPU:              cfg.GPU,
		Supervised:       true,
	})
	rawReport, _ := json.Marshal(rep)
	env := cfg.Env
	if env == nil {
		env = os.Environ()
	}
	filtered := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "QUILTMESH_SANDBOX_REPORT=") {
			filtered = append(filtered, kv)
		}
	}
	env = append(filtered, "QUILTMESH_SANDBOX_REPORT="+string(rawReport))
	cmd := exec.Command(bin, cfg.Command[1:]...)
	cmd.Env = env
	cmd.Stdout = cfg.Stdout
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	cmd.Stderr = cfg.Stderr
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	h := &Handle{
		cmd:    cmd,
		stdin:  stdin,
		report: rep,
		done:   make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		h.mu.Lock()
		h.waitErr = err
		h.mu.Unlock()
		close(h.done)
	}()
	return h, nil
}

// Handle mirrors the Linux handle API on other platforms.
type Handle struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    interface{ Close() error }
	report   Report
	done     chan struct{}
	waitErr  error
	stopOnce sync.Once
}

func (h *Handle) Report() Report {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.report
}
func (h *Handle) Done() <-chan struct{} { return h.done }
func (h *Handle) Err() error {
	<-h.done
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.waitErr
}
func (h *Handle) Stop(timeout time.Duration) {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		if h.stdin != nil {
			_ = h.stdin.Close()
		}
		if h.cmd != nil && h.cmd.Process != nil {
			_ = h.cmd.Process.Kill()
		}
		select {
		case <-h.done:
		case <-time.After(timeout):
		}
	})
}

// UpdateLimits has no OS cgroup adapter on this platform; it updates the
// metadata-only report so status reflects the requested envelope limits.
func (h *Handle) UpdateLimits(limits Limits) error {
	if h == nil {
		return errors.New("supervisor: nil handle")
	}
	h.mu.Lock()
	h.report.CPULimitPct = limits.CPUPct
	h.report.MemoryLimitBytes = limits.MemoryBytes
	h.report.MemoryLimitMiB = limits.MemoryBytes >> 20
	if limits.TasksMax > 0 {
		h.report.TasksMax = limits.TasksMax
	}
	h.report = FinalizeReport(h.report)
	h.mu.Unlock()
	return nil
}

// ExecInner is supported only on Linux.
func ExecInner(args []string) int {
	_, _ = os.Stderr.WriteString("sandbox-exec is only supported on Linux\n")
	return 2
}

// KillLocalScopePeers is a no-op outside Linux.
func KillLocalScopePeers() {}
