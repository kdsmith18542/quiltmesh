//go:build experimental

// qm-stage-worker runs one pipeline-stage worker process (such as a Skippy
// stage server) under the same confinement the daemon gets: a cgroup v2
// scope with memory, CPU and task caps, Landlock file and TCP port rules and
// a seccomp filter. It holds a Shared-mode lease for the worker, registers
// the worker with the governor's GPU monitor and prints one metering line per
// interval. Experimental spike tool; normal builds exclude it.
//
//	qm-stage-worker -state DIR -bind-port 9701 -connect-port 9700 -gpu \
//	    -memory-mib 3072 -share 50 -- skippy serve --config stage-1.json ...
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func main() {
	if len(os.Args) > 1 && os.Args[1] == "sandbox-exec" {
		os.Exit(supervisor.ExecInner(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "local-holder" {
		// The supervisor also opens a Local-inference scope; hold it like
		// qm-governor does until stdin closes.
		_, _ = io.Copy(io.Discard, os.Stdin)
		supervisor.KillLocalScopePeers()
		return
	}
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	var (
		stateDir    = flag.String("state", "", "writable state directory for the worker (HOME and TMPDIR)")
		bindPort    = flag.Uint("bind-port", 0, "the only TCP port the worker may bind")
		gpu         = flag.Bool("gpu", false, "allow GPU device nodes")
		memoryMiB   = flag.Uint64("memory-mib", 0, "cgroup memory cap in MiB (0: none)")
		cpuPct      = flag.Float64("cpu-pct", 0, "CPU quota as a percentage of all cores (0: none)")
		tasksMax    = flag.Int("tasks", 0, "cgroup task cap (0: none)")
		share       = flag.Float64("share", 10, "donation share in percent (06 #60): GPU duty and VRAM limit")
		vramMiB     = flag.Uint64("vram-mib", 0, "optional VRAM byte limit in MiB below the share (0: share only)")
		interval    = flag.Duration("interval", time.Second, "metering interval")
		threadsFlag = flag.String("threads-flag", "", "if set, append this flag (e.g. --threads) with the thread count the share allows on this machine's effective CPUs")
		match       = flag.String("match", "", "substring of the worker's command line used to find its PID (default: the whole command line)")
	)
	var connectPorts, roDirs, envs listFlag
	flag.Var(&connectPorts, "connect-port", "TCP port the worker may connect to (repeatable)")
	flag.Var(&roDirs, "ro", "read-only directory the worker may read (repeatable)")
	flag.Var(&envs, "env", "KEY=VALUE added to the worker's environment (repeatable)")
	flag.Parse()
	command := flag.Args()
	if *stateDir == "" || len(command) == 0 {
		log.Fatal("usage: qm-stage-worker -state DIR [flags] -- command args...")
	}
	if *match == "" {
		*match = strings.Join(command[1:], " ")
	}
	var ports []uint16
	for _, p := range connectPorts {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			log.Fatalf("bad -connect-port %q", p)
		}
		ports = append(ports, uint16(n))
	}

	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.Resources.GPU.Enabled = *gpu
	env.SharePct = *share
	env.Resources.GPU.DutyPct = *share
	env.Resources.CPU.DutyPct = *share
	env.Resources.GPU.VRAMBytes = 1 << 50 // the share decides
	if *vramMiB > 0 {
		env.Resources.GPU.VRAMBytes = *vramMiB << 20
	}
	if *threadsFlag != "" {
		cpus := hardware.EffectiveCPUs()
		n := env.CPUWorkerThreads(cpus)
		if n == 0 {
			log.Fatalf("a %.0f%% share leaves no CPU time for a worker", *share)
		}
		command = append(command, *threadsFlag, strconv.Itoa(n))
		log.Printf("cpu: %d threads for a %.0f%% share of %.1f effective CPUs", n, *share, cpus)
	}
	now := time.Now()
	gov, err := governor.New(env, now)
	if err != nil {
		log.Fatalf("governor: %v", err)
	}
	lease, err := gov.GrantLease(now)
	if err != nil {
		log.Fatalf("lease: %v", err)
	}
	mon, err := governor.NewResourceMonitor(governor.ResourceMonitorConfig{
		Governor: gov,
		OnKill: func(reason governor.DenyReason, bytes uint64) {
			log.Printf("governor killed the worker: %s (%d MiB attributed)", reason, bytes>>20)
		},
	})
	if err != nil {
		log.Fatalf("monitor: %v", err)
	}

	// A minimal environment: no display, session bus or user paths. Skippy
	// probes Vulkan by running vulkaninfo, which fails if DISPLAY points at
	// an X server the sandbox will not let it reach.
	// The user service manager adds its own DISPLAY, so clear it explicitly.
	wenv := []string{"HOME=" + *stateDir, "PATH=/usr/bin:/bin", "LANG=C.UTF-8",
		"DISPLAY=", "WAYLAND_DISPLAY=", "XAUTHORITY="}
	// systemd-run needs the user bus to create the cgroup scope; the unit's
	// InaccessiblePaths hides that bus from the worker itself.
	for _, k := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if v, ok := os.LookupEnv(k); ok {
			wenv = append(wenv, k+"="+v)
		}
	}
	wenv = append(wenv, envs...)
	cfg := supervisor.Config{
		Command:           command,
		DaemonStateDir:    *stateDir,
		BindPort:          uint16(*bindPort),
		ConnectPorts:      ports,
		ExtraReadOnly:     append([]string{filepath.Dir(mustAbs(command[0]))}, roDirs...),
		GPU:               *gpu,
		StreamSocketsOnly: true,
		CPUPct:            *cpuPct,
		MemoryBytes:       *memoryMiB << 20,
		TasksMax:          *tasksMax,
		Env:               wenv,
		Stdout:            os.Stdout,
		Stderr:            os.Stderr,
	}
	if self, err := os.Executable(); err == nil {
		cfg.ExtraReadOnly = append(cfg.ExtraReadOnly, filepath.Dir(self))
	}
	started := time.Now()
	h, err := supervisor.Start(cfg)
	if err != nil {
		log.Fatalf("start: %v", err)
	}
	rep := h.Report()
	log.Printf("sandbox: %s", rep.Summary())
	// With a cgroup, only a process inside the worker's own unit counts, so
	// a same-named process elsewhere is never tracked or killed.
	unitPrefix := ""
	if l, ok := rep.LayerStatusOf("cgroup"); ok && l.Status != supervisor.StatusUnavailable {
		unitPrefix = "quiltmesh-daemon-"
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Printf("stopping worker")
		h.Stop(5 * time.Second)
	}()

	pid := 0
	for pid == 0 && time.Since(started) < 30*time.Second {
		select {
		case <-h.Done():
			log.Fatalf("worker exited before it was found: %v", h.Err())
		case <-time.After(100 * time.Millisecond):
		}
		pid = findPID(command[0], *match, unitPrefix)
	}
	if pid == 0 {
		h.Stop(5 * time.Second)
		log.Fatal("worker process not found")
	}
	if err := mon.TrackProcess(lease.ID, pid); err != nil {
		h.Stop(5 * time.Second)
		log.Fatalf("track: %v", err)
	}
	cgroupDir := cgroupOf(pid)
	log.Printf("worker pid %d tracked; cgroup %s", pid, cgroupDir)

	tick := time.NewTicker(*interval)
	defer tick.Stop()
	var totalBusy time.Duration
	var lastEvents string
	var peak uint64
	for {
		select {
		case <-h.Done():
			log.Printf("worker exited after %s: %v", time.Since(started).Round(time.Millisecond), h.Err())
			log.Printf("totals: gpu busy %s, cgroup memory peak %d MiB, memory events: %s",
				totalBusy.Round(time.Millisecond), peak>>20, lastEvents)
			return
		case <-tick.C:
		}
		if _, err := gov.RenewLease(lease.ID, time.Now()); err != nil {
			log.Printf("lease renew: %v", err)
		}
		s := mon.Sample(ctx)
		totalBusy += s.GPUBusy
		cur := readUint(filepath.Join(cgroupDir, "memory.current"))
		if p := readUint(filepath.Join(cgroupDir, "memory.peak")); p > peak {
			peak = p
		}
		if ev := readEvents(filepath.Join(cgroupDir, "memory.events")); ev != "" {
			lastEvents = ev
		}
		log.Printf("gpu %s util=%.0f%% busy=%s total=%s vram worker=%dMiB used=%dMiB cap=%dMiB attributed=%t kills=%d | mem=%dMiB peak=%dMiB",
			s.Source, s.GPUUtilPct, s.GPUBusy.Round(time.Millisecond), totalBusy.Round(time.Millisecond),
			s.VRAMTrackedBytes>>20, s.VRAMUsedBytes>>20, s.VRAMLimitBytes>>20, s.ProcessesAttributed, s.KillCount,
			cur>>20, peak>>20)
	}
}

func mustAbs(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// findPID returns the process running exe whose command line contains match
// and, when unit is set, whose cgroup is a unit with that name prefix.
func findPID(exe, match, unit string) int {
	exe = mustAbs(exe)
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		target, err := os.Readlink(filepath.Join("/proc", e.Name(), "exe"))
		if err != nil || target != exe {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || !strings.Contains(strings.ReplaceAll(string(raw), "\x00", " "), match) {
			continue
		}
		if unit != "" && !strings.Contains(filepath.Base(cgroupOf(pid)), unit) {
			continue
		}
		return pid
	}
	return 0
}

func cgroupOf(pid int) string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if rel, ok := strings.CutPrefix(line, "0::"); ok {
			return filepath.Join("/sys/fs/cgroup", rel)
		}
	}
	return ""
}

func readUint(path string) uint64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	return n
}

func readEvents(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var parts []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts = append(parts, strings.Replace(sc.Text(), " ", "=", 1))
	}
	return strings.Join(parts, " ")
}
