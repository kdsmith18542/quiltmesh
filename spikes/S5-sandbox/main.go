//go:build linux

// S5 spike (Linux): start the daemon inside OS limits and a sandbox.
//
// Two layers:
//  1. systemd user service: cgroup v2 caps (CPUQuota, MemoryMax,
//     TasksMax) and systemd's unprivileged restrictions
//     (NoNewPrivileges, InaccessiblePaths for the D-Bus sockets,
//     RestrictNamespaces, RestrictAddressFamilies, SystemCallFilter,
//     PrivateTmp).
//  2. Landlock, applied by `qm-s5 inner` just before it execs the
//     target: file access limited to system read-only paths, the binary
//     directory and the state directory; TCP bind/connect limited to
//     listed ports; signals and abstract sockets scoped to the sandbox.
//
//	qm-s5 run   [flags] -- <program> [args...]   start <program> sandboxed
//	qm-s5 probe [flags]                          escape checks (run it via `run`)
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/landlock-lsm/go-landlock/landlock"
)

type cfg struct {
	state    string
	bins     string
	cpuPct   float64 // percent of all CPU time (06 #4: 10)
	memMiB   int
	tasks    int
	tcpBind  string // comma list
	tcpConn  string // comma list
	gpu      bool
	unit     string
	wait     bool
	extraRO  string
}

func flags(fs *flag.FlagSet, c *cfg) {
	fs.StringVar(&c.state, "state", "", "state directory (read-write)")
	fs.StringVar(&c.bins, "bins", "", "directory with the daemon, sidecar and executor binaries (read-only)")
	fs.Float64Var(&c.cpuPct, "cpu-pct", 10, "CPU cap, percent of total CPU time across all cores")
	fs.IntVar(&c.memMiB, "mem-mib", 2048, "memory cap (MiB)")
	fs.IntVar(&c.tasks, "tasks", 256, "max processes+threads")
	fs.StringVar(&c.tcpBind, "tcp-bind", "8791", "TCP ports the sandbox may bind (comma list)")
	fs.StringVar(&c.tcpConn, "tcp-connect", "443,8791", "TCP ports the sandbox may connect to (comma list)")
	fs.BoolVar(&c.gpu, "gpu", false, "allow GPU device nodes (executor)")
	fs.StringVar(&c.unit, "unit", "quiltmesh-s5", "systemd user unit name")
	fs.BoolVar(&c.wait, "wait", true, "wait for the program and pipe its output")
	fs.StringVar(&c.extraRO, "ro", "", "extra read-only paths (comma list)")
}

func (c *cfg) args() []string {
	return []string{"-state", c.state, "-bins", c.bins, "-tcp-bind", c.tcpBind, "-tcp-connect", c.tcpConn,
		"-gpu=" + strconv.FormatBool(c.gpu), "-ro", c.extraRO}
}

func main() {
	if len(os.Args) < 2 {
		die("usage: qm-s5 run|inner|probe ...")
	}
	switch os.Args[1] {
	case "run":
		run(os.Args[2:])
	case "inner":
		inner(os.Args[2:])
	case "probe":
		probe(os.Args[2:])
	case "burn":
		burn(os.Args[2:])
	case "balloon":
		balloon(os.Args[2:])
	case "mkdata":
		mkdata(os.Args[2:])
	case "p2p":
		p2p(os.Args[2:])
	default:
		die("unknown command " + os.Args[1])
	}
}

func die(s string) { fmt.Fprintln(os.Stderr, s); os.Exit(2) }

// run starts `qm-s5 inner ... -- program args` as a systemd user service.
func run(argv []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var c cfg
	flags(fs, &c)
	_ = fs.Parse(argv)
	prog := fs.Args()
	if len(prog) == 0 || c.state == "" || c.bins == "" {
		die("run: need -state, -bins and -- program")
	}
	self, _ := os.Executable()
	uid := os.Getuid()
	cpus := runtime.NumCPU()
	quota := c.cpuPct * float64(cpus) // CPUQuota is per CPU: 100% = one core
	props := []string{
		fmt.Sprintf("CPUQuota=%.0f%%", quota),
		fmt.Sprintf("MemoryMax=%dM", c.memMiB),
		"MemorySwapMax=0",
		fmt.Sprintf("TasksMax=%d", c.tasks),
		"CPUWeight=1", // lowest priority on top of the hard cap
		"IOWeight=1",
		"Nice=19",
		"NoNewPrivileges=yes",
		// whole user runtime dir: D-Bus, PipeWire, Wayland, systemd --user
		fmt.Sprintf("InaccessiblePaths=-/run/user/%d -/run/dbus -/var/run/dbus", uid),
		"PrivateTmp=yes",
		"RestrictNamespaces=yes",
		"RestrictSUIDSGID=yes",
		"LockPersonality=yes",
		"RestrictRealtime=yes",
		"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK",
		"SystemCallFilter=@system-service landlock_create_ruleset landlock_add_rule landlock_restrict_self seccomp",
		"SystemCallErrorNumber=EPERM",
		"SystemCallFilter=~@privileged @mount @debug @module @raw-io @reboot @swap @cpu-emulation @obsolete",
		"SystemCallArchitectures=native",
		"UMask=0077",
	}
	a := []string{"--user", "--unit=" + c.unit, "--collect", "--quiet", "--same-dir"}
	if c.wait {
		a = append(a, "--wait", "--pipe")
	}
	for _, p := range props {
		a = append(a, "-p", p)
	}
	a = append(a, "--setenv=QUILTMESH_STATE_DIR="+c.state, "--setenv=HOME="+os.Getenv("HOME"))
	a = append(a, self, "inner")
	a = append(a, c.args()...)
	a = append(a, "--")
	a = append(a, prog...)
	cmd := exec.Command("systemd-run", a...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		die(err.Error())
	}
}

func ports(s string) []uint16 {
	var out []uint16
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 || n > 65535 {
			die("bad port " + f)
		}
		out = append(out, uint16(n))
	}
	return out
}

func list(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// inner applies Landlock and execs the program. Landlock is inherited by
// every child (sidecar, executor) and can't be removed.
func inner(argv []string) {
	fs := flag.NewFlagSet("inner", flag.ExitOnError)
	var c cfg
	flags(fs, &c)
	_ = fs.Parse(argv)
	prog := fs.Args()
	if len(prog) == 0 {
		die("inner: no program")
	}
	ro := []string{"/usr", "/lib", "/lib64", "/bin", "/sbin", "/etc", "/proc", "/sys", c.bins}
	ro = append(ro, list(c.extraRO)...)
	self, _ := os.Executable()
	ro = append(ro, filepath.Dir(self))
	rules := []landlock.Rule{
		landlock.RODirs(ro...).IgnoreIfMissing(),
		landlock.RWDirs(c.state, "/tmp").IgnoreIfMissing(), // /tmp is private (PrivateTmp)
		landlock.RWFiles("/dev/null", "/dev/zero", "/dev/full").IgnoreIfMissing(),
		landlock.ROFiles("/dev/urandom", "/dev/random").IgnoreIfMissing(),
	}
	if c.gpu {
		// executor GPU access: render nodes and NVIDIA device files (with ioctl)
		gpuNodes, _ := filepath.Glob("/dev/nvidia*")
		rules = append(rules,
			landlock.RWDirs("/dev/dri").WithIoctlDev().IgnoreIfMissing(),
			landlock.RWFiles(gpuNodes...).WithIoctlDev().IgnoreIfMissing(),
			landlock.RODirs("/usr/share/vulkan", "/etc/vulkan").IgnoreIfMissing())
	}
	for _, p := range ports(c.tcpBind) {
		rules = append(rules, landlock.BindTCP(p))
	}
	for _, p := range ports(c.tcpConn) {
		rules = append(rules, landlock.ConnectTCP(p))
	}
	if err := landlock.V8.BestEffort().Restrict(rules...); err != nil {
		die("landlock: " + err.Error())
	}
	if err := denyMPTCP(); err != nil {
		die(err.Error())
	}
	path, err := exec.LookPath(prog[0])
	if err != nil {
		die(err.Error())
	}
	if err := syscall.Exec(path, prog, os.Environ()); err != nil {
		die("exec: " + err.Error())
	}
}
