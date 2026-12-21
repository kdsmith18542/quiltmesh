//go:build windows

package winpipe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// DaemonContainerName is the stable AppContainer profile name for the daemon.
// Using a stable name keeps the container SID stable so the installer's
// inbound firewall rule (if added later) and named-pipe ACLs keep working
// across launches.
const DaemonContainerName = "quiltmesh.daemon"

var (
	userenv                       = windows.NewLazySystemDLL("userenv.dll")
	procCreateAppContainerProfile = userenv.NewProc("CreateAppContainerProfile")
	procDeriveAppContainerSid     = userenv.NewProc("DeriveAppContainerSidFromAppContainerName")
)

// ContainerSID creates or reuses the AppContainer profile and returns its SID.
func ContainerSID(name string) (*windows.SID, error) {
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	var sid *windows.SID
	r, _, _ := procCreateAppContainerProfile.Call(
		uintptr(unsafe.Pointer(n)),
		uintptr(unsafe.Pointer(n)),
		uintptr(unsafe.Pointer(n)),
		0, 0,
		uintptr(unsafe.Pointer(&sid)),
	)
	if r == 0 {
		if sid == nil {
			return nil, errors.New("CreateAppContainerProfile returned nil SID")
		}
		return sid, nil
	}
	// HRESULT_FROM_WIN32(ERROR_ALREADY_EXISTS) = 0x800700B7
	if uint32(r) != 0x800700B7 {
		return nil, fmt.Errorf("CreateAppContainerProfile: 0x%x", uint32(r))
	}
	r, _, _ = procDeriveAppContainerSid.Call(uintptr(unsafe.Pointer(n)), uintptr(unsafe.Pointer(&sid)))
	if r != 0 || sid == nil {
		return nil, fmt.Errorf("DeriveAppContainerSidFromAppContainerName: 0x%x", uint32(r))
	}
	return sid, nil
}

// CurrentUserSIDString returns the current token's user SID in string form.
func CurrentUserSIDString() (string, error) {
	tok, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return "", err
	}
	defer tok.Close()
	u, err := tok.GetTokenUser()
	if err != nil {
		return "", err
	}
	sid := u.User.Sid.String()
	if sid == "" {
		return "", errors.New("empty current user SID")
	}
	return sid, nil
}

func validSIDString(s string) bool {
	if !strings.HasPrefix(s, "S-1-") || len(s) < 5 || len(s) > 184 {
		return false
	}
	for i, c := range s {
		if c == '-' || (c >= '0' && c <= '9') {
			continue
		}
		if c == 'S' && i == 0 {
			continue
		}
		return false
	}
	return true
}

// PipeSDDL builds the protected DACL for a Quiltmesh pipe: full access for
// the current user and, when containerSID is non-empty, the daemon
// AppContainer SID. No other user or package gets access.
func PipeSDDL(containerSID string) (string, error) {
	user, err := CurrentUserSIDString()
	if err != nil {
		return "", err
	}
	if !validSIDString(user) {
		return "", errors.New("invalid current user SID")
	}
	sddl := "D:P(A;;GA;;;" + user + ")"
	if containerSID != "" {
		if !validSIDString(containerSID) {
			return "", errors.New("invalid container SID")
		}
		sddl += "(A;;GA;;;" + containerSID + ")"
	}
	return sddl, nil
}

// ValidatePipeName restricts a supervisor-generated pipe name to safe ASCII
// characters so it cannot escape the pipe namespace.
func ValidatePipeName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 96 {
		return "", errors.New("invalid pipe name length")
	}
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			return "", fmt.Errorf("invalid character %q in pipe name", c)
		}
	}
	return name, nil
}

// InsideContainerPipePath is the pipe path an AppContainer process must use
// to create a pipe in its own namespace (S5 finding: a plain \\.\pipe\name is
// refused inside an AppContainer).
func InsideContainerPipePath(name string) string {
	return `\\.\pipe\LOCAL\` + name
}

// GlobalPipePath is the global named-pipe path used outside AppContainer.
func GlobalPipePath(name string) string {
	return `\\.\pipe\` + name
}

// OutsideContainerPipePath is the path an outside client uses to open a pipe
// created by the named AppContainer process (S5 pipe-prefix finding).
func OutsideContainerPipePath(sessionID uint32, containerSID, name string) string {
	return fmt.Sprintf(`\\.\pipe\Sessions\%d\AppContainerNamedObjects\%s\%s`, sessionID, containerSID, name)
}

// SessionID returns the current Windows session identifier.
func SessionID() (uint32, error) {
	var sid uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sid); err != nil {
		return 0, err
	}
	return sid, nil
}

// ListenPipe creates a byte-mode named-pipe listener with the given SDDL.
func ListenPipe(path, sddl string) (net.Listener, error) {
	if !strings.HasPrefix(strings.ToLower(path), `\\.\pipe\`) {
		return nil, fmt.Errorf("not a named pipe path: %q", path)
	}
	return winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: sddl})
}

// DialPipe opens a client connection to a named pipe.
func DialPipe(path string, timeout time.Duration) (net.Conn, error) {
	if timeout <= 0 {
		return winio.DialPipeContext(context.Background(), path)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return winio.DialPipeContext(ctx, path)
}

// DialPipeContext opens a client connection using ctx cancellation.
func DialPipeContext(ctx context.Context, path string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, path)
}

const fileAllAccess = 0x001F01FF

// expandFileMask maps generic access bits to the concrete file rights they
// imply, so inherited ACEs (e.g. RX from Program Files) can be compared with
// a requested GENERIC_READ/GENERIC_EXECUTE mask.
func expandFileMask(mask uint32) uint32 {
	if mask&windows.GENERIC_ALL != 0 {
		return (mask | fileAllAccess) &^ (windows.GENERIC_READ | windows.GENERIC_WRITE | windows.GENERIC_EXECUTE)
	}
	out := mask &^ (windows.GENERIC_READ | windows.GENERIC_WRITE | windows.GENERIC_EXECUTE)
	if mask&windows.GENERIC_READ != 0 {
		out |= windows.FILE_GENERIC_READ
	}
	if mask&windows.GENERIC_WRITE != 0 {
		out |= windows.FILE_GENERIC_WRITE
	}
	if mask&windows.GENERIC_EXECUTE != 0 {
		out |= windows.FILE_GENERIC_EXECUTE
	}
	return out
}

var allApplicationPackagesSID = "S-1-15-2-1"

// daclAllowsFileAccess reports whether dacl already grants mask on the object
// itself to sid (or to the built-in ALL APPLICATION PACKAGES group that every
// AppContainer token carries). It is used when the caller is not allowed to
// rewrite the DACL, such as an ordinary user launching an app installed under
// Program Files.
func daclAllowsFileAccess(dacl *windows.ACL, sid *windows.SID, mask windows.ACCESS_MASK) bool {
	if dacl == nil || sid == nil {
		return false
	}
	allApps, _ := windows.StringToSid(allApplicationPackagesSID)
	need := expandFileMask(uint32(mask))
	if need == 0 {
		return false
	}
	var allow, deny uint32
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil || ace == nil {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE && ace.Header.AceType != windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		aceSID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !aceSID.Equals(sid) && (allApps == nil || !aceSID.Equals(allApps)) {
			continue
		}
		effective := expandFileMask(uint32(ace.Mask))
		if ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE {
			allow |= effective
		} else {
			deny |= effective
		}
	}
	return allow&need == need && deny&need == 0
}

// GrantPath adds an inheritable allow ACE for sid on path.
func GrantPath(path string, sid *windows.SID, mask windows.ACCESS_MASK) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	sd, err := windows.GetNamedSecurityInfo(abs, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("GetNamedSecurityInfo(%s): %w", abs, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("DACL(%s): %w", abs, err)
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
		return fmt.Errorf("ACLFromEntries(%s): %w", abs, err)
	}
	if err := windows.SetNamedSecurityInfo(abs, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, nacl, nil); err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && daclAllowsFileAccess(dacl, sid, mask) {
			return nil
		}
		return fmt.Errorf("SetNamedSecurityInfo(%s): %w", abs, err)
	}
	return nil
}

// GrantTree applies GrantPath to path and every existing entry below it so
// files created before the AppContainer profile existed are also accessible.
func GrantTree(root string, sid *windows.SID, mask windows.ACCESS_MASK) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(root); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if err := GrantPath(p, sid, mask); err != nil {
			return err
		}
		return nil
	})
}
