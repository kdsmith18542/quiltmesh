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
type bpfIns struct {
	code   uint16
	jt, jf uint8
	k      uint32
}

const (
	bpfLdW   = 0x20 // BPF_LD|BPF_W|BPF_ABS
	bpfJeqK  = 0x15 // BPF_JMP|BPF_JEQ|BPF_K
	bpfRetK  = 0x06 // BPF_RET|BPF_K
	bpfAllow = 0x7fff0000
	bpfKill  = 0x80000000 // SECCOMP_RET_KILL_PROCESS
)

func seccompErrno(err syscall.Errno) uint32 {
	return 0x00050000 | uint32(err)
}

func nativeAuditArch() (uint32, error) {
	switch runtime.GOARCH {
	case "amd64":
		return 0xc000003e, nil // AUDIT_ARCH_X86_64
	case "arm64":
		return 0xc00000b7, nil // AUDIT_ARCH_AARCH64
	default:
		return 0, fmt.Errorf("seccomp: unsupported arch %s", runtime.GOARCH)
	}
}

func installSeccompFilter(prog []bpfIns) error {
	fprog := struct {
		n   uint16
		_   [6]byte
		ptr *bpfIns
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

func denyMPTCP() error {
	arch, err := nativeAuditArch()
	if err != nil {
		return err
	}
	var sysSocket uint32
	switch runtime.GOARCH {
	case "amd64":
		sysSocket = 41
	case "arm64":
		sysSocket = 198
	}
	const mptcp = 262
	prog := []bpfIns{
		{bpfLdW, 0, 0, 4},          // arch
		{bpfJeqK, 1, 0, arch},      // native arch -> continue
		{bpfRetK, 0, 0, bpfKill},   // foreign arch (x32 tricks) -> kill
		{bpfLdW, 0, 0, 0},          // nr
		{bpfJeqK, 0, 3, sysSocket}, // socket()? else allow
		{bpfLdW, 0, 0, 32},         // args[2] (protocol), low 32 bits
		{bpfJeqK, 0, 1, mptcp},     // MPTCP? else allow
		{bpfRetK, 0, 0, seccompErrno(syscall.EPROTONOSUPPORT)},
		{bpfRetK, 0, 0, bpfAllow},
	}
	return installSeccompFilter(prog)
}

const (
	bpfAndK         = 0x54 // BPF_ALU|BPF_AND|BPF_K
	sysIOUringSetup = 425  // same number on amd64 and arm64
	afUnix, afInet  = 1, 2
	afInet6         = 10
	sockStream      = 1
	ipprotoTCP      = 6
	seccompArg0Low  = 16 // seccomp_data.args[0], low 32 bits (little endian)
	seccompArg1Low  = 24
	seccompArg2Low  = 32
	socketTypeMask  = 0xf // strips SOCK_NONBLOCK/SOCK_CLOEXEC
)

// workerSocketProgram builds the filter for Shared-mode workers. socket() is
// allowed only for AF_UNIX and for TCP over AF_INET/AF_INET6, which Landlock
// confines to the worker's ports; UDP, raw, netlink and MPTCP sockets are
// refused (MPTCP with EPROTONOSUPPORT, so runtimes fall back to plain TCP).
// io_uring_setup is refused too: io_uring can open sockets without calling
// socket(), which the filter would never see.
func workerSocketProgram(arch, sysSocket uint32) []bpfIns {
	return []bpfIns{
		{bpfLdW, 0, 0, 4},                // 0: arch
		{bpfJeqK, 1, 0, arch},            // 1: native -> 3
		{bpfRetK, 0, 0, bpfKill},         // 2
		{bpfLdW, 0, 0, 0},                // 3: nr
		{bpfJeqK, 0, 1, sysIOUringSetup}, // 4: io_uring_setup? -> 5 else 6
		{bpfRetK, 0, 0, seccompErrno(syscall.EPERM)},
		{bpfJeqK, 1, 0, sysSocket}, // 6: socket? -> 8
		{bpfRetK, 0, 0, bpfAllow},  // 7: any other syscall
		{bpfLdW, 0, 0, seccompArg0Low},
		{bpfJeqK, 0, 1, afUnix}, // 9: AF_UNIX -> 10 else 11
		{bpfRetK, 0, 0, bpfAllow},
		{bpfJeqK, 2, 0, afInet},  // 11: AF_INET -> 14
		{bpfJeqK, 1, 0, afInet6}, // 12: AF_INET6 -> 14
		{bpfRetK, 0, 0, seccompErrno(syscall.EAFNOSUPPORT)},
		{bpfLdW, 0, 0, seccompArg1Low}, // 14: type
		{bpfAndK, 0, 0, socketTypeMask},
		{bpfJeqK, 1, 0, sockStream}, // 16: stream -> 18
		{bpfRetK, 0, 0, seccompErrno(syscall.EPERM)},
		{bpfLdW, 0, 0, seccompArg2Low}, // 18: protocol
		{bpfJeqK, 2, 0, 0},             // 19: default -> 22
		{bpfJeqK, 1, 0, ipprotoTCP},    // 20: TCP -> 22
		{bpfRetK, 0, 0, seccompErrno(syscall.EPROTONOSUPPORT)},
		{bpfRetK, 0, 0, bpfAllow},
	}
}

// restrictWorkerSockets installs workerSocketProgram.
func restrictWorkerSockets() error {
	arch, err := nativeAuditArch()
	if err != nil {
		return err
	}
	var sysSocket uint32
	switch runtime.GOARCH {
	case "amd64":
		sysSocket = 41
	case "arm64":
		sysSocket = 198
	}
	return installSeccompFilter(workerSocketProgram(arch, sysSocket))
}

// stageHelperSyscallNumbers lists syscalls denied in qm-stage-exec after its
// Landlock filesystem restriction is active: all sockets/networking, process
// execution, ptrace/process-memory access, namespace/mount/chroot changes,
// kernel module/keyring/BPF/perf/io_uring surfaces and reboot/swap controls.
// Thread creation (clone) and normal runtime/ONNX Runtime syscalls stay allowed.
var stageHelperSyscalls = map[string]map[string]uint32{
	"amd64": {
		"socket": 41, "connect": 42, "accept": 43, "sendto": 44, "recvfrom": 45,
		"sendmsg": 46, "recvmsg": 47, "shutdown": 48, "bind": 49, "listen": 50,
		"getsockname": 51, "getpeername": 52, "socketpair": 53, "setsockopt": 54,
		"getsockopt": 55, "accept4": 288,
		"fork": 57, "vfork": 58, "execve": 59, "execveat": 322,
		"ptrace": 101, "process_vm_readv": 310, "process_vm_writev": 311,
		"unshare": 272, "setns": 308, "mount": 165, "umount2": 166,
		"pivot_root": 155, "chroot": 161, "open_by_handle_at": 304,
		"keyctl": 250, "add_key": 248, "request_key": 249, "bpf": 321,
		"perf_event_open": 298, "userfaultfd": 323, "io_uring_setup": 425,
		"io_uring_enter": 426, "io_uring_register": 427,
		"init_module": 175, "finit_module": 313, "delete_module": 176,
		"kexec_load": 246, "kexec_file_load": 320, "reboot": 169,
		"swapon": 167, "swapoff": 168, "syslog": 103, "acct": 163,
		"quotactl": 179, "sethostname": 170, "setdomainname": 171,
	},
	"arm64": {
		"socket": 198, "bind": 200, "listen": 201, "accept": 202, "connect": 203,
		"getsockname": 204, "getpeername": 205, "sendto": 206, "recvfrom": 207,
		"setsockopt": 208, "getsockopt": 209, "shutdown": 210, "sendmsg": 211,
		"recvmsg": 212, "socketpair": 199, "accept4": 242,
		"execve": 221, "execveat": 281,
		"ptrace": 117, "process_vm_readv": 270, "process_vm_writev": 271,
		"unshare": 97, "setns": 268, "mount": 40, "umount2": 39,
		"pivot_root": 41, "chroot": 51, "open_by_handle_at": 265,
		"keyctl": 219, "add_key": 217, "request_key": 218, "bpf": 280,
		"perf_event_open": 241, "userfaultfd": 282, "io_uring_setup": 425,
		"io_uring_enter": 426, "io_uring_register": 427,
		"init_module": 105, "finit_module": 273, "delete_module": 106,
		"kexec_load": 104, "kexec_file_load": 294, "reboot": 142,
		"swapon": 224, "swapoff": 225, "syslog": 116, "acct": 89,
		"quotactl": 60, "sethostname": 161, "setdomainname": 162,
	},
}

func denyStageHelperSyscalls(allowUnixSocket bool) error {
	arch, err := nativeAuditArch()
	if err != nil {
		return err
	}
	table := stageHelperSyscalls[runtime.GOARCH]
	if len(table) == 0 {
		return fmt.Errorf("seccomp: no stage syscall table for %s", runtime.GOARCH)
	}
	names := make([]string, 0, len(table))
	unixSocketSyscalls := map[string]bool{
		"socket": true, "socketpair": true, "bind": true, "connect": true,
		"accept": true, "accept4": true, "sendto": true, "recvfrom": true,
		"sendmsg": true, "recvmsg": true, "shutdown": true, "getsockname": true,
		"getpeername": true, "setsockopt": true, "getsockopt": true, "listen": true,
	}
	for name := range table {
		if allowUnixSocket && unixSocketSyscalls[name] {
			continue
		}
		names = append(names, name)
	}
	// Stable order is not required for correctness, but deterministic output
	// makes tests and diagnostics easier to compare.
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	prog := []bpfIns{
		{bpfLdW, 0, 0, 4},
		{bpfJeqK, 1, 0, arch},
		{bpfRetK, 0, 0, bpfKill},
		{bpfLdW, 0, 0, 0},
	}
	errno := uint32(0x00050000 | uint32(syscall.EPERM))
	for _, name := range names {
		nr := table[name]
		if nr == 0 {
			continue
		}
		prog = append(prog,
			bpfIns{bpfJeqK, 0, 1, nr},
			bpfIns{bpfRetK, 0, 0, errno},
		)
	}
	if allowUnixSocket {
		// Allow AF_UNIX sockets only (needed by CUDA UVM IPC); every other
		// socket domain fails with EPERM. With AF_INET/AF_INET6 socket
		// creation blocked, the allowed socket syscalls cannot open network
		// sockets and Landlock still blocks filesystem/abstract scope escapes.
		for _, name := range []string{"socket", "socketpair"} {
			nr := table[name]
			if nr == 0 {
				continue
			}
			prog = append(prog,
				bpfIns{bpfJeqK, 0, 3, nr}, // socket/socketpair -> inspect domain, else allow
				bpfIns{bpfLdW, 0, 0, 16},  // args[0] low 32 bits
				bpfIns{bpfJeqK, 1, 0, 1},  // AF_UNIX -> allow
				bpfIns{bpfRetK, 0, 0, errno},
			)
		}
	}
	prog = append(prog, bpfIns{bpfRetK, 0, 0, bpfAllow})
	return installSeccompFilter(prog)
}
