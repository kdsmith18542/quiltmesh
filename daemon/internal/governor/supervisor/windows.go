//go:build windows

package supervisor

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
	"golang.org/x/sys/windows"
)

// Windows adapter: a Job Object (CPU hard rate, job memory limit,
// kill-on-close, no breakaway, UI restrictions) plus an AppContainer profile
// whose only filesystem grants are the daemon state directory and read/exec
// on the daemon/executor directories. The daemon API uses a named pipe inside
// the AppContainer namespace; outside clients open it through the session's
// AppContainerNamedObjects path. A completion-port watchdog terminates the job
// if Windows reports the memory limit (S5 found Go can hang at the limit).
//
// If AppContainer setup or launch fails, the adapter falls back to the Job
// Object alone and reports isolation=unavailable with the reason, rather than
// claiming isolation it did not get. Local inference is launched through a
// supervisor-owned sandboxed helper in a separate uncapped Job Object (the
// daemon cannot add arbitrary processes to it), reported as the
// local-executor layer; Shared execution never uses that helper.

const (
	windowsJobCpuRateEnable  = 0x1
	windowsJobCpuRateHardCap = 0x4
	// JOBOBJECT_MSG_* completion-port messages (winnt.h).
	jobMsgProcessMemoryLimit = 9
	jobMsgJobMemoryLimit     = 10
	jobWatchStop             = 0xFFFFFFFF
	// PROC_THREAD_ATTRIBUTE_* values (winbase.h).
	procThreadAttributeSecurityCapabilities = 0x00020009
	procThreadAttributeJobList              = 0x0002000D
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

type windowsSecurityCapabilities struct {
	AppContainerSid *windows.SID
	Capabilities    *windows.SIDAndAttributes
	CapabilityCount uint32
	Reserved        uint32
}

var windowsContainerCapabilities = []string{
	"S-1-15-3-1", // internetClient
	"S-1-15-3-2", // internetClientServer
	"S-1-15-3-3", // privateNetworkClientServer
}

const windowsIsolationUnavailable = "AppContainer unavailable"
const windowsIsolationFallback = "AppContainer disabled after setup/launch failure"
const windowsLocalExecutorReason = "local executor helper unavailable"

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
				var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
				_ = windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
					uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
				log.Printf("supervisor: job memory limit event %d (limit=%d peak=%d peakProcess=%d), stopping the job",
					msg, info.JobMemoryLimit, info.PeakJobMemoryUsed, info.PeakProcessMemoryUsed)
				_ = windows.TerminateJobObject(job, 3)
			}
		}
	}()
	return job, port, watchDone, nil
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

func destroyWindowsJob(job, port windows.Handle, watchDone chan struct{}) {
	stopWindowsWatch(port, watchDone)
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}

func randomPipeName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "quiltmesh-daemon-" + hex.EncodeToString(b[:]), nil
}

// grantWindowsContainerPaths grants the AppContainer SID only the daemon
// state tree (read/write) and daemon/executor/read-only paths.
func grantWindowsContainerPaths(cfg Config, sid *windows.SID) error {
	if err := winpipe.GrantTree(cfg.DaemonStateDir, sid, windows.GENERIC_ALL); err != nil {
		return fmt.Errorf("grant state dir: %w", err)
	}
	dirs := map[string]bool{}
	for _, d := range append(append([]string{}, cfg.ExtraReadOnly...), cfg.ExecDirs...) {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if abs, absErr := filepath.Abs(d); absErr == nil {
			d = abs
		}
		dirs[d] = true
	}
	dirList := make([]string, 0, len(dirs))
	for d := range dirs {
		dirList = append(dirList, d)
	}
	sort.Strings(dirList)
	for _, d := range dirList {
		if d == cfg.DaemonStateDir {
			continue
		}
		if _, statErr := os.Stat(d); statErr != nil {
			continue
		}
		if err := winpipe.GrantTree(d, sid, windows.GENERIC_READ|windows.GENERIC_EXECUTE); err != nil {
			return fmt.Errorf("grant read/exec %s: %w", d, err)
		}
	}
	for _, f := range cfg.ExtraROFiles {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if abs, absErr := filepath.Abs(f); absErr == nil {
			f = abs
		}
		if _, statErr := os.Stat(f); statErr != nil {
			continue
		}
		if err := winpipe.GrantPath(f, sid, windows.GENERIC_READ); err != nil {
			return fmt.Errorf("grant read %s: %w", f, err)
		}
	}
	for _, f := range cfg.ExtraRWFiles {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if abs, absErr := filepath.Abs(f); absErr == nil {
			f = abs
		}
		if _, statErr := os.Stat(f); statErr != nil {
			continue
		}
		if err := winpipe.GrantPath(f, sid, windows.GENERIC_READ|windows.GENERIC_WRITE); err != nil {
			return fmt.Errorf("grant read/write %s: %w", f, err)
		}
	}
	return nil
}

func windowsContainerEnv(cfg Config, sid *windows.SID) []string {
	tmpDir := filepath.Join(cfg.DaemonStateDir, "tmp")
	env := append([]string{}, cfg.Env...)
	env = envValueWith(env, "QUILTMESH_APPCONTAINER_SID", sid.String())
	env = envValueWith(env, "TMPDIR", tmpDir)
	env = envValueWith(env, "TMP", tmpDir)
	env = envValueWith(env, "TEMP", tmpDir)
	return env
}

// prepareWindowsAppContainer creates/reuses the daemon AppContainer profile,
// grants only the daemon's declared paths and returns the modified command,
// environment and container SID for the launch.
func prepareWindowsAppContainer(cfg Config) (command []string, env []string, sid *windows.SID, err error) {
	sid, err = winpipe.ContainerSID(winpipe.DaemonContainerName)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := grantWindowsContainerPaths(cfg, sid); err != nil {
		return nil, nil, nil, err
	}
	// The daemon calls user32 (GetLastInputInfo for idle guards) and so do
	// AppContainer helpers; user32 fails its DllMain without a read ACE for
	// the package SID on the window station and desktop.
	if err := grantChainStageDesktopAccess(sid, nil); err != nil {
		return nil, nil, nil, fmt.Errorf("grant daemon window station/desktop: %w", err)
	}
	pipeName, err := randomPipeName()
	if err != nil {
		return nil, nil, nil, err
	}
	command = append(append([]string{}, cfg.Command...), "-api-pipe", pipeName)
	env = windowsContainerEnv(cfg, sid)
	return command, env, sid, nil
}

func randomLocalExecutorName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "quiltmesh-local-" + hex.EncodeToString(b[:]), nil
}

// startWindowsLocalExecutorHelper launches the sandboxed local-executor
// helper in its own uncapped Job Object (no CPU/memory limits), waits until
// its IPC endpoint is ready and returns the helper Handle plus endpoint.
func startWindowsLocalExecutorHelper(cfg Config, sid *windows.SID) (*Handle, string, error) {
	if strings.TrimSpace(cfg.LocalExecutorPath) == "" {
		return nil, "", errors.New("llama-server path unavailable for local executor helper")
	}
	name, err := randomLocalExecutorName()
	if err != nil {
		return nil, "", err
	}
	endpoint := "pipe:" + winpipe.InsideContainerPipePath(name)
	readyPath := filepath.Join(cfg.DaemonStateDir, "tmp", name+".ready")
	_ = os.Remove(readyPath)
	job, port, watchDone, err := newWindowsJob(Config{})
	if err != nil {
		return nil, "", fmt.Errorf("local executor job: %w", err)
	}
	helperCmd := []string{
		cfg.InnerBinary, "local-executor-helper",
		"-endpoint", endpoint,
		"-exec", cfg.LocalExecutorPath,
		"-ready", readyPath,
	}
	helperEnv := windowsContainerEnv(cfg, sid)
	helperCfg := cfg
	helperCfg.Command = helperCmd
	helperCfg.Env = helperEnv
	helperCfg.Stdout = io.Discard
	helperCfg.Stderr = io.Discard
	helperCfg.LocalExecutorActive = false
	helperCfg.LocalExecutorReason = ""
	h, err := launchWindowsProcess(helperCfg, job, port, watchDone, helperCmd, helperEnv, sid, "", nil)
	if err != nil {
		destroyWindowsJob(job, port, watchDone)
		return nil, "", fmt.Errorf("start local executor helper: %w", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if st, statErr := os.Stat(readyPath); statErr == nil && !st.IsDir() {
			return h, endpoint, nil
		}
		select {
		case <-h.Done():
			err := h.Err()
			h.Stop(time.Second)
			return nil, "", fmt.Errorf("local executor helper exited before ready: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			h.Stop(2 * time.Second)
			return nil, "", errors.New("local executor helper did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func windowsCommandLine(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = windows.EscapeArg(a)
	}
	return strings.Join(parts, " ")
}

func windowsEnvBlock(env []string) []uint16 {
	byKey := map[string]string{}
	order := []string{}
	for _, kv := range env {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		key := strings.ToLower(kv[:i])
		if _, ok := byKey[key]; !ok {
			order = append(order, key)
		}
		byKey[key] = kv
	}
	sort.Strings(order)
	var out []uint16
	for _, key := range order {
		u, err := windows.UTF16FromString(byKey[key])
		if err != nil {
			continue
		}
		out = append(out, u...)
	}
	out = append(out, 0)
	return out
}

func makeInheritable(f *os.File) error {
	return windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT)
}

// Handle is a running supervised process on Windows.
type Handle struct {
	mu          sync.Mutex
	process     windows.Handle
	pid         int
	stdin       io.WriteCloser
	job         windows.Handle
	port        windows.Handle
	watchDone   chan struct{}
	ioWG        sync.WaitGroup
	report      Report
	done        chan struct{}
	waitErr     error
	stopOnce    sync.Once
	localHelper *Handle
}

// Start launches the daemon under the Job Object and, when possible, an
// AppContainer with a named-pipe API and a separate uncapped local-executor
// helper for Local inference. Missing/failed layers are reported honestly
// with reasons.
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
	tmpDir := filepath.Join(cfg.DaemonStateDir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(tmpDir, 0o700)

	originalCommand := append([]string(nil), cfg.Command...)
	originalEnv := append([]string(nil), cfg.Env...)
	job, port, watchDone, jobErr := newWindowsJob(cfg)
	if jobErr != nil {
		cfg.LocalExecutorActive = false
		cfg.LocalExecutorReason = "local executor helper unavailable: Job Object setup failed"
		h, err := launchWindowsProcess(cfg, 0, 0, nil, originalCommand, originalEnv, nil, "Job Object setup failed: "+jobErr.Error(), nil)
		if err != nil {
			return nil, err
		}
		return h, nil
	}

	command, env, sid, acErr := prepareWindowsAppContainer(cfg)
	if acErr == nil {
		var localHelper *Handle
		localReason := ""
		if strings.TrimSpace(cfg.LocalExecutorPath) == "" {
			localReason = "llama-server path unavailable for local executor helper"
		} else {
			helper, endpoint, herr := startWindowsLocalExecutorHelper(cfg, sid)
			if herr != nil {
				localReason = herr.Error()
			} else {
				localHelper = helper
				env = envValueWith(env, "QUILTMESH_LOCAL_EXECUTOR_ENDPOINT", endpoint)
				cfg.LocalExecutorActive = true
			}
		}
		if cfg.LocalExecutorActive {
			cfg.LocalExecutorReason = ""
		} else {
			cfg.LocalExecutorActive = false
			cfg.LocalExecutorReason = localReason
		}
		// An AppContainer process cannot start its stage helper in the
		// tighter zero-capability stage container, so this unconfined
		// process launches helpers for it through the stage broker.
		daemonCfg := cfg
		daemonEnv := env
		var stagePipes *stagebroker.BrokerPipes
		var stageCfg stagebroker.ServerConfig
		if scfg, ok := stageBrokerConfig(cfg); ok {
			if p, perr := stagebroker.NewPipes(); perr == nil {
				stagePipes, stageCfg = p, scfg
				daemonEnv = envValueWith(env, stagebroker.EnvVar, p.Endpoint())
				daemonCfg.inheritFiles = []*os.File{p.DaemonRead, p.DaemonWrite}
			}
		}
		h, err := launchWindowsProcess(daemonCfg, job, port, watchDone, command, daemonEnv, sid, "", localHelper)
		if stagePipes != nil {
			_ = stagePipes.DaemonRead.Close()
			_ = stagePipes.DaemonWrite.Close()
			if err == nil {
				// Helper jobs nest under the daemon job, so the donation
				// CPU/memory envelope still covers stage execution.
				stageCfg.ParentJob = uintptr(job)
				go func() { _ = stagebroker.Serve(stagePipes, h.processHandle, stageCfg) }()
			} else {
				_ = stagePipes.BrokerRead.Close()
				_ = stagePipes.BrokerWrite.Close()
			}
		}
		if err == nil {
			return h, nil
		}
		if localHelper != nil {
			localHelper.Stop(2 * time.Second)
		}
		acErr = err
		destroyWindowsJob(job, port, watchDone)
		job, port, watchDone, jobErr = newWindowsJob(cfg)
		if jobErr != nil {
			cfg.LocalExecutorActive = false
			cfg.LocalExecutorReason = "local executor helper unavailable after fallback"
			h, err := launchWindowsProcess(cfg, 0, 0, nil, originalCommand, originalEnv, nil, "Job Object setup failed: "+jobErr.Error(), nil)
			if err != nil {
				return nil, err
			}
			return h, nil
		}
	}
	reason := windowsIsolationFallback
	if acErr != nil {
		reason += ": " + acErr.Error()
	} else {
		reason = windowsIsolationUnavailable
	}
	cfg.LocalExecutorActive = false
	cfg.LocalExecutorReason = "local executor helper unavailable without AppContainer isolation"
	h, err := launchWindowsProcess(cfg, job, port, watchDone, originalCommand, originalEnv, nil, reason, nil)
	if err != nil {
		destroyWindowsJob(job, port, watchDone)
		return nil, err
	}
	return h, nil
}

func launchWindowsProcess(cfg Config, job, port windows.Handle, watchDone chan struct{}, command, env []string, containerSID *windows.SID, isolationReason string, localHelper *Handle) (*Handle, error) {
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return nil, errors.New("supervisor: empty command")
	}
	if env == nil {
		env = os.Environ()
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}
	closeParentChildEnds := func() {
		_ = stdinR.Close()
		_ = stdoutW.Close()
		_ = stderrW.Close()
	}
	closeAll := func() {
		closeParentChildEnds()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
	}
	for _, f := range append([]*os.File{stdinR, stdoutW, stderrW}, cfg.inheritFiles...) {
		if err := makeInheritable(f); err != nil {
			closeAll()
			return nil, fmt.Errorf("inheritable pipe handle: %w", err)
		}
	}

	maxAttrs := uint32(1) // handle list
	if job != 0 {
		maxAttrs++
	}
	if containerSID != nil {
		maxAttrs++
	}
	attrs, err := windows.NewProcThreadAttributeList(maxAttrs)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("attribute list: %w", err)
	}
	defer attrs.Delete()
	handles := []windows.Handle{
		windows.Handle(stdinR.Fd()),
		windows.Handle(stdoutW.Fd()),
		windows.Handle(stderrW.Fd()),
	}
	for _, f := range cfg.inheritFiles {
		handles = append(handles, windows.Handle(f.Fd()))
	}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
		closeAll()
		return nil, fmt.Errorf("handle list attribute: %w", err)
	}
	if job != 0 {
		if err := attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
			closeAll()
			return nil, fmt.Errorf("job list attribute: %w", err)
		}
	}
	var capAttrs []windows.SIDAndAttributes
	var sc windowsSecurityCapabilities
	var capSIDs []string
	if containerSID != nil {
		for _, sidStr := range windowsContainerCapabilities {
			csid, err := windows.StringToSid(sidStr)
			if err != nil {
				closeAll()
				return nil, fmt.Errorf("capability %s: %w", sidStr, err)
			}
			capAttrs = append(capAttrs, windows.SIDAndAttributes{Sid: csid, Attributes: windows.SE_GROUP_ENABLED})
		}
		sc.AppContainerSid = containerSID
		sc.CapabilityCount = uint32(len(capAttrs))
		if len(capAttrs) > 0 {
			sc.Capabilities = &capAttrs[0]
		}
		if err := attrs.Update(procThreadAttributeSecurityCapabilities, unsafe.Pointer(&sc), unsafe.Sizeof(sc)); err != nil {
			closeAll()
			return nil, fmt.Errorf("security capabilities attribute: %w", err)
		}
		capSIDs = windowsContainerCapabilities
	}

	appName, err := windows.UTF16PtrFromString(command[0])
	if err != nil {
		closeAll()
		return nil, err
	}
	cmdLine, err := windows.UTF16PtrFromString(windowsCommandLine(command))
	if err != nil {
		closeAll()
		return nil, err
	}
	curDir, err := windows.UTF16PtrFromString(cfg.DaemonStateDir)
	if err != nil {
		closeAll()
		return nil, err
	}
	layers := []Layer{}
	if job != 0 {
		layers = append(layers, Layer{Name: "job", Status: StatusEnforced})
	} else {
		reason := isolationReason
		if reason == "" {
			reason = "Job Object unavailable"
		}
		layers = append(layers, Layer{Name: "job", Status: StatusUnavailable, Reason: reason})
	}
	if containerSID != nil {
		layers = append(layers, Layer{Name: "isolation", Status: StatusEnforced})
	} else {
		reason := isolationReason
		if reason == "" {
			reason = windowsIsolationUnavailable
		}
		layers = append(layers, Layer{Name: "isolation", Status: StatusUnavailable, Reason: reason})
	}
	if cfg.LocalExecutorActive {
		layers = append(layers, Layer{Name: "local-executor", Status: StatusEnforced})
	} else {
		reason := cfg.LocalExecutorReason
		if reason == "" {
			reason = windowsLocalExecutorReason
		}
		layers = append(layers, Layer{Name: "local-executor", Status: StatusUnavailable, Reason: reason})
	}
	rep := FinalizeReport(Report{
		Platform:         runtime.GOOS,
		Layers:           layers,
		CPULimitPct:      cfg.CPUPct,
		MemoryLimitMiB:   cfg.MemoryBytes >> 20,
		MemoryLimitBytes: cfg.MemoryBytes,
		Supervised:       true,
	})
	rawRep, err := json.Marshal(rep)
	if err != nil {
		closeAll()
		return nil, err
	}
	env = envValueWith(env, "QUILTMESH_SANDBOX_REPORT", string(rawRep))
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
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_NO_WINDOW)
	var pi windows.ProcessInformation
	err = windows.CreateProcess(appName, cmdLine, nil, nil, true, flags, &envBlock[0], curDir, &si.StartupInfo, &pi)
	runtime.KeepAlive(handles)
	runtime.KeepAlive(capAttrs)
	runtime.KeepAlive(sc)
	runtime.KeepAlive(capSIDs)
	runtime.KeepAlive(envBlock)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("CreateProcess: %w", err)
	}
	closeParentChildEnds()
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		if job != 0 {
			_ = windows.TerminateJobObject(job, 1)
		} else {
			_ = windows.TerminateProcess(pi.Process, 1)
		}
		_, _ = windows.WaitForSingleObject(pi.Process, 2000)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		closeAll()
		return nil, fmt.Errorf("ResumeThread: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)

	h := &Handle{
		process:     pi.Process,
		pid:         int(pi.ProcessId),
		stdin:       stdinW,
		job:         job,
		port:        port,
		watchDone:   watchDone,
		report:      rep,
		done:        make(chan struct{}),
		localHelper: localHelper,
	}
	outDst := cfg.Stdout
	if outDst == nil {
		outDst = os.Stdout
	}
	errDst := cfg.Stderr
	if errDst == nil {
		errDst = os.Stderr
	}
	copyPipe := func(src *os.File, dst io.Writer) {
		h.ioWG.Add(1)
		go func() {
			defer h.ioWG.Done()
			defer src.Close()
			_, _ = io.Copy(dst, src)
		}()
	}
	copyPipe(stdoutR, outDst)
	copyPipe(stderrR, errDst)

	go func() {
		event, waitCallErr := windows.WaitForSingleObject(h.process, windows.INFINITE)
		var exitCode uint32
		if waitCallErr == nil && event == windows.WAIT_OBJECT_0 {
			if err := windows.GetExitCodeProcess(h.process, &exitCode); err != nil {
				waitCallErr = err
			}
		}
		var waitErr error
		switch {
		case waitCallErr != nil:
			waitErr = waitCallErr
		case exitCode != 0:
			waitErr = fmt.Errorf("exit status %d", exitCode)
		}
		h.mu.Lock()
		h.waitErr = waitErr
		proc := h.process
		h.process = 0
		h.mu.Unlock()
		if proc != 0 {
			_ = windows.CloseHandle(proc)
		}
		h.teardownJob()
		if h.localHelper != nil {
			h.localHelper.Stop(2 * time.Second)
		}
		h.ioWG.Wait()
		close(h.done)
	}()
	return h, nil
}

func (h *Handle) teardownJob() {
	h.mu.Lock()
	job, port, watchDone := h.job, h.port, h.watchDone
	h.job, h.port, h.watchDone = 0, 0, nil
	h.mu.Unlock()
	stopWindowsWatch(port, watchDone)
	if job != 0 {
		// KILL_ON_JOB_CLOSE reaps any sidecar/executor still in the job.
		_ = windows.CloseHandle(job)
	}
}

// processHandle returns the live daemon process handle (0 after exit) for
// the stage broker's DuplicateHandle hand-over.
func (h *Handle) processHandle() windows.Handle {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.process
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
			h.mu.Lock()
			job, proc := h.job, h.process
			h.mu.Unlock()
			if job != 0 {
				_ = windows.TerminateJobObject(job, 1)
			}
			if proc != 0 {
				_ = windows.TerminateProcess(proc, 1)
			}
			select {
			case <-h.done:
			case <-time.After(2 * time.Second):
				h.mu.Lock()
				proc = h.process
				h.mu.Unlock()
				if proc != 0 {
					_ = windows.TerminateProcess(proc, 1)
				}
				select {
				case <-h.done:
				case <-time.After(time.Second):
				}
			}
		}
		h.teardownJob()
		if h.localHelper != nil {
			h.localHelper.Stop(2 * time.Second)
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
