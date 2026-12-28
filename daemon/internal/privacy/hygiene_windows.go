//go:build windows

package privacy

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Microsoft documents that SetErrorMode is inherited by child processes (see
// CreateProcess and SetErrorMode). WerSetFlags applies to the current process
// only, so callers that start child programs (sidecar, llama-server, Skippy,
// stage helpers) must call DisableCoreDumps before spawning them.
const (
	werFaultReportingFlagNoHeap                  = 0x0001
	werFaultReportingFlagDisableThreadSuspension = 0x0004
	werFaultReportingNoUI                        = 0x0020
	werFaultReportingDisableSnapshotCrash        = 0x0080
	werFaultReportingDisableSnapshotHang         = 0x0100
)

var (
	procGetErrorMode = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetErrorMode")
	procWerGetFlags  = windows.NewLazySystemDLL("kernel32.dll").NewProc("WerGetFlags")
	procWerSetFlags  = windows.NewLazySystemDLL("kernel32.dll").NewProc("WerSetFlags")
)

// DisableCoreDumps suppresses Windows Error Reporting crash dumps and error
// dialogs for this process, and suppresses error dialogs for child programs
// through the inherited process error mode. It is best effort at the Windows
// API level: an administrator-configured debugger or external dump collector
// is outside the process's control, so callers report an error without
// prompt content.
func DisableCoreDumps() error {
	const wantMode = uint32(windows.SEM_FAILCRITICALERRORS | windows.SEM_NOGPFAULTERRORBOX | windows.SEM_NOOPENFILEERRORBOX)
	mode := wantMode
	if r1, _, _ := procGetErrorMode.Call(); r1 != 0 {
		// Preserve unrelated flags (for example SEM_NOALIGNMENTFAULTEXCEPT).
		mode |= uint32(r1)
	}
	windows.SetErrorMode(mode)

	var flags uint32
	r1, _, _ := procWerGetFlags.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&flags)))
	if uint32(r1)>>31 != 0 {
		flags = 0
	}
	flags &^= 0x0010 // WER_FAULT_REPORTING_ALWAYS_SHOW_UI
	flags |= werFaultReportingFlagNoHeap |
		werFaultReportingFlagDisableThreadSuspension |
		werFaultReportingNoUI |
		werFaultReportingDisableSnapshotCrash |
		werFaultReportingDisableSnapshotHang
	r1, _, _ = procWerSetFlags.Call(uintptr(flags))
	if uint32(r1)>>31 != 0 {
		return fmt.Errorf("privacy: WerSetFlags failed: 0x%08x", uint32(r1))
	}
	return nil
}

func windowsErrorMode() uint32 {
	r1, _, _ := procGetErrorMode.Call()
	return uint32(r1)
}

func windowsWERFlags() (uint32, error) {
	var flags uint32
	r1, _, _ := procWerGetFlags.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&flags)))
	if uint32(r1)>>31 != 0 {
		return 0, fmt.Errorf("privacy: WerGetFlags failed: 0x%08x", uint32(r1))
	}
	return flags, nil
}

func setWindowsWERFlags(flags uint32) error {
	r1, _, _ := procWerSetFlags.Call(uintptr(flags))
	if uint32(r1)>>31 != 0 {
		return fmt.Errorf("privacy: WerSetFlags failed: 0x%08x", uint32(r1))
	}
	return nil
}
