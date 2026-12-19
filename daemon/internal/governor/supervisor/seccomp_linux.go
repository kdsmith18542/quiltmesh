//go:build linux

package supervisor

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// denyMPTCP installs the S5 seccomp filter that makes
// socket(..., IPPROTO_MPTCP) fail with EPROTONOSUPPORT. Landlock ABI <= 8
// checks TCP bind/connect rules only for IPPROTO_TCP, so MPTCP could bypass
// them; Go's net package falls back to plain TCP when MPTCP is refused.
func denyMPTCP() error {
	var arch, sysSocket uint32
	switch runtime.GOARCH {
	case "amd64":
		arch, sysSocket = 0xc000003e, 41 // AUDIT_ARCH_X86_64
	case "arm64":
		arch, sysSocket = 0xc00000b7, 198 // AUDIT_ARCH_AARCH64
	default:
		return fmt.Errorf("denyMPTCP: unsupported arch %s", runtime.GOARCH)
	}
	const (
		ldW   = 0x20 // BPF_LD|BPF_W|BPF_ABS
		jeqK  = 0x15 // BPF_JMP|BPF_JEQ|BPF_K
		retK  = 0x06 // BPF_RET|BPF_K
		allow = 0x7fff0000
		errno = 0x00050000 | uint32(syscall.EPROTONOSUPPORT)
		kill  = 0x80000000 // SECCOMP_RET_KILL_PROCESS
		mptcp = 262
	)
	type ins struct {
		code   uint16
		jt, jf uint8
		k      uint32
	}
	prog := []ins{
		{ldW, 0, 0, 4},          // arch
		{jeqK, 1, 0, arch},      // native arch -> continue
		{retK, 0, 0, kill},      // foreign arch (x32 tricks) -> kill
		{ldW, 0, 0, 0},          // nr
		{jeqK, 0, 3, sysSocket}, // socket()? else allow
		{ldW, 0, 0, 32},         // args[2] (protocol), low 32 bits
		{jeqK, 0, 1, mptcp},     // MPTCP? else allow
		{retK, 0, 0, errno},
		{retK, 0, 0, allow},
	}
	fprog := struct {
		n   uint16
		_   [6]byte
		ptr *ins
	}{n: uint16(len(prog)), ptr: &prog[0]}
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, 38 /* PR_SET_NO_NEW_PRIVS */, 1, 0, 0, 0, 0); e != 0 {
		return e
	}
	// seccomp(SECCOMP_SET_MODE_FILTER, SECCOMP_FILTER_FLAG_TSYNC, prog)
	if _, _, e := syscall.RawSyscall(317, 1, 1, uintptr(unsafe.Pointer(&fprog))); e != 0 {
		return fmt.Errorf("seccomp: %v", e)
	}
	runtime.KeepAlive(prog)
	return nil
}
