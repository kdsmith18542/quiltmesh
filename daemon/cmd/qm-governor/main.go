// qm-governor is the separate Phase 2 governor watchdog process. It owns the
// authoritative Shared-mode envelope in a governor-owned state directory
// (separate from the daemon's writable state), enforces lower-only UI raises
// vs native-token approvals, and authorizes short-lived donor leases over
// loopback IPC. It can also supervise the daemon through platform adapters:
// Linux cgroup v2 + Landlock/seccomp, Windows Job Object limits + memory
// watchdog, and macOS Seatbelt + QoS + process-tree watchdog. If it dies,
// leases expire and the daemon fails closed for Shared work while Local
// inference remains available.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/localexec"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/logfile"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/privacy"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

const version = "0.1.0"

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

func run(stateDir, addr, nativeTokenFile string, guardTTL time.Duration, monitorInterval time.Duration, watchStdin bool, superviseDaemon string, daemonArgs []string, sandboxOptions supervisor.LaunchOptions) error {
	if err := privacy.DisableCoreDumps(); err != nil {
		log.Printf("privacy: core dumps could not be disabled: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return err
	}
	// Damaged settings start again from the default, which shares nothing.
	envelopePath := filepath.Join(stateDir, watchdog.EnvelopeFileName)
	if damaged, err := securefile.SetAsideIfDamaged(envelopePath); err != nil {
		return err
	} else if damaged {
		log.Printf("sharing settings were damaged; kept as %s%s, sharing is off", watchdog.EnvelopeFileName, securefile.DamagedSuffix)
	}
	store, err := watchdog.OpenEnvelopeStore(stateDir)
	if err != nil {
		return err
	}
	apiToken, err := watchdog.RandomToken()
	if err != nil {
		return err
	}
	nativeToken, err := watchdog.LoadOrCreateToken(stateDir, "native-approval.token", nativeTokenFile)
	if err != nil {
		return fmt.Errorf("native approval token: %w", err)
	}
	srv, err := watchdog.NewServer(watchdog.ServerConfig{
		Store:       store,
		APIToken:    apiToken,
		NativeToken: nativeToken,
		GuardTTL:    guardTTL,
		HostMetered: hardware.DetectMetered,
	})
	if err != nil {
		return err
	}
	fallbackLimits := supervisor.Limits{
		CPUPct:      sandboxOptions.CPUPct,
		MemoryBytes: sandboxOptions.MemoryBytes,
		TasksMax:    sandboxOptions.TasksMax,
	}
	if fallbackLimits.MemoryBytes == 0 && sandboxOptions.MemoryMiB > 0 {
		fallbackLimits.MemoryBytes = sandboxOptions.MemoryMiB << 20
	}
	initialLimits := supervisor.LimitsFromEnvelope(srv.Envelope(), fallbackLimits)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() {
		ln.Close()
		return fmt.Errorf("governor address %s is not loopback", ln.Addr())
	}
	url := fmt.Sprintf("http://%s", ln.Addr().String())
	pipeLn, pipePath, pipeErr := startGovernorPipe()
	if pipeErr != nil {
		log.Printf("governor named-pipe IPC unavailable: %v", pipeErr)
	}
	configPath, err := watchdog.WriteConfigFileWithPipe(stateDir, url, pipePath, apiToken, version)
	if err != nil {
		if pipeLn != nil {
			_ = pipeLn.Close()
		}
		ln.Close()
		return err
	}
	defer os.Remove(configPath)

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return context.Background() },
	}
	if pipeLn != nil {
		go func() {
			if err := httpSrv.Serve(pipeLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("governor named-pipe serve: %v", err)
			}
		}()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// GPU/VRAM resource monitor loop: samples only while GPU donation is
	// enabled or donor processes are tracked; idle Local mode does no work.
	go srv.RunMonitor(ctx, monitorInterval)
	if watchStdin {
		go func() {
			buf := make([]byte, 256)
			for {
				n, err := os.Stdin.Read(buf)
				if n == 0 || err != nil {
					stop()
					return
				}
			}
		}()
	}

	var supMu sync.Mutex
	var currentSup *supervisor.Handle
	var queuedEnv *governor.Envelope
	applyLimits := func(env governor.Envelope) {
		supMu.Lock()
		h := currentSup
		if h == nil {
			cp := env.Clone()
			queuedEnv = &cp
			supMu.Unlock()
			return
		}
		supMu.Unlock()
		lim := supervisor.LimitsFromEnvelope(env, fallbackLimits)
		if err := h.UpdateLimits(lim); err != nil {
			log.Printf("governor: sandbox limit update failed: %v", err)
		}
		srv.SetSandboxReport(h.Report())
	}
	if strings.TrimSpace(superviseDaemon) != "" {
		srv.SetEnvelopeObserver(applyLimits)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpSrv.Serve(ln) }()

	var sup *supervisor.Handle
	if strings.TrimSpace(superviseDaemon) != "" {
		sandboxOptions.CPUPct = initialLimits.CPUPct
		sandboxOptions.MemoryBytes = initialLimits.MemoryBytes
		sandboxOptions.MemoryMiB = initialLimits.MemoryBytes >> 20
		sandboxOptions.TasksMax = initialLimits.TasksMax
		command := append([]string{superviseDaemon}, daemonArgs...)
		env := setEnv(os.Environ(), "QUILTMESH_GOVERNOR_CONFIG", configPath)
		// The daemon's sandbox can hide GPU tools (nvidia-smi is unreachable
		// inside a Windows AppContainer), so pass on what this unsandboxed
		// supervisor detects; the daemon uses it only when its own probe
		// finds nothing.
		if gpuName, vram := hardware.DetectGPU(); gpuName != "" {
			for _, kv := range hardware.HostGPUEnv(gpuName, vram) {
				k, v, _ := strings.Cut(kv, "=")
				env = setEnv(env, k, v)
			}
		}
		// The supervised daemon talks to this watchdog over loopback TCP, so
		// Landlock must allow its listen port.
		if tcpAddr != nil && tcpAddr.Port > 0 && tcpAddr.Port <= 65535 {
			sandboxOptions.ExtraConnectPorts = append(sandboxOptions.ExtraConnectPorts, uint16(tcpAddr.Port))
		}
		supCfg, err := supervisor.BuildConfig(command, env, sandboxOptions)
		if err != nil {
			srv.RevokeAllLeases()
			_ = httpSrv.Close()
			return fmt.Errorf("supervise daemon: %w", err)
		}
		// A chain donor's stage may use the GPU that the envelope offers.
		if supervisor.OffersGPU(command, srv.Envelope()) {
			supCfg.GPU = true
		}
		sup, err = supervisor.Start(supCfg)
		if err != nil {
			srv.RevokeAllLeases()
			_ = httpSrv.Close()
			return fmt.Errorf("supervise daemon: %w", err)
		}
		supMu.Lock()
		currentSup = sup
		queued := queuedEnv
		queuedEnv = nil
		supMu.Unlock()
		report := sup.Report()
		srv.SetSandboxReport(report)
		if report.Mode == "enforced" {
			log.Printf("sandbox: %s", report.Summary())
		} else {
			log.Printf("sandbox DEGRADED: %s", report.Summary())
		}
		if queued != nil {
			applyLimits(*queued)
		}
		go func() {
			<-sup.Done()
			if err := sup.Err(); err != nil {
				log.Printf("supervised daemon exited: %v", err)
			} else {
				log.Printf("supervised daemon exited")
			}
			stop()
		}()
		defer sup.Stop(5 * time.Second)
	}

	log.Printf("qm-governor %s ready at %s (state %s)", version, url, stateDir)
	var runErr error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	}
	srv.RevokeAllLeases()
	if sup != nil {
		sup.Stop(5 * time.Second)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	return runErr
}

func main() {
	if err := privacy.DisableCoreDumps(); err != nil {
		log.Printf("privacy: core dumps could not be disabled: %v", err)
	}
	if len(os.Args) > 1 && os.Args[1] == "local-executor-helper" {
		os.Exit(localexec.RunHelper(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "sandbox-exec" {
		os.Exit(supervisor.ExecInner(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "prepare-stage-objects" {
		if err := supervisor.EnsureChainStageObjectNamespace(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "local-holder" {
		// Holds the separate uncapped Local-inference executor scope cgroup
		// open until stdin closes or the scope is stopped, then reaps any
		// executor children left in the cgroup.
		_, _ = io.Copy(io.Discard, os.Stdin)
		supervisor.KillLocalScopePeers()
		return
	}
	stateDirDefault := os.Getenv("QUILTMESH_GOVERNOR_STATE_DIR")
	if strings.TrimSpace(stateDirDefault) == "" {
		stateDirDefault = watchdog.DefaultStateDir()
	}
	stateDir := flag.String("state-dir", stateDirDefault, "governor-owned private state directory (separate from daemon state)")
	addr := flag.String("addr", "127.0.0.1:0", "loopback listen address for daemon IPC")
	nativeTokenFile := flag.String("native-approval-token-file", os.Getenv("QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE"), "0600 file holding the native approval token (created in governor state dir if empty)")
	guardTTL := flag.Duration("guard-ttl", 5*time.Second, "how long a supervisor guard report is trusted before lease grants fail closed")
	monitorInterval := flag.Duration("monitor-interval", governor.DefaultMonitorInterval, "GPU/VRAM resource monitor sampling interval")
	watchStdin := flag.Bool("watch-stdin", false, "exit when stdin closes (for the Tauri supervisor)")
	superviseDaemon := flag.String("supervise-daemon", "", "path to daemon executable to launch under the OS supervisor/sandbox; daemon args follow --")
	sandboxCPUPct := flag.Float64("sandbox-cpu-pct", 10, "fallback cgroup CPU quota percent across all CPUs when envelope lacks a duty value")
	sandboxMemoryMiB := flag.Uint64("sandbox-memory-mib", 2048, "fallback cgroup hard memory limit MiB when envelope lacks a RAM limit")
	sandboxTasks := flag.Int("sandbox-tasks", 256, "cgroup max tasks/threads (0 disables TasksMax)")
	var sandboxConnect []uint16
	flag.Func("sandbox-tcp-connect", "extra TCP port the daemon/sidecar may connect to (repeatable)", func(v string) error {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n <= 0 || n > 65535 {
			return fmt.Errorf("invalid port %q", v)
		}
		sandboxConnect = append(sandboxConnect, uint16(n))
		return nil
	})
	var sandboxRO []string
	flag.Func("sandbox-ro", "extra read-only filesystem path for the sandboxed daemon (repeatable)", func(v string) error {
		if v = strings.TrimSpace(v); v != "" {
			sandboxRO = append(sandboxRO, v)
		}
		return nil
	})
	logFile := flag.String("log-file", "", "governor log file (default <state-dir>/logs/governor.log; \"off\" disables)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("qm-governor", version)
		return
	}
	logfile.Setup("qm-governor "+version, *stateDir, "governor.log", *logFile)
	opts := supervisor.LaunchOptions{
		CPUPct:            *sandboxCPUPct,
		MemoryMiB:         *sandboxMemoryMiB,
		TasksMax:          *sandboxTasks,
		ExtraConnectPorts: sandboxConnect,
		ExtraReadOnly:     sandboxRO,
	}
	if err := run(*stateDir, *addr, *nativeTokenFile, *guardTTL, *monitorInterval, *watchStdin, *superviseDaemon, flag.Args(), opts); err != nil {
		log.Fatal(err)
	}
}
