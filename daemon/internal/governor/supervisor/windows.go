//go:build windows

package supervisor

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows adapter: Job Object resource limits (CPU hard rate, job memory
// limit, kill-on-close, no breakaway, UI restrictions), a completion-port
// memory-limit watchdog, and an honest report. AppContainer isolation is not
// enabled yet because it blocks the daemon's loopback HTTP API; the daemon
// API must move to a named pipe before AppContainer can be turned on (S5,
// 11 §10). Job Object alone does not isolate filesystem/network access, so
// the isolation layer is reported unavailable/degraded.

const (
	windowsJobCpuRateEnable  = 0x1
	windowsJobCpuRateHardCap = 0x4
	// JOBOBJECT_MSG_* completion-port messages (winnt.h).
	jobMsgProcessMemoryLimit = 9
	jobMsgJobMemoryLimit     = 10
	jobWatchStop             = 0xFFFFFFFF
)

var windowsUILimitAll = uint32(
	windows.JOB_OBJECT_UILIMIT_HANDLES |
		windows.JOB_OBJECT_UILIMIT_READCLIPBOARD |
		windows.JOB_OBJECT_UILIMIT_WRITECLIPBOARD |
		windows.JOB_OBJECT_UILIMIT_SYSTEMPARAMETERS |
		windows.JOB_OBJECT_UILIMIT_DISPLAYSETTINGS |
		windows.JOB_OBJECT_UILIMIT_GLOBALATOMS |
		windows.JOB_OBJECT_UILIMIT_DESKTOP |
		windows.JOB_OBJECT_UILIMIT_EXITWINDOWS,
)

type windowsJobCpuRateControl struct {
	ControlFlags uint32
	CpuRate      uint32
}

type windowsJobCompletionPort struct {
	Key  uintptr
	Port windows.Handle
}

var procNtResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

func resumeSuspendedProcess(h windows.Handle) error {
	r, _, e := procNtResumeProcess.Call(uintptr(h))
	if r != 0 {
		return fmt.Errorf("NtResumeProcess: NTSTATUS 0x%x (%v)", uint32(r), e)
	}
	return nil
}

// windowsJobLimitFlags returns the Job Object limit flags that are always
// set: child processes cannot break away, closing the last job handle kills
// the tree, and unhandled exceptions terminate the process rather than
// hanging. Memory limiting is added when a limit is configured.
func windowsJobLimitFlags(memoryBytes uint64) uint32 {
	flags := uint32(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE |
		windows.JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION)
	if memoryBytes > 0 {
		flags |= windows.JOB_OBJECT_LIMIT_JOB_MEMORY
	}
	return flags
}

// windowsCpuRate converts a percentage of total CPU time (10 = 10% of all
// CPUs) to the Job Object CPU rate value (1/100 of a percent, max 10000).
func windowsCpuRate(pct float64) uint32 {
	if pct <= 0 {
		return 0
	}
	v := math.Round(pct * 100)
	if v < 1 {
		v = 1
	}
	if v > 10000 {
		v = 10000
	}
	return uint32(v)
}

func applyWindowsJobLimits(job windows.Handle, cpuPct float64, memoryBytes uint64) error {
	var ext windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	ext.BasicLimitInformation.LimitFlags = windowsJobLimitFlags(memoryBytes)
	if memoryBytes > 0 {
		if uint64(uintptr(memoryBytes)) != memoryBytes {
			return errors.New("memory limit exceeds addressable range")
		}
		ext.JobMemoryLimit = uintptr(memoryBytes)
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&ext)), uint32(unsafe.Sizeof(ext))); err != nil {
		return fmt.Errorf("extended limits: %w", err)
	}
	if rate := windowsCpuRate(cpuPct); rate > 0 {
		ctrl := windowsJobCpuRateControl{
			ControlFlags: windowsJobCpuRateEnable | windowsJobCpuRateHardCap,
			CpuRate:      rate,
		}
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectCpuRateControlInformation, uintptr(unsafe.Pointer(&ctrl)), uint32(unsafe.Sizeof(ctrl))); err != nil {
			return fmt.Errorf("CPU rate: %w", err)
		}
	}
	return nil
}

func newWindowsJob(cfg Config) (windows.Handle, windows.Handle, chan struct{}, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	fail := func(err error) (windows.Handle, windows.Handle, chan struct{}, error) {
		_ = windows.CloseHandle(job)
		return 0, 0, nil, err
	}
	if err := applyWindowsJobLimits(job, cfg.CPUPct, cfg.MemoryBytes); err != nil {
		return fail(err)
	}
	ui := windows.JOBOBJECT_BASIC_UI_RESTRICTIONS{UIRestrictionsClass: windowsUILimitAll}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectBasicUIRestrictions, uintptr(unsafe.Pointer(&ui)), uint32(unsafe.Sizeof(ui))); err != nil {
		return fail(fmt.Errorf("UI restrictions: %w", err))
	}
	port, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 1)
	if err != nil {
		return fail(fmt.Errorf("completion port: %w", err))
	}
	assoc := windowsJobCompletionPort{Key: 1, Port: port}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectAssociateCompletionPortInformation, uintptr(unsafe.Pointer(&assoc)), uint32(unsafe.Sizeof(assoc))); err != nil {
		_ = windows.CloseHandle(port)
		return fail(fmt.Errorf("completion port association: %w", err))
	}
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		for {
			var msg uint32
			var key uintptr
			var ov *windows.Overlapped
			if err := windows.GetQueuedCompletionStatus(port, &msg, &key, &ov, windows.INFINITE); err != nil {
				return
			}
			if msg == jobWatchStop {
				return
			}
			// A Go process that hits the job memory limit can hang instead of
			// exiting (S5); kill the whole job as soon as Windows reports it.
			if msg == jobMsgJobMemoryLimit || msg == jobMsgProcessMemoryLimit {
				_ = windows.TerminateJobObject(job, 3)
			}
		}
	}()
	return job, port, watchDone, nil
}

func windowsBaseReport(cfg Config, layers []Layer) Report {
	return FinalizeReport(Report{
		Platform:         runtime.GOOS,
		Layers:           layers,
		CPULimitPct:      cfg.CPUPct,
		MemoryLimitMiB:   cfg.MemoryBytes >> 20,
		MemoryLimitBytes: cfg.MemoryBytes,
		Supervised:       true,
	})
}

const windowsIsolationReason = "AppContainer not enabled: daemon API uses loopback TCP and must move to a named pipe first"
const windowsLocalExecutorReason = "Local inference runs inside the capped Job Object until a separate uncapped Local executor job is implemented"

// Handle is a running supervised process on Windows.
type Handle struct {
	mu        sync.Mutex
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	job       windows.Handle
	port      windows.Handle
	watchDone chan struct{}
	report    Report
	done      chan struct{}
	waitErr   error
	stopOnce  sync.Once
}

// Start launches the daemon inside a Job Object with CPU/memory limits when
// the host supports it, and otherwise falls back to a direct launch with an
// honest unavailable report.
func Start(cfg Config) (*Handle, error) {
	var err error
	cfg, err = normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DaemonStateDir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(cfg.DaemonStateDir, 0o700)

	job, port, watchDone, jobErr := newWindowsJob(cfg)
	if jobErr != nil {
		return startWindowsDirect(cfg, jobErr)
	}
	h, err := startWindowsInJob(cfg, job, port, watchDone)
	if err == nil {
		return h, nil
	}
	// The suspended child was already terminated/waited by startWindowsInJob.
	// Tear down the unused job before falling back to a direct launch.
	stopWindowsWatch(port, watchDone)
	_ = windows.CloseHandle(job)
	return startWindowsDirect(cfg, err)
}

func stopWindowsWatch(port windows.Handle, watchDone chan struct{}) {
	if port != 0 {
		_ = windows.PostQueuedCompletionStatus(port, jobWatchStop, 0, nil)
	}
	if watchDone != nil {
		select {
		case <-watchDone:
		case <-time.After(time.Second):
		}
	}
	if port != 0 {
		_ = windows.CloseHandle(port)
	}
}

func newWindowsCmd(cfg Config) (*exec.Cmd, io.WriteCloser, error) {
	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...)
	cmd.Env = cfg.Env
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
		return nil, nil, err
	}
	return cmd, stdin, nil
}

func startWindowsInJob(cfg Config, job, port windows.Handle, watchDone chan struct{}) (*Handle, error) {
	cmd, stdin, err := newWindowsCmd(cfg)
	if err != nil {
		return nil, err
	}
	// Create the process suspended so it never runs a single instruction
	// outside the Job Object. AssignProcessToJobObject then follows before
	// NtResumeProcess lets it run.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start suspended: %w", err)
	}
	fail := func(err error) (*Handle, error) {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		_ = stdin.Close()
		return nil, err
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
	if err != nil {
		return fail(fmt.Errorf("OpenProcess: %w", err))
	}
	defer windows.CloseHandle(proc)
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		return fail(fmt.Errorf("AssignProcessToJobObject: %w", err))
	}
	if err := resumeSuspendedProcess(proc); err != nil {
		return fail(err)
	}

	rep := windowsBaseReport(cfg, []Layer{
		{Name: "job", Status: StatusEnforced},
		{Name: "isolation", Status: StatusUnavailable, Reason: windowsIsolationReason},
		{Name: "local-executor", Status: StatusUnavailable, Reason: windowsLocalExecutorReason},
	})
	h := &Handle{
		cmd:       cmd,
		stdin:     stdin,
		job:       job,
		port:      port,
		watchDone: watchDone,
		report:    rep,
		done:      make(chan struct{}),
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

func startWindowsDirect(cfg Config, jobErr error) (*Handle, error) {
	cmd, stdin, err := newWindowsCmd(cfg)
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	reason := "Job Object unavailable"
	if jobErr != nil {
		reason = "Job Object setup failed: " + jobErr.Error()
	}
	rep := windowsBaseReport(cfg, []Layer{
		{Name: "job", Status: StatusUnavailable, Reason: reason},
		{Name: "isolation", Status: StatusUnavailable, Reason: windowsIsolationReason},
		{Name: "local-executor", Status: StatusUnavailable, Reason: windowsLocalExecutorReason},
	})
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

// UpdateLimits applies live CPU/memory limits to the running Job Object.
func (h *Handle) UpdateLimits(limits Limits) error {
	if h == nil {
		return errors.New("supervisor: nil handle")
	}
	if limits.CPUPct <= 0 || limits.MemoryBytes == 0 {
		return errors.New("supervisor: invalid limits")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.job == 0 {
		return errors.New("supervisor: Windows Job Object unavailable")
	}
	if err := applyWindowsJobLimits(h.job, limits.CPUPct, limits.MemoryBytes); err != nil {
		return fmt.Errorf("supervisor: update job limits: %w", err)
	}
	h.report.CPULimitPct = limits.CPUPct
	h.report.MemoryLimitBytes = limits.MemoryBytes
	h.report.MemoryLimitMiB = limits.MemoryBytes >> 20
	h.report = FinalizeReport(h.report)
	return nil
}

// Stop closes stdin for the daemon's -watch-stdin path, then terminates the
// whole job after timeout and releases the handles. KILL_ON_JOB_CLOSE makes
// sure sidecars/executors left behind die with the job.
func (h *Handle) Stop(timeout time.Duration) {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		h.mu.Lock()
		stdin := h.stdin
		job := h.job
		port := h.port
		watchDone := h.watchDone
		h.mu.Unlock()
		if stdin != nil {
			_ = stdin.Close()
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		stopped := false
		select {
		case <-h.done:
			stopped = true
		case <-timer.C:
		}
		if !stopped {
			if job != 0 {
				_ = windows.TerminateJobObject(job, 1)
			}
			select {
			case <-h.done:
			case <-time.After(2 * time.Second):
				if h.cmd != nil && h.cmd.Process != nil {
					_ = h.cmd.Process.Kill()
				}
				select {
				case <-h.done:
				case <-time.After(time.Second):
				}
			}
		}
		stopWindowsWatch(port, watchDone)
		h.mu.Lock()
		h.job, h.port = 0, 0
		h.mu.Unlock()
		if job != 0 {
			_ = windows.CloseHandle(job)
		}
	})
}

// ExecInner is Linux-only.
func ExecInner(args []string) int {
	_, _ = os.Stderr.WriteString("sandbox-exec is only supported on Linux\n")
	return 2
}

// KillLocalScopePeers is a no-op on Windows.
func KillLocalScopePeers() {}
