//go:build windows

// Package securefile checks that private files are not group/world
// accessible. Unix uses mode bits; Windows checks the file DACL for broad
// principals (Everyone/Users/Authenticated Users/Anonymous/Interactive).
package securefile

import (
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procConvertSecurityDescriptorToStringSecurityDescriptor = windows.NewLazySystemDLL("advapi32.dll").NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW")

func Private(path string, info os.FileInfo) bool {
	if info != nil && !info.Mode().IsRegular() {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	var out *uint16
	var outLen uint32
	r, _, _ := procConvertSecurityDescriptorToStringSecurityDescriptor.Call(
		uintptr(unsafe.Pointer(sd)),
		1,
		uintptr(windows.DACL_SECURITY_INFORMATION),
		uintptr(unsafe.Pointer(&out)),
		uintptr(unsafe.Pointer(&outLen)),
	)
	if r == 0 || out == nil {
		return false
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out)))
	sddl := strings.ToUpper(windows.UTF16PtrToString(out))
	if !strings.Contains(sddl, "D:") {
		return false
	}
	for _, broad := range []string{
		";;;WD)", ";;;BU)", ";;;AU)", ";;;AN)", ";;;IU)", ";;;BG)", ";;;SU)", ";;;S-1-1-0)",
	} {
		if strings.Contains(sddl, broad) {
			return false
		}
	}
	return true
}
