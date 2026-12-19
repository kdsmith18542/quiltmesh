//go:build darwin

// S5 spike (macOS): start the daemon in a Seatbelt sandbox at background
// QoS, under a governor watchdog. macOS has no unprivileged hard CPU or
// memory cap, so the watchdog enforces them: it tracks the process tree,
// pauses it (SIGSTOP/SIGCONT) to hold the CPU share, and kills it at the
// memory limit.
//
//	qm-s5 run   [flags] -- <program> [args...]
//	qm-s5 probe [flags]
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		die("usage: qm-s5 run|probe|burn|balloon|mkdata|p2p ...")
	}
	switch os.Args[1] {
	case "run":
		os.Exit(run(os.Args[2:]))
	case "profile":
		c := cfg{}
		fs := flag.NewFlagSet("profile", flag.ExitOnError)
		c.flags(fs)
		_ = fs.Parse(os.Args[2:])
		fmt.Print(c.profile())
	case "probe":
		probe(os.Args[2:])
	case "spawn-orphan":
		spawnOrphan(os.Args[2:])
	case "sleeper":
		secs, _ := strconv.Atoi(os.Args[2])
		time.Sleep(time.Duration(secs) * time.Second)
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

type cfg struct {
	state, bins, loopPorts, acct string
	cpuPct, memMiB              int
	sample, timeout             time.Duration
	noSandbox, noBG, trackBins  bool
	allowLoopback               bool
}

func (c *cfg) flags(fs *flag.FlagSet) {
	fs.StringVar(&c.state, "state", "", "state directory (read-write)")
	fs.StringVar(&c.bins, "bins", "", "binary directory (read+exec)")
	fs.StringVar(&c.loopPorts, "loop-ports", "", "loopback TCP/UDP ports the sandbox may connect to (comma list)")
	fs.IntVar(&c.cpuPct, "cpu-pct", 10, "CPU share of all cores")
	fs.IntVar(&c.memMiB, "mem-mib", 2048, "memory limit (physical footprint of the tree)")
	fs.DurationVar(&c.sample, "sample", 50*time.Millisecond, "watchdog sample interval")
	fs.DurationVar(&c.timeout, "timeout", 0, "kill the tree after this long (0 = never)")
	fs.StringVar(&c.acct, "acct", "", "also write the accounting line here")
	fs.BoolVar(&c.noSandbox, "no-sandbox", false, "watchdog only, no Seatbelt profile")
	fs.BoolVar(&c.noBG, "no-bg", false, "do not use background QoS")
	fs.BoolVar(&c.allowLoopback, "allow-loopback", false, "do not deny connections to localhost (diagnostics)")
	fs.BoolVar(&c.trackBins, "track-bins", true, "also track any process running a binary from -bins (catches processes that left the tree)")
}

func real(p string) string {
	if p == "" {
		return p
	}
	a, err := filepath.Abs(p)
	if err != nil {
		die(err.Error())
	}
	if r, err := filepath.EvalSymlinks(a); err == nil {
		return r
	}
	return a
}

func sbq(s string) string { return strconv.Quote(s) }

// profile is the Seatbelt (SBPL) policy. Later rules override earlier ones.
func (c *cfg) profile() string {
	state, bins := real(c.state), real(c.bins)
	var b strings.Builder
	w := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	w("(version 1)")
	w("(deny default)")
	w(`(import "system.sb")`)
	w("(allow process-fork)")
	w("(allow process-exec (subpath %s))", sbq(bins))
	w("(allow file-read* (subpath %s) (subpath %s))", sbq(bins), sbq(state))
	w("(allow file-write* (subpath %s))", sbq(state))
	w("(allow file-read-metadata)")
	w(`(allow file-read* (subpath "/usr/lib") (subpath "/usr/share") (subpath "/System") (subpath "/Library/Apple") (subpath "/Library/Preferences/SystemConfiguration") (subpath "/private/etc") (subpath "/private/var/db/timezone") (literal "/dev/null") (literal "/dev/urandom") (literal "/dev/random") (literal "/dev/zero") (literal "/private/var/run/resolv.conf"))`)
	w(`(allow file-write-data (literal "/dev/null"))`)
	w("(allow sysctl-read)")
	w("(allow signal (target same-sandbox))")
	w("(allow process-info* (target same-sandbox))")
	w(`(allow mach-lookup (global-name "com.apple.dnssd.service") (global-name "com.apple.SystemConfiguration.configd") (global-name "com.apple.SystemConfiguration.DNSConfiguration") (global-name "com.apple.trustd") (global-name "com.apple.trustd.agent"))`)
	w("(allow system-socket)")
	w(`(allow network-bind (local ip "*:*"))`)
	w(`(allow network-inbound (local ip "*:*"))`)
	w(`(allow network-outbound (remote ip "*:*"))`)
	if !c.allowLoopback {
		w(`(deny network-outbound (remote ip "localhost:*"))`)
	}
	for _, p := range strings.Split(c.loopPorts, ",") {
		if p = strings.TrimSpace(p); p != "" {
			w(`(allow network-outbound (remote ip "localhost:%s"))`, p)
		}
	}
	w(`(allow network-outbound (literal "/private/var/run/mDNSResponder"))`)
	return b.String()
}

type tracked struct {
	alive bool
	cpu   time.Duration
	mem   uint64
}

func run(argv []string) int {
	var c cfg
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	c.flags(fs)
	_ = fs.Parse(argv)
	target := fs.Args()
	if len(target) == 0 {
		die("run: missing program")
	}
	var cmdline []string
	if !c.noBG {
		cmdline = append(cmdline, "/usr/sbin/taskpolicy", "-b")
	}
	if !c.noSandbox {
		if c.state == "" || c.bins == "" {
			die("run: -state and -bins are required")
		}
		cmdline = append(cmdline, "/usr/bin/sandbox-exec", "-p", c.profile())
	}
	cmdline = append(cmdline, target...)
	cmd := exec.Command(cmdline[0], cmdline[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		die("start: " + err.Error())
	}
	root := cmd.Process.Pid
	fmt.Fprintf(os.Stderr, "qm-s5: pid %d started (sandbox: %v, background QoS: %v)\n", root, !c.noSandbox, !c.noBG)

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	tree := map[int]*tracked{root: {alive: true}}
	seen := map[int]bool{}
	binsPrefix := real(c.bins) + "/"
	for p := range parents() { // processes that existed before the run are not ours
		if p != root {
			seen[p] = true
		}
	}
	ncpu := runtime.NumCPU()
	share := float64(c.cpuPct) / 100 * float64(ncpu)
	burst := time.Duration(share * float64(200*time.Millisecond))
	limit := uint64(c.memMiB) << 20
	var peak uint64
	stopped := false
	stops := 0
	signalAll := func(sig syscall.Signal) {
		for p, t := range tree {
			if t.alive {
				_ = syscall.Kill(p, sig)
			}
		}
	}
	scan := func() {
		for p, pp := range parents() {
			if _, ok := tree[p]; ok {
				continue
			}
			if t, ok := tree[pp]; ok && t.alive {
				tree[p] = &tracked{alive: true}
				continue
			}
			// Exec is only allowed from -bins inside the sandbox, so every
			// sandboxed process runs a binary from there, wherever it
			// moved in the process tree.
			if c.trackBins && c.bins != "" && !seen[p] {
				seen[p] = true
				if strings.HasPrefix(exePath(p), binsPrefix) && p != os.Getpid() {
					tree[p] = &tracked{alive: true}
					fmt.Fprintf(os.Stderr, "qm-s5: tracking pid %d (outside the tree, binary from -bins)\n", p)
				}
			}
		}
	}
	tick := time.NewTicker(c.sample)
	defer tick.Stop()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	var timeout <-chan time.Time
	if c.timeout > 0 {
		timeout = time.After(c.timeout)
	}
	code := 0
	reason := ""
loop:
	for {
		select {
		case err := <-exited:
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					code = 128 + int(ws.Signal())
				}
			} else if err != nil {
				code = 1
			}
			break loop
		case s := <-sigs:
			fmt.Fprintf(os.Stderr, "qm-s5: %v; killing the tree\n", s)
			reason = "signal"
			signalAll(syscall.SIGKILL)
			signalAll(syscall.SIGCONT)
		case <-timeout:
			fmt.Fprintf(os.Stderr, "qm-s5: still running after %v; killing the tree\n", c.timeout)
			reason = "timeout"
			signalAll(syscall.SIGKILL)
		case <-tick.C:
			scan()
			var cpu time.Duration
			var mem uint64
			for p, t := range tree {
				if t.alive {
					if c2, m, ok := usage(p); ok {
						t.cpu, t.mem = c2, m
					} else {
						t.alive, t.mem = false, 0
					}
				}
				cpu += t.cpu
				mem += t.mem
			}
			if mem > peak {
				peak = mem
			}
			if mem > limit && reason == "" {
				detect := time.Now()
				reason = "memory"
				signalAll(syscall.SIGKILL)
				signalAll(syscall.SIGCONT)
				err := <-exited
				_ = err
				fmt.Fprintf(os.Stderr, "qm-s5: tree over its memory limit (%d MiB > %d MiB); killed, root reaped %d ms after detection\n", mem>>20, c.memMiB, time.Since(detect).Milliseconds())
				code = 137
				break loop
			}
			allowed := time.Duration(share*float64(time.Since(start))) + burst
			if !stopped && cpu > allowed {
				signalAll(syscall.SIGSTOP)
				stopped = true
				stops++
			} else if stopped && cpu <= allowed {
				signalAll(syscall.SIGCONT)
				stopped = false
			}
		}
	}
	// "kill on close": anything left in the tree dies with the run. A
	// final scan catches processes started since the last sample.
	scan()
	left := 0
	for p, t := range tree {
		if p != root && t.alive && syscall.Kill(p, 0) == nil {
			_ = syscall.Kill(p, syscall.SIGKILL)
			left++
		}
	}
	wall := time.Since(start)
	var cpu time.Duration
	pids := make([]int, 0, len(tree))
	for p, t := range tree {
		cpu += t.cpu
		pids = append(pids, p)
	}
	sort.Ints(pids)
	line := fmt.Sprintf("JOB cpu %.2fs wall %.2fs cpus %d share %.1f%% peak-mem %d MiB stops %d tracked %d leftover-killed %d",
		cpu.Seconds(), wall.Seconds(), ncpu, 100*cpu.Seconds()/wall.Seconds()/float64(ncpu), peak>>20, stops, len(tree), left)
	fmt.Fprintln(os.Stderr, line)
	if c.acct != "" {
		_ = os.WriteFile(c.acct, []byte(line+"\n"), 0o644)
	}
	return code
}

// spawnOrphan starts a long-lived sleeper in a new session and returns
// at once, so the sleeper is reparented to launchd: the classic way out
// of a process tree.
func spawnOrphan(argv []string) {
	fs := flag.NewFlagSet("spawn-orphan", flag.ExitOnError)
	pidfile := fs.String("pidfile", "", "write the sleeper's pid here")
	_ = fs.Parse(argv)
	exe, _ := os.Executable()
	cmd := exec.Command(exe, "sleeper", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		die(err.Error())
	}
	_ = os.WriteFile(*pidfile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
}
