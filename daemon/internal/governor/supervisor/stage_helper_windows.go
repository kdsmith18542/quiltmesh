//go:build windows

package supervisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
	"golang.org/x/sys/windows"
)

// StageContainerName is the AppContainer profile for qm-stage-exec helpers.
// It is separate from the daemon container and is launched with zero
// capabilities, so it has no network access at all.
const StageContainerName = "quiltmesh.stage"

const (
	// PROC_THREAD_ATTRIBUTE_CHILD_PROCESS_POLICY and
	// PROCESS_CREATION_CHILD_PROCESS_RESTRICTED (winbase.h).
	procThreadAttributeChildProcessPolicy = 0x0002000E
	processCreationChildProcessRestricted = 0x01
	// TOKEN_INFORMATION_CLASS values (winnt.h).
	tokenIsAppContainer = 29
	tokenCapabilities   = 30
)

var procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// grantStageContainerPaths grants the stage container SID read/execute on
// the helper's directory and runtime directories and read on the stage
// files. Nothing is granted write access.
func grantStageContainerPaths(spec StageHelperSpec, sid *windows.SID) error {
	rx := windows.ACCESS_MASK(windows.GENERIC_READ | windows.GENERIC_EXECUTE)
	if err := winpipe.GrantTree(filepath.Dir(spec.Executor), sid, rx); err != nil {
		return fmt.Errorf("grant executor dir: %w", err)
	}
	for _, d := range spec.ReadOnlyDirs {
		if err := winpipe.GrantTree(d, sid, rx); err != nil {
			return fmt.Errorf("grant read-only dir: %w", err)
		}
	}
	for _, f := range spec.ReadOnlyFiles {
		if err := winpipe.GrantPath(f, sid, windows.GENERIC_READ); err != nil {
			return fmt.Errorf("grant read-only file: %w", err)
		}
	}
	return nil
}

// newStageJob creates the helper's Job Object: kill on close, at most one
// active process (the helper itself, so it cannot start children), UI
// restrictions and an optional job memory cap.
func newStageJob(memoryBytes uint64) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("CreateJobObject: %w", err)
	}
	var ext windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	ext.BasicLimitInformation.LimitFlags = windowsJobLimitFlags(memoryBytes) | windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS
	ext.BasicLimitInformation.ActiveProcessLimit = 1
	if memoryBytes > 0 {
		if uint64(uintptr(memoryBytes)) != memoryBytes {
			_ = windows.CloseHandle(job)
			return 0, errors.New("memory limit exceeds addressable range")
		}
		ext.JobMemoryLimit = uintptr(memoryBytes)
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&ext)), uint32(unsafe.Sizeof(ext))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("stage job limits: %w", err)
	}
	ui := windows.JOBOBJECT_BASIC_UI_RESTRICTIONS{UIRestrictionsClass: windowsUILimitAll}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectBasicUIRestrictions, uintptr(unsafe.Pointer(&ui)), uint32(unsafe.Sizeof(ui))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("stage job UI restrictions: %w", err)
	}
	return job, nil
}

// StartStageHelper launches qm-stage-exec in the zero-capability stage
// AppContainer (no network, no filesystem access beyond explicit read
// grants and system DLL paths), inside its own Job Object (one active
// process, kill on close) with the child-process creation policy set to
// restricted. When spec.ParentJob is set, the helper job is nested under it
// so the parent's CPU/memory envelope still covers the helper.
func StartStageHelper(spec StageHelperSpec) (*StageHelper, error) {
	spec, err := validateStageHelperSpec(spec)
	if err != nil {
		return nil, err
	}
	sid, err := winpipe.ContainerSID(StageContainerName)
	if err != nil {
		return nil, fmt.Errorf("%w: stage AppContainer: %v", ErrStageSandboxUnavailable, err)
	}
	if err := grantStageContainerPaths(spec, sid); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStageSandboxUnavailable, err)
	}
	job, err := newStageJob(spec.MemoryBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStageSandboxUnavailable, err)
	}
	jobs := []windows.Handle{job}
	if spec.ParentJob != 0 {
		jobs = []windows.Handle{windows.Handle(spec.ParentJob), job}
	}
	h, err := createStageProcess(spec, sid, job, jobs)
	if err != nil && len(jobs) > 1 {
		// Nesting under the parent job failed; the helper's own job (memory
		// cap, one process, kill on close) still applies.
		h, err = createStageProcess(spec, sid, job, []windows.Handle{job})
	}
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("%w: %v", ErrStageSandboxUnavailable, err)
	}
	return h, nil
}

func createStageProcess(spec StageHelperSpec, sid *windows.SID, job windows.Handle, jobs []windows.Handle) (*StageHelper, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, err
	}
	var nul *os.File
	if spec.Stderr != nil {
		nul, err = dupFile(spec.Stderr)
	} else {
		nul, err = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	}
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, err
	}
	closeChild := func() {
		_ = stdinR.Close()
		_ = stdoutW.Close()
		_ = nul.Close()
	}
	closeAll := func() {
		closeChild()
		_ = stdinW.Close()
		_ = stdoutR.Close()
	}
	for _, f := range []*os.File{stdinR, stdoutW, nul} {
		if err := makeInheritable(f); err != nil {
			closeAll()
			return nil, fmt.Errorf("inheritable handle: %w", err)
		}
	}
	attrs, err := windows.NewProcThreadAttributeList(4)
	if err != nil {
		closeAll()
		return nil, err
	}
	defer attrs.Delete()
	handles := []windows.Handle{windows.Handle(stdinR.Fd()), windows.Handle(stdoutW.Fd()), windows.Handle(nul.Fd())}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
		closeAll()
		return nil, fmt.Errorf("handle list: %w", err)
	}
	if err := attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&jobs[0]), uintptr(len(jobs))*unsafe.Sizeof(jobs[0])); err != nil {
		closeAll()
		return nil, fmt.Errorf("job list: %w", err)
	}
	// Zero capabilities: no internetClient/privateNetwork, so every socket
	// connect/accept is blocked by the AppContainer network isolation.
	sc := windowsSecurityCapabilities{AppContainerSid: sid}
	if err := attrs.Update(procThreadAttributeSecurityCapabilities, unsafe.Pointer(&sc), unsafe.Sizeof(sc)); err != nil {
		closeAll()
		return nil, fmt.Errorf("security capabilities: %w", err)
	}
	childPolicy := uint32(processCreationChildProcessRestricted)
	if err := attrs.Update(procThreadAttributeChildProcessPolicy, unsafe.Pointer(&childPolicy), unsafe.Sizeof(childPolicy)); err != nil {
		closeAll()
		return nil, fmt.Errorf("child process policy: %w", err)
	}
	argv := append([]string{spec.Executor}, spec.Args...)
	appName, err := windows.UTF16PtrFromString(spec.Executor)
	if err != nil {
		closeAll()
		return nil, err
	}
	cmdLine, err := windows.UTF16PtrFromString(windowsCommandLine(argv))
	if err != nil {
		closeAll()
		return nil, err
	}
	curDir, err := windows.UTF16PtrFromString(filepath.Dir(spec.Executor))
	if err != nil {
		closeAll()
		return nil, err
	}
	env := spec.Env
	if len(env) == 0 {
		env = []string{"SystemRoot=" + os.Getenv("SystemRoot")}
	}
	envBlock := windowsEnvBlock(env)
	si := windows.StartupInfoEx{
		StartupInfo: windows.StartupInfo{
			Cb:        uint32(unsafe.Sizeof(windows.StartupInfoEx{})),
			Flags:     windows.STARTF_USESTDHANDLES,
			StdInput:  handles[0],
			StdOutput: handles[1],
			StdErr:    handles[2],
		},
		ProcThreadAttributeList: attrs.List(),
	}
	// DETACHED_PROCESS: no console. A console process gets a conhost.exe
	// in its job, which the one-process limit and child-process policy
	// refuse (STATUS_DLL_INIT_FAILED); stdio uses the inherited handles.
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT | windows.DETACHED_PROCESS)
	var pi windows.ProcessInformation
	err = windows.CreateProcess(appName, cmdLine, nil, nil, true, flags, &envBlock[0], curDir, &si.StartupInfo, &pi)
	runtime.KeepAlive(handles)
	runtime.KeepAlive(jobs)
	runtime.KeepAlive(sc)
	runtime.KeepAlive(childPolicy)
	runtime.KeepAlive(envBlock)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("CreateProcess: %w", err)
	}
	closeChild()
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_, _ = windows.WaitForSingleObject(pi.Process, 2000)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = stdinW.Close()
		_ = stdoutR.Close()
		return nil, fmt.Errorf("ResumeThread: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	proc := pi.Process
	h := &StageHelper{Stdin: stdinW, Stdout: stdoutR, pid: int(pi.ProcessId), done: make(chan struct{})}
	h.killFn = func() {
		_ = windows.TerminateJobObject(job, 1)
	}
	var procMu sync.Mutex
	h.cpuFn = func() (time.Duration, bool) {
		procMu.Lock()
		defer procMu.Unlock()
		if proc == 0 {
			return 0, false
		}
		var creation, exit, kernel, user windows.Filetime
		if err := windows.GetProcessTimes(proc, &creation, &exit, &kernel, &user); err != nil {
			return 0, false
		}
		return hardware.FiletimeDuration(kernel) + hardware.FiletimeDuration(user), true
	}
	go func() {
		_, _ = windows.WaitForSingleObject(proc, windows.INFINITE)
		var code uint32
		if windows.GetExitCodeProcess(proc, &code) == nil {
			h.exitCode = int(code)
		}
		procMu.Lock()
		_ = windows.CloseHandle(proc)
		proc = 0
		procMu.Unlock()
		// KILL_ON_JOB_CLOSE: closing the last job handle reaps anything left.
		_ = windows.CloseHandle(job)
		close(h.done)
	}()
	return h, nil
}

func dupFile(f *os.File) (*os.File, error) {
	var out windows.Handle
	self := windows.CurrentProcess()
	if err := windows.DuplicateHandle(self, windows.Handle(f.Fd()), self, &out, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(out), f.Name()), nil
}

// VerifyStageConfinement is called by qm-stage-exec -sandbox on Windows. It
// refuses to serve unless the process token is an AppContainer token with
// zero capabilities (no network) and its immediate Job Object limits it to
// one active process (no children).
func VerifyStageConfinement() error {
	tok, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return fmt.Errorf("%w: open token: %v", ErrStageSandboxUnavailable, err)
	}
	defer tok.Close()
	var isAC uint32
	var n uint32
	if err := windows.GetTokenInformation(tok, tokenIsAppContainer, (*byte)(unsafe.Pointer(&isAC)), uint32(unsafe.Sizeof(isAC)), &n); err != nil || isAC == 0 {
		return fmt.Errorf("%w: helper is not in an AppContainer", ErrStageSandboxUnavailable)
	}
	// TOKEN_GROUPS holds pointers: the buffer must be pointer-aligned or
	// the call fails with ERROR_NOACCESS.
	buf := make([]uint64, 512)
	if err := windows.GetTokenInformation(tok, tokenCapabilities, (*byte)(unsafe.Pointer(&buf[0])), uint32(len(buf)*8), &n); err != nil {
		return fmt.Errorf("%w: token capabilities: %v", ErrStageSandboxUnavailable, err)
	}
	groups := (*windows.Tokengroups)(unsafe.Pointer(&buf[0]))
	if groups.GroupCount != 0 {
		return fmt.Errorf("%w: helper AppContainer has %d capabilities", ErrStageSandboxUnavailable, groups.GroupCount)
	}
	var inJob int32
	if r, _, _ := procIsProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&inJob))); r == 0 || inJob == 0 {
		return fmt.Errorf("%w: helper is not in a Job Object", ErrStageSandboxUnavailable)
	}
	var ext windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&ext)), uint32(unsafe.Sizeof(ext)), nil); err != nil {
		return fmt.Errorf("%w: query job: %v", ErrStageSandboxUnavailable, err)
	}
	if ext.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS == 0 || ext.BasicLimitInformation.ActiveProcessLimit != 1 {
		return fmt.Errorf("%w: helper job allows child processes", ErrStageSandboxUnavailable)
	}
	return nil
}
