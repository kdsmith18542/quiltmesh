//go:build windows

// Package securefile checks that private files are not group/world
// accessible. Unix uses mode bits; Windows checks the file DACL for broad
// principals (Everyone/Users/Authenticated Users/Anonymous/Interactive).
package securefile

import (
	"os"
	"regexp"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procConvertSecurityDescriptorToStringSecurityDescriptor = windows.NewLazySystemDLL("advapi32.dll").NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW")

func sddlOf(path string) (string, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "", err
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
		return "", os.ErrInvalid
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out)))
	return strings.ToUpper(windows.UTF16PtrToString(out)), nil
}

func Private(path string, info os.FileInfo) bool {
	if info != nil && !info.Mode().IsRegular() {
		return false
	}
	sddl, err := sddlOf(path)
	if err != nil {
		return false
	}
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

var packageSIDRE = regexp.MustCompile(`S-1-15-2-[0-9-]+`)

// Restrict replaces path's DACL with a protected owner-only ACL (the current
// user, SYSTEM and Administrators), so files created in inherited broad
// directories such as %TEMP% are private. An existing AppContainer package
// SID ACE is kept so a daemon inside its AppContainer can still reach its
// own state files.
func Restrict(path string) error {
	tok, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return err
	}
	u, err := tok.GetTokenUser()
	tok.Close()
	if err != nil {
		return err
	}
	sddl := "D:P(A;;FA;;;" + u.User.Sid.String() + ")(A;;FA;;;SY)(A;;FA;;;BA)"
	if existing, err := sddlOf(path); err == nil {
		seen := map[string]bool{}
		for _, sid := range packageSIDRE.FindAllString(existing, -1) {
			if !seen[sid] {
				seen[sid] = true
				sddl += "(A;;FA;;;" + sid + ")"
			}
		}
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
}
