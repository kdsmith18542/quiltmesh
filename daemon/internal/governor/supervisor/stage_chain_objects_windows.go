//go:build windows

package supervisor

import (
	"fmt"
	"runtime"
	"strings"
	"unsafe"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
	"golang.org/x/sys/windows"
)

var (
	procNtOpenDirectoryObject    = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtOpenDirectoryObject")
	procNtOpenSymbolicLinkObject = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtOpenSymbolicLinkObject")
	procNtSetSecurityObject      = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtSetSecurityObject")
	procConvertStringToSD        = windows.NewLazySystemDLL("advapi32.dll").NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
)

const (
	// DIRECTORY_QUERY | DIRECTORY_TRAVERSE | READ_CONTROL, matching the
	// Everyone ACE on \GLOBAL??.
	chainObjectDirAccess = 0x00020003
	// SYMBOLIC_LINK_QUERY | READ_CONTROL, matching the Everyone ACE on the
	// drive and MountPointManager links.
	chainObjectLinkAccess = 0x00020001
)

// grantChainStageObjectNamespaceAccess lets the daemon package SID resolve
// DOS paths from an AppContainer token on Windows 10. GetFinalPathNameByHandle
// with VOLUME_NAME_DOS (used by Rust's std::fs::canonicalize) resolves the
// drive letter through the object namespace, whose \GLOBAL?? directory, drive
// links and MountPointManager device have no AppContainer ACE by default.
// Without this, Skippy fails to canonicalize its runtime bundle even though
// every directory on the path is readable.
func grantChainStageObjectNamespaceAccess(pkg *windows.SID) error {
	if pkg == nil {
		return fmt.Errorf("missing package SID")
	}
	openDir := func(name string) objectOpener {
		return func(access uint32) (windows.Handle, uint32) {
			u, err := windows.UTF16FromString(name)
			if err != nil {
				return 0, 0xC0000001
			}
			us := windows.NTUnicodeString{
				Length:        uint16((len(u) - 1) * 2),
				MaximumLength: uint16(len(u) * 2),
				Buffer:        &u[0],
			}
			oa := windows.OBJECT_ATTRIBUTES{
				Length:     uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
				ObjectName: &us,
				Attributes: windows.OBJ_CASE_INSENSITIVE,
			}
			var h windows.Handle
			status, _, _ := procNtOpenDirectoryObject.Call(
				uintptr(unsafe.Pointer(&h)), uintptr(access), uintptr(unsafe.Pointer(&oa)))
			runtime.KeepAlive(u)
			runtime.KeepAlive(us)
			runtime.KeepAlive(oa)
			return h, uint32(status)
		}
	}
	openLink := func(name string) objectOpener {
		return func(access uint32) (windows.Handle, uint32) {
			u, err := windows.UTF16FromString(name)
			if err != nil {
				return 0, 0xC0000001
			}
			us := windows.NTUnicodeString{
				Length:        uint16((len(u) - 1) * 2),
				MaximumLength: uint16(len(u) * 2),
				Buffer:        &u[0],
			}
			oa := windows.OBJECT_ATTRIBUTES{
				Length:     uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
				ObjectName: &us,
				Attributes: windows.OBJ_CASE_INSENSITIVE,
			}
			var h windows.Handle
			status, _, _ := procNtOpenSymbolicLinkObject.Call(
				uintptr(unsafe.Pointer(&h)), uintptr(access), uintptr(unsafe.Pointer(&oa)))
			runtime.KeepAlive(u)
			runtime.KeepAlive(us)
			runtime.KeepAlive(oa)
			return h, uint32(status)
		}
	}
	for _, name := range []string{`\GLOBAL??`, `\??`} {
		if err := ensureObjectACE(openDir(name), chainObjectDirAccess, pkg, "CCDCRC"); err != nil {
			return fmt.Errorf("object directory %s: %w", name, err)
		}
	}
	if err := ensureObjectACE(openLink(`\GLOBAL??\MountPointManager`), chainObjectLinkAccess, pkg, "CCRC"); err != nil {
		return fmt.Errorf("MountPointManager link: %w", err)
	}
	for c := byte('A'); c <= byte('Z'); c++ {
		open := openLink(`\GLOBAL??\` + string(c) + `:`)
		h, status := open(chainObjectLinkAccess | windows.READ_CONTROL)
		if status != 0 {
			// Drive letters that do not exist need no ACE.
			continue
		}
		windows.CloseHandle(h)
		if err := ensureObjectACE(open, chainObjectLinkAccess, pkg, "CCRC"); err != nil {
			return fmt.Errorf("drive %c: %w", c, err)
		}
	}
	deviceName, _ := windows.UTF16PtrFromString(`\\.\MountPointManager`)
	openDevice := func(access uint32) (windows.Handle, uint32) {
		h, err := windows.CreateFile(deviceName, access,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			return 0, uint32(windows.ERROR_ACCESS_DENIED)
		}
		return h, 0
	}
	if err := ensureObjectACE(openDevice, windows.FILE_GENERIC_READ, pkg, "FR"); err != nil {
		return fmt.Errorf("MountPointManager device: %w", err)
	}
	return nil
}

type objectOpener func(access uint32) (windows.Handle, uint32)

func ensureObjectACE(open objectOpener, baseAccess uint32, pkg *windows.SID, rights string) error {
	h, status := open(baseAccess | windows.READ_CONTROL | windows.WRITE_DAC)
	if status == 0 {
		defer windows.CloseHandle(h)
		return ensureKernelObjectACE(h, pkg, rights)
	}
	// Without WRITE_DAC, accept objects that already let AppContainers in.
	// Only READ_CONTROL is requested: the MountPointManager device grants an
	// ordinary user execute but not file-read rights.
	h, readStatus := open(windows.READ_CONTROL)
	if readStatus != 0 {
		return fmt.Errorf("open status %#x", status)
	}
	defer windows.CloseHandle(h)
	ok, err := kernelObjectAllowsPackage(h, pkg)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	return fmt.Errorf("open for DACL update status %#x", status)
}

func kernelObjectDACL(h windows.Handle) (string, error) {
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "", fmt.Errorf("GetSecurityInfo: %w", err)
	}
	var p *uint16
	var n uint32
	r, _, errno := procConvertSDToString.Call(
		uintptr(unsafe.Pointer(sd)), chainSDDLRevision,
		uintptr(chainDACLSecurityInformation),
		uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return "", fmt.Errorf("ConvertSecurityDescriptorToStringSecurityDescriptor: %w", errno)
	}
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(p))))
	return windows.UTF16PtrToString(p), nil
}

func kernelObjectAllowsPackage(h windows.Handle, pkg *windows.SID) (bool, error) {
	sddl, err := kernelObjectDACL(h)
	if err != nil {
		return false, err
	}
	return strings.Contains(sddl, ";"+pkg.String()+")") ||
		strings.Contains(sddl, ";AC)") ||
		strings.Contains(sddl, ";S-1-15-2-1)"), nil
}

func ensureKernelObjectACE(h windows.Handle, pkg *windows.SID, rights string) error {
	sddl, err := kernelObjectDACL(h)
	if err != nil {
		return err
	}
	if strings.Contains(sddl, ";"+pkg.String()+")") ||
		strings.Contains(sddl, ";AC)") ||
		strings.Contains(sddl, ";S-1-15-2-1)") {
		return nil
	}
	newSDDL := sddl + "(A;;" + rights + ";;;" + pkg.String() + ")"
	u, err := windows.UTF16PtrFromString(newSDDL)
	if err != nil {
		return err
	}
	var sd uintptr
	r, _, errno := procConvertStringToSD.Call(
		uintptr(unsafe.Pointer(u)), chainSDDLRevision, uintptr(unsafe.Pointer(&sd)), 0)
	runtime.KeepAlive(u)
	if r == 0 {
		return fmt.Errorf("ConvertStringSecurityDescriptorToSecurityDescriptor: %w", errno)
	}
	defer windows.LocalFree(windows.Handle(sd))
	status, _, _ := procNtSetSecurityObject.Call(
		uintptr(h), uintptr(chainDACLSecurityInformation), sd)
	if uint32(status) != 0 {
		return fmt.Errorf("NtSetSecurityObject: status %#x", uint32(status))
	}
	return nil
}

// EnsureChainStageObjectNamespace grants the daemon package SID the object
// namespace access Chain stages need. It is called by the elevated helper the
// desktop app starts on Windows 10 the first time Shared mode is enabled; on
// Windows 11 the objects normally already allow AppContainers and it is a
// no-op.
func EnsureChainStageObjectNamespace() error {
	pkg, err := winpipe.ContainerSID(winpipe.DaemonContainerName)
	if err != nil {
		return err
	}
	return grantChainStageObjectNamespaceAccess(pkg)
}
