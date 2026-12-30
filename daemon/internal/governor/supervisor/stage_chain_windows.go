//go:build windows

package supervisor

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
	"golang.org/x/sys/windows"
)

type stageSIDAndAttributes struct {
	Sid        *windows.SID
	Attributes uint32
}

type stageSecurityCapabilities struct {
	AppContainerSid *windows.SID
	Capabilities    *windows.SIDAndAttributes
	CapabilityCount uint32
	Reserved        uint32
}

type stageTokenDefaultDacl struct {
	DefaultDacl *windows.ACL
}

var procCreateChainRestrictedToken = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")
var procCreateChainAppContainerToken = windows.NewLazySystemDLL("kernelbase.dll").NewProc("CreateAppContainerToken")
var procGetProcessWindowStation = windows.NewLazySystemDLL("user32.dll").NewProc("GetProcessWindowStation")
var procGetThreadDesktop = windows.NewLazySystemDLL("user32.dll").NewProc("GetThreadDesktop")
var procGetUserObjectSecurity = windows.NewLazySystemDLL("user32.dll").NewProc("GetUserObjectSecurity")
var procSetUserObjectSecurity = windows.NewLazySystemDLL("user32.dll").NewProc("SetUserObjectSecurity")
var procConvertSDToString = windows.NewLazySystemDLL("advapi32.dll").NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW")

// chainStageLauncher returns the Windows chain-stage launcher for the stage
// broker. The governor runs it outside the daemon's AppContainer and creates a
// restricted primary token first, then wraps it in the daemon's AppContainer
// package SID with zero capabilities. Creating the restricted token before the
// AppContainer wrapper keeps it a restricted version of the caller's token, so
// CreateProcessAsUser does not need SeAssignPrimaryTokenPrivilege.
func chainStageLauncher() func(stagebroker.ChainSpec) (stagebroker.Helper, error) {
	return startChainStage
}

func startChainStage(spec stagebroker.ChainSpec) (stagebroker.Helper, error) {
	if spec.Executable == "" || spec.Dir == "" {
		return nil, fmt.Errorf("chain stage: missing executable or work directory")
	}
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		return nil, err
	}
	pkg, err := winpipe.ContainerSID(winpipe.DaemonContainerName)
	if err != nil {
		return nil, fmt.Errorf("chain stage: daemon package SID: %w", err)
	}
	if err := grantChainStageObjectNamespaceAccess(pkg); err != nil {
		return nil, fmt.Errorf("chain stage: object namespace access: %w", err)
	}
	// The daemon creates the work directory and the model files inside its
	// AppContainer-granted state tree, but the restricted child must pass a
	// second access check against Users, and an AppContainer token only
	// passes the file check for the package SID. Grant both, and only on
	// these explicit paths so the daemon's private state stays unreadable.
	grantTree := func(path string, mask windows.ACCESS_MASK) error {
		for _, sid := range []*windows.SID{users, pkg} {
			if err := winpipe.GrantTree(path, sid, mask); err != nil {
				return err
			}
		}
		return nil
	}
	grantFile := func(path string, mask windows.ACCESS_MASK) error {
		for _, sid := range []*windows.SID{users, pkg} {
			if err := winpipe.GrantPath(path, sid, mask); err != nil {
				return err
			}
		}
		return nil
	}
	// The work directory is disposable stage scratch space. Skippy creates
	// and removes probe files and subdirectories there, which needs delete
	// rights beyond GENERIC_READ|WRITE|EXECUTE.
	if err := grantTree(spec.Dir, windows.GENERIC_ALL); err != nil {
		return nil, fmt.Errorf("chain stage: grant work dir: %w", err)
	}
	for _, d := range spec.ReadOnlyDirs {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			if err := grantTree(d, windows.GENERIC_READ|windows.GENERIC_EXECUTE); err != nil {
				return nil, fmt.Errorf("chain stage: grant read-only dir %s: %w", d, err)
			}
		}
	}
	for _, f := range spec.ReadOnlyFiles {
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			if err := grantFile(f, windows.GENERIC_READ); err != nil {
				return nil, fmt.Errorf("chain stage: grant read-only file %s: %w", f, err)
			}
		}
	}
	if err := grantFile(spec.Executable, windows.GENERIC_READ|windows.GENERIC_EXECUTE); err != nil {
		return nil, fmt.Errorf("chain stage: grant executable: %w", err)
	}
	token, err := newChainStageToken(users)
	if err != nil {
		return nil, err
	}
	defer token.Close()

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
	closeAll := func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
	}
	cmd := exec.Command(spec.Executable, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stdoutW
	cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(token), HideWindow: true}
	if err := cmd.Start(); err != nil {
		closeAll()
		return nil, fmt.Errorf("chain stage: start: %w", err)
	}
	_ = stdinR.Close()
	_ = stdoutW.Close()
	// Serving stages stay under the daemon's donation job limits. The planner
	// is a short-lived, read-only process that peaks above a small donor
	// share (about 1.65 GiB for Qwen3 8B), so it gets its own fixed-ceiling,
	// time-limited job: hitting either limit ends only the planner.
	var cleanup func()
	if isChainPlanner(spec.Args) {
		plannerJob, port, watchDone, err := newChainPlannerJob(chainPlannerMemoryLimit, chainPlannerTimeLimit)
		if err != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			return nil, fmt.Errorf("chain stage: planner job: %w", err)
		}
		if err := assignChainStageJob(uintptr(plannerJob), cmd.Process.Pid); err != nil {
			destroyWindowsJob(plannerJob, port, watchDone)
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			return nil, fmt.Errorf("chain stage: planner job: %w", err)
		}
		timer := time.AfterFunc(chainPlannerTimeLimit, func() {
			_ = windows.TerminateJobObject(plannerJob, 3)
		})
		cleanup = func() {
			timer.Stop()
			destroyWindowsJob(plannerJob, port, watchDone)
		}
	} else if spec.ParentJob != 0 {
		if err := assignChainStageJob(spec.ParentJob, cmd.Process.Pid); err != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			return nil, fmt.Errorf("chain stage: daemon job: %w", err)
		}
	}
	h := &chainStageHelper{cmd: cmd, pid: cmd.Process.Pid, stdin: stdinW, stdout: stdoutR, done: make(chan struct{}), cleanup: cleanup}
	go func() {
		err := cmd.Wait()
		if cmd.ProcessState != nil {
			h.exitCode = cmd.ProcessState.ExitCode()
		}
		if err != nil && h.exitCode == 0 {
			h.exitCode = 1
		}
		if h.cleanup != nil {
			h.cleanup()
		}
		close(h.done)
	}()
	return h, nil
}

const (
	// chainPlannerMemoryLimit is a fixed ceiling for Skippy's read-only
	// planner, independent of the donor's share. Qwen3 8B needs about 1.65
	// GiB; 3 GiB leaves headroom while containing a runaway or hostile plan.
	chainPlannerMemoryLimit = uint64(3 << 30)
	// chainPlannerTimeLimit matches the daemon's planner timeout.
	chainPlannerTimeLimit = 2 * time.Minute
)

// newChainPlannerJob creates a dedicated Job Object for the planner with a
// job-memory ceiling, an active-process limit of one, a job user-time limit and
// the supervisor's memory-limit completion-port watchdog. wallTime also arms a
// wall-clock termination in callers.
func newChainPlannerJob(memoryBytes uint64, wallTime time.Duration) (windows.Handle, windows.Handle, chan struct{}, error) {
	job, port, watchDone, err := newWindowsJob(Config{MemoryBytes: memoryBytes})
	if err != nil {
		return 0, 0, nil, err
	}
	var ext windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&ext)), uint32(unsafe.Sizeof(ext)), nil); err != nil {
		destroyWindowsJob(job, port, watchDone)
		return 0, 0, nil, fmt.Errorf("planner job limits: %w", err)
	}
	ext.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_JOB_TIME | windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS
	ext.BasicLimitInformation.ActiveProcessLimit = 1
	if wallTime <= 0 {
		wallTime = time.Second
	}
	ticks := int64(wallTime / (100 * time.Nanosecond))
	if ticks <= 0 {
		ticks = 1
	}
	ext.BasicLimitInformation.PerJobUserTimeLimit = ticks
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&ext)), uint32(unsafe.Sizeof(ext))); err != nil {
		destroyWindowsJob(job, port, watchDone)
		return 0, 0, nil, fmt.Errorf("planner job time limit: %w", err)
	}
	return job, port, watchDone, nil
}

func isChainPlanner(args []string) bool {
	for _, arg := range args {
		if arg == "plan-split" {
			return true
		}
	}
	return false
}

func newChainStageToken(users *windows.SID) (windows.Token, error) {
	var proc windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE|windows.TOKEN_ASSIGN_PRIMARY, &proc); err != nil {
		return 0, fmt.Errorf("chain stage: open process token: %w", err)
	}
	defer proc.Close()
	groups, err := proc.GetTokenGroups()
	if err != nil {
		return 0, err
	}
	restrict := make([]stageSIDAndAttributes, 0, groups.GroupCount)
	for _, g := range groups.AllGroups() {
		// Keep only broad local groups: Administrators and SYSTEM would
		// re-open the daemon's private state, and AppContainer capability
		// SIDs are not used for file access checks.
		s := g.Sid.String()
		if s == "S-1-5-32-544" || s == "S-1-5-18" ||
			strings.HasPrefix(s, "S-1-15-2-") || strings.HasPrefix(s, "S-1-15-3-") {
			continue
		}
		restrict = append(restrict, stageSIDAndAttributes{Sid: g.Sid})
	}
	if len(restrict) == 0 {
		return 0, fmt.Errorf("chain stage: no restricting SIDs")
	}

	var deletePrivs []windows.LUIDAndAttributes
	buf := make([]uint64, 256)
	var n uint32
	if err := windows.GetTokenInformation(proc, 3, (*byte)(unsafe.Pointer(&buf[0])), uint32(len(buf)*8), &n); err == nil {
		keepName, _ := windows.UTF16PtrFromString("SeChangeNotifyPrivilege")
		var keep windows.LUID
		if err := windows.LookupPrivilegeValue(nil, keepName, &keep); err == nil {
			tp := (*windows.Tokenprivileges)(unsafe.Pointer(&buf[0]))
			for _, p := range tp.AllPrivileges() {
				if p.Luid != keep {
					deletePrivs = append(deletePrivs, windows.LUIDAndAttributes{Luid: p.Luid})
				}
			}
		}
	}
	var deletePtr *windows.LUIDAndAttributes
	if len(deletePrivs) > 0 {
		deletePtr = &deletePrivs[0]
	}
	var restricted windows.Token
	r1, _, errno := procCreateChainRestrictedToken.Call(
		uintptr(proc), 0,
		0, 0,
		uintptr(len(deletePrivs)), uintptr(unsafe.Pointer(deletePtr)),
		uintptr(len(restrict)), uintptr(unsafe.Pointer(&restrict[0])),
		uintptr(unsafe.Pointer(&restricted)),
	)
	runtime.KeepAlive(restrict)
	runtime.KeepAlive(deletePrivs)
	runtime.KeepAlive(buf)
	if r1 == 0 {
		return 0, fmt.Errorf("chain stage: CreateRestrictedToken: %w", errno)
	}
	defer windows.CloseHandle(windows.Handle(restricted))

	pkg, err := winpipe.ContainerSID(winpipe.DaemonContainerName)
	if err != nil {
		return 0, fmt.Errorf("chain stage: daemon package SID: %w", err)
	}
	sc := stageSecurityCapabilities{AppContainerSid: pkg}
	var out windows.Token
	r1, _, errno = procCreateChainAppContainerToken.Call(
		uintptr(restricted), uintptr(unsafe.Pointer(&sc)), uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(sc)
	if r1 == 0 {
		return 0, fmt.Errorf("chain stage: CreateAppContainerToken: %w", errno)
	}
	// Skippy duplicates its accepted sockets with WSADuplicateSocket, which
	// opens the current process for PROCESS_DUP_HANDLE, and the Vulkan
	// loader/driver creates and opens its own named events and sections. A
	// restricted token must pass both access checks against their DACLs, and
	// Windows creates kernel objects with the token's default DACL, which
	// here grants only Administrators and SYSTEM. Let the stage's Users
	// restricting SID use objects it creates; this applies to objects made by
	// the stage process, not to existing files or the daemon's private state.
	if err := allowChainStageProcessDup(out, users); err != nil {
		_ = windows.CloseHandle(windows.Handle(out))
		return 0, fmt.Errorf("chain stage: grant process dup: %w", err)
	}
	// user32.dll fails its DllMain inside an AppContainer unless the package
	// SID can open the window station and desktop. Skippy's Rust runtime
	// statically imports user32 through its prompt editor, so without this
	// read grant the loader exits with STATUS_DLL_INIT_FAILED.
	if err := grantChainStageDesktopAccess(pkg, users); err != nil {
		_ = windows.CloseHandle(windows.Handle(out))
		return 0, fmt.Errorf("chain stage: grant window station/desktop: %w", err)
	}
	return out, nil
}

const (
	chainDACLSecurityInformation = 0x00000004
	chainSDDLRevision            = 1
)

func allowChainStageProcessDup(token windows.Token, users *windows.SID) error {
	if users == nil {
		return fmt.Errorf("missing Users SID")
	}
	buf := make([]uint64, 256)
	var needed uint32
	if err := windows.GetTokenInformation(token, windows.TokenDefaultDacl,
		(*byte)(unsafe.Pointer(&buf[0])), uint32(len(buf)*8), &needed); err != nil {
		return fmt.Errorf("GetTokenInformation(TokenDefaultDacl): %w", err)
	}
	td := (*stageTokenDefaultDacl)(unsafe.Pointer(&buf[0]))
	entries := []windows.EXPLICIT_ACCESS{{
		// GENERIC_ALL covers process handle duplication (WSADuplicateSocket)
		// and the objects the Vulkan driver creates under this token.
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(users),
		},
	}}
	acl, err := windows.ACLFromEntries(entries, td.DefaultDacl)
	if err != nil {
		return fmt.Errorf("ACLFromEntries: %w", err)
	}
	newTD := stageTokenDefaultDacl{DefaultDacl: acl}
	if err := windows.SetTokenInformation(token, windows.TokenDefaultDacl,
		(*byte)(unsafe.Pointer(&newTD)), uint32(unsafe.Sizeof(newTD))); err != nil {
		return fmt.Errorf("SetTokenInformation(TokenDefaultDacl): %w", err)
	}
	runtime.KeepAlive(entries)
	runtime.KeepAlive(acl)
	runtime.KeepAlive(buf)
	return nil
}

func grantChainStageDesktopAccess(pkg, users *windows.SID) error {
	if pkg == nil {
		return fmt.Errorf("missing package SID")
	}
	ws, _, errno := procGetProcessWindowStation.Call()
	if ws == 0 {
		return fmt.Errorf("GetProcessWindowStation: %w", errno)
	}
	dt, _, errno := procGetThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	if dt == 0 {
		return fmt.Errorf("GetThreadDesktop: %w", errno)
	}
	if err := grantUserObjectRead(ws, pkg, users); err != nil {
		return fmt.Errorf("window station: %w", err)
	}
	if err := grantUserObjectRead(dt, pkg, users); err != nil {
		return fmt.Errorf("desktop: %w", err)
	}
	return nil
}

func grantUserObjectRead(h uintptr, sids ...*windows.SID) error {
	var needed uint32
	secInfo := uint32(chainDACLSecurityInformation)
	r, _, errno := procGetUserObjectSecurity.Call(
		h, uintptr(unsafe.Pointer(&secInfo)), 0, 0, uintptr(unsafe.Pointer(&needed)))
	if r != 0 || needed == 0 {
		return fmt.Errorf("GetUserObjectSecurity size: %w", errno)
	}
	buf := make([]byte, needed)
	r, _, errno = procGetUserObjectSecurity.Call(
		h, uintptr(unsafe.Pointer(&secInfo)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&needed)))
	if r == 0 {
		return fmt.Errorf("GetUserObjectSecurity: %w", errno)
	}
	var sddlPtr *uint16
	var sddlLen uint32
	r, _, errno = procConvertSDToString.Call(
		uintptr(unsafe.Pointer(&buf[0])), chainSDDLRevision,
		uintptr(chainDACLSecurityInformation),
		uintptr(unsafe.Pointer(&sddlPtr)), uintptr(unsafe.Pointer(&sddlLen)))
	if r == 0 {
		return fmt.Errorf("ConvertSecurityDescriptorToStringSecurityDescriptor: %w", errno)
	}
	sddl := windows.UTF16PtrToString(sddlPtr)
	windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(sddlPtr))))
	if sddl == "" {
		return fmt.Errorf("empty security descriptor")
	}
	changed := false
	for _, sid := range sids {
		if sid == nil {
			continue
		}
		sidStr := sid.String()
		// The daemon package SID satisfies the AppContainer check; Users is a
		// restricting SID of the stage token, so the restricted access check
		// needs it even though the daemon's private files grant neither.
		if strings.Contains(sddl, ";;;"+sidStr+")") {
			continue
		}
		sddl += "(A;;GR;;;" + sidStr + ")"
		changed = true
	}
	if !changed {
		return nil
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("build security descriptor: %w", err)
	}
	r, _, errno = procSetUserObjectSecurity.Call(
		h, uintptr(unsafe.Pointer(&secInfo)), uintptr(unsafe.Pointer(sd)))
	runtime.KeepAlive(sd)
	if r == 0 {
		return fmt.Errorf("SetUserObjectSecurity: %w", errno)
	}
	return nil
}

func assignChainStageJob(parentJob uintptr, pid int) error {
	h, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.AssignProcessToJobObject(windows.Handle(parentJob), h)
}

type chainStageHelper struct {
	cmd      *exec.Cmd
	pid      int
	stdin    *os.File
	stdout   *os.File
	done     chan struct{}
	exitCode int
	filesOne sync.Once
	killOne  sync.Once
	cleanup  func()
}

func (h *chainStageHelper) PID() int              { return h.pid }
func (h *chainStageHelper) ExitCode() int         { return h.exitCode }
func (h *chainStageHelper) Done() <-chan struct{} { return h.done }
func (h *chainStageHelper) Files() []*os.File     { return []*os.File{h.stdin, h.stdout} }
func (h *chainStageHelper) CloseFiles() {
	h.filesOne.Do(func() {
		if h.stdin != nil {
			_ = h.stdin.Close()
		}
		if h.stdout != nil {
			_ = h.stdout.Close()
		}
	})
}
func (h *chainStageHelper) Kill() {
	h.killOne.Do(func() {
		if h.cmd != nil && h.cmd.Process != nil {
			_ = h.cmd.Process.Kill()
		}
	})
}
