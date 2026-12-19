//go:build windows

// S5 spike (Windows): start a program inside a Job Object (CPU rate hard
// cap, memory limit, no breakaway, kill on close, UI restrictions) and an
// AppContainer (no file access except what is granted to the container
// SID; only the listed network capabilities).
//
//	qm-s5 run   [flags] -- <program> [args...]
//	qm-s5 probe [flags]          escape checks
//	qm-s5 burn / balloon         cap checks
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func main() {
	if len(os.Args) < 2 {
		die("usage: qm-s5 run|probe|burn|balloon ...")
	}
	switch os.Args[1] {
	case "run":
		os.Exit(run(os.Args[2:]))
	case "probe":
		probe(os.Args[2:])
	case "burn":
		burn(os.Args[2:])
	case "balloon":
		balloon(os.Args[2:])
	case "sid":
		sid, err := containerSID("quiltmesh.s5")
		if err != nil {
			die(err.Error())
		}
		fmt.Println(sid.String())
	case "pipe-serve":
		pipeServe(os.Args[2:])
	case "pipe-get":
		pipeGet(os.Args[2:])
	case "pipe-prefix":
		pipeInfo()
	case "mkdata":
		mkdata(os.Args[2:])
	case "p2p":
		p2p(os.Args[2:])
	default:
		die("unknown command " + os.Args[1])
	}
}

func die(s string) { fmt.Fprintln(os.Stderr, s); os.Exit(2) }

var (
	userenv                       = windows.NewLazySystemDLL("userenv.dll")
	procCreateAppContainerProfile = userenv.NewProc("CreateAppContainerProfile")
	procDeriveAppContainerSid     = userenv.NewProc("DeriveAppContainerSidFromAppContainerName")
	procDeleteAppContainerProfile = userenv.NewProc("DeleteAppContainerProfile")
)

const (
	procThreadAttributeSecurityCapabilities = 0x00020009
	procThreadAttributeJobList              = 0x0002000D

	jobObjectBasicUIRestrictions = 4
	uiLimitAll                   = 0x1 | 0x2 | 0x4 | 0x8 | 0x10 | 0x20 | 0x40 | 0x80 // handles, read/write clipboard, sys params, display, global atoms, desktop, exit windows

	cpuRateEnable  = 0x1
	cpuRateHardCap = 0x4

	jobLimitJobMemory = 0x00000200
)

type securityCapabilities struct {
	AppContainerSid *windows.SID
	Capabilities    *windows.SIDAndAttributes
	CapabilityCount uint32
	Reserved        uint32
}

type cpuRateControl struct {
	ControlFlags uint32
	CpuRate      uint32
}

// Well-known capability SIDs.
var capabilitySIDs = map[string]string{
	"internetClient":             "S-1-15-3-1",
	"internetClientServer":       "S-1-15-3-2",
	"privateNetworkClientServer": "S-1-15-3-3",
}

type cfg struct {
	name     string
	state    string
	bins     string
	cpuPct   float64
	memMiB   uint64
	caps     string
	noAC     bool
	acctOut  string
	timeout  time.Duration
}

// containerSID creates (or reuses) the AppContainer profile and returns its SID.
func containerSID(name string) (*windows.SID, error) {
	n, _ := windows.UTF16PtrFromString(name)
	var sid *windows.SID
	r, _, _ := procCreateAppContainerProfile.Call(uintptr(unsafe.Pointer(n)), uintptr(unsafe.Pointer(n)), uintptr(unsafe.Pointer(n)), 0, 0, uintptr(unsafe.Pointer(&sid)))
	if r == 0 {
		return sid, nil
	}
	// HRESULT_FROM_WIN32(ERROR_ALREADY_EXISTS) = 0x800700B7: derive instead
	if uint32(r) != 0x800700B7 {
		return nil, fmt.Errorf("CreateAppContainerProfile: 0x%x", uint32(r))
	}
	r, _, _ = procDeriveAppContainerSid.Call(uintptr(unsafe.Pointer(n)), uintptr(unsafe.Pointer(&sid)))
	if r != 0 {
		return nil, fmt.Errorf("DeriveAppContainerSidFromAppContainerName: 0x%x", uint32(r))
	}
	return sid, nil
}

// grant adds an inheritable allow ACE for sid on path.
func grant(path string, sid *windows.SID, mask windows.ACCESS_MASK) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	ea := []windows.EXPLICIT_ACCESS{{
		AccessPermissions: mask,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}}
	nacl, err := windows.ACLFromEntries(ea, dacl)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, nacl, nil)
}

func newJob(c cfg) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var ext windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	// no JOB_OBJECT_LIMIT_BREAKAWAY_OK / SILENT_BREAKAWAY_OK: children stay in the job
	ext.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION | jobLimitJobMemory
	ext.JobMemoryLimit = uintptr(c.memMiB << 20)
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&ext)), uint32(unsafe.Sizeof(ext))); err != nil {
		return 0, fmt.Errorf("extended limits: %w", err)
	}
	rate := cpuRateControl{ControlFlags: cpuRateEnable | cpuRateHardCap, CpuRate: uint32(c.cpuPct * 100)} // 1/100 of a percent of all CPUs
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectCpuRateControlInformation, uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate))); err != nil {
		return 0, fmt.Errorf("cpu rate: %w", err)
	}
	ui := uint32(uiLimitAll)
	if _, err := windows.SetInformationJobObject(job, jobObjectBasicUIRestrictions, uintptr(unsafe.Pointer(&ui)), 4); err != nil {
		return 0, fmt.Errorf("ui restrictions: %w", err)
	}
	return job, nil
}

func quoteArgs(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = syscall.EscapeArg(a)
	}
	return strings.Join(q, " ")
}

func run(argv []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var c cfg
	fs.StringVar(&c.name, "name", "quiltmesh.s5", "AppContainer name")
	fs.StringVar(&c.state, "state", "", "state directory (granted read-write)")
	fs.StringVar(&c.bins, "bins", "", "binary directory (granted read+execute)")
	fs.Float64Var(&c.cpuPct, "cpu-pct", 10, "CPU hard cap, percent of all CPUs")
	fs.Uint64Var(&c.memMiB, "mem-mib", 2048, "job memory limit (MiB)")
	fs.StringVar(&c.caps, "caps", "internetClient", "capabilities (comma list of "+strings.Join(keys(), ", ")+")")
	fs.BoolVar(&c.noAC, "no-appcontainer", false, "job object only (comparison)")
	fs.StringVar(&c.acctOut, "acct", "", "write job CPU accounting here when the program exits")
	fs.DurationVar(&c.timeout, "timeout", 0, "terminate the whole job after this long (0 = wait)")
	_ = fs.Parse(argv)
	prog := fs.Args()
	if len(prog) == 0 || c.state == "" || c.bins == "" {
		die("run: need -state, -bins and -- program")
	}
	job, err := newJob(c)
	if err != nil {
		die("job: " + err.Error())
	}
	defer windows.CloseHandle(job)
	// Memory-limit watchdog: a process that hits the job memory limit may
	// hang instead of exiting (Go's runtime does), which a supervisor that
	// waits for exit never notices. The job reports the event on a
	// completion port; kill the whole job at once.
	limitHit := make(chan time.Time, 1)
	if err := watchJob(job, limitHit); err != nil {
		die("job watch: " + err.Error())
	}

	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		die(err.Error())
	}
	defer attrs.Delete()
	if err := attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		die("job list attribute: " + err.Error())
	}
	var sc securityCapabilities
	var capAttrs []windows.SIDAndAttributes
	if !c.noAC {
		sid, err := containerSID(c.name)
		if err != nil {
			die(err.Error())
		}
		for _, p := range []struct {
			path string
			mask windows.ACCESS_MASK
		}{{c.state, windows.GENERIC_ALL}, {c.bins, windows.GENERIC_READ | windows.GENERIC_EXECUTE}} {
			if err := grant(p.path, sid, p.mask); err != nil {
				die(fmt.Sprintf("grant %s: %v", p.path, err))
			}
		}
		for _, name := range strings.Split(c.caps, ",") {
			if name = strings.TrimSpace(name); name == "" {
				continue
			}
			s, ok := capabilitySIDs[name]
			if !ok {
				die("unknown capability " + name)
			}
			csid, err := windows.StringToSid(s)
			if err != nil {
				die(err.Error())
			}
			capAttrs = append(capAttrs, windows.SIDAndAttributes{Sid: csid, Attributes: windows.SE_GROUP_ENABLED})
		}
		sc.AppContainerSid = sid
		sc.CapabilityCount = uint32(len(capAttrs))
		if len(capAttrs) > 0 {
			sc.Capabilities = &capAttrs[0]
		}
		if err := attrs.Update(procThreadAttributeSecurityCapabilities, unsafe.Pointer(&sc), unsafe.Sizeof(sc)); err != nil {
			die("security capabilities attribute: " + err.Error())
		}
	}

	exe, err := filepath.Abs(prog[0])
	if err != nil {
		die(err.Error())
	}
	cmdline, _ := windows.UTF16PtrFromString(quoteArgs(append([]string{exe}, prog[1:]...)))
	app, _ := windows.UTF16PtrFromString(exe)
	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput, si.StdOutput, si.StdErr = windows.Stdin, windows.Stdout, windows.Stderr
	var pi windows.ProcessInformation
	dir, _ := windows.UTF16PtrFromString(c.state)
	env := envBlock(append(os.Environ(), "QUILTMESH_STATE_DIR="+c.state))
	if err := windows.CreateProcess(app, cmdline, nil, nil, true,
		windows.CREATE_SUSPENDED|windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT,
		env, dir, &si.StartupInfo, &pi); err != nil {
		die("CreateProcess: " + err.Error())
	}
	defer windows.CloseHandle(pi.Process)
	defer windows.CloseHandle(pi.Thread)
	inJob, _ := isProcessInJob(pi.Process, job)
	fmt.Fprintf(os.Stderr, "qm-s5: pid %d started (in job: %v, appcontainer: %v)\n", pi.ProcessId, inJob, !c.noAC)
	start := time.Now()
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		die(err.Error())
	}
	wait := uint32(windows.INFINITE)
	if c.timeout > 0 {
		wait = uint32(c.timeout / time.Millisecond)
	}
	exited := make(chan uint32, 1)
	go func() {
		ev, _ := windows.WaitForSingleObject(pi.Process, wait)
		exited <- ev
	}()
	var ev uint32
	select {
	case ev = <-exited:
	case at := <-limitHit:
		_ = windows.TerminateJobObject(job, 3)
		_, _ = windows.WaitForSingleObject(pi.Process, 5000)
		fmt.Fprintf(os.Stderr, "qm-s5: job hit its memory limit; job terminated %d ms after the notice\n", time.Since(at).Milliseconds())
		ev = 0
	}
	if ev == uint32(windows.WAIT_TIMEOUT) {
		fmt.Fprintf(os.Stderr, "qm-s5: still running after %s; terminating the job\n", c.timeout)
		_ = windows.TerminateJobObject(job, 1)
		_, _ = windows.WaitForSingleObject(pi.Process, 5000)
	}
	wall := time.Since(start)
	var code uint32
	_ = windows.GetExitCodeProcess(pi.Process, &code)
	reportJob(job, wall, c.acctOut)
	return int(code)
}

// reportJob prints the job's CPU share and peak memory.
func reportJob(job windows.Handle, wall time.Duration, out string) {
	var acct jobAccounting
	if err := windows.QueryInformationJobObject(job, jobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&acct)), uint32(unsafe.Sizeof(acct)), nil); err != nil {
		fmt.Fprintln(os.Stderr, "accounting:", err)
		return
	}
	var ext windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	_ = windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&ext)), uint32(unsafe.Sizeof(ext)), nil)
	cpu := time.Duration(acct.TotalUserTime+acct.TotalKernelTime) * 100
	share := 100 * cpu.Seconds() / wall.Seconds() / float64(runtime.NumCPU())
	line := fmt.Sprintf("JOB cpu %.2fs wall %.2fs cpus %d share %.1f%% peak-mem %d MiB", cpu.Seconds(), wall.Seconds(), runtime.NumCPU(), share, ext.PeakJobMemoryUsed>>20)
	fmt.Fprintln(os.Stderr, line)
	if out != "" {
		_ = os.WriteFile(out, []byte(line+"\n"), 0o644)
	}
}

func envBlock(env []string) *uint16 {
	var b []uint16
	for _, e := range env {
		u, _ := windows.UTF16FromString(e)
		b = append(b, u...)
	}
	b = append(b, 0)
	return &b[0]
}

func keys() []string {
	var k []string
	for n := range capabilitySIDs {
		k = append(k, n)
	}
	return k
}

var _ = errors.New

type jobCompletionPort struct {
	Key  uintptr
	Port windows.Handle
}

const (
	jobMsgProcessMemoryLimit = 9
	jobMsgJobMemoryLimit     = 10
)

func watchJob(job windows.Handle, limitHit chan<- time.Time) error {
	port, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 1)
	if err != nil {
		return err
	}
	assoc := jobCompletionPort{Key: 1, Port: port}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectAssociateCompletionPortInformation, uintptr(unsafe.Pointer(&assoc)), uint32(unsafe.Sizeof(assoc))); err != nil {
		return err
	}
	go func() {
		for {
			var msg uint32
			var key uintptr
			var ov *windows.Overlapped
			if err := windows.GetQueuedCompletionStatus(port, &msg, &key, &ov, windows.INFINITE); err != nil {
				return
			}
			if msg == jobMsgJobMemoryLimit || msg == jobMsgProcessMemoryLimit {
				select {
				case limitHit <- time.Now():
				default:
				}
			}
		}
	}()
	return nil
}
