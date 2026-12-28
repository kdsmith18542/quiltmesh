package supervisor

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
)

// Config is the fully derived launch configuration shared by platform
// adapters. Command is the rewritten daemon argv (binary path resolved,
// ephemeral -addr port replaced with a fixed loopback port the sandbox can
// allow with Landlock BindTCP).
// chainPortCount matches skippy.Ports.
const chainPortCount = 3

type Config struct {
	Command        []string
	DaemonStateDir string
	BindPort       uint16
	// ExtraBindPorts are further loopback ports the child may listen on
	// (enforced by Landlock on Linux only).
	ExtraBindPorts []uint16
	ConnectPorts   []uint16
	ExtraReadOnly  []string
	ExtraROFiles   []string
	ExtraRWFiles   []string
	// ExecDirs are the directories whose binaries the daemon may execute
	// (the daemon, llama-server and relief sidecar). macOS Seatbelt allows
	// process-exec only from these directories.
	ExecDirs []string
	GPU      bool
	// StreamSocketsOnly limits the process to Unix sockets and TCP (which
	// Landlock confines to BindPort/ConnectPorts): no UDP, raw, netlink or
	// MPTCP sockets and no io_uring. For Shared-mode workers; the daemon
	// itself needs UDP for DNS.
	StreamSocketsOnly bool
	// RequireConfinement refuses to start the command where the system cannot
	// limit its files or sockets, instead of only reporting it. Linux only.
	RequireConfinement  bool
	CPUPct              float64
	MemoryMiB           uint64
	MemoryBytes         uint64
	TasksMax            int
	LocalExecutorProcs  string
	LocalExecutorActive bool
	LocalExecutorReason string
	// LocalExecutorPath is the resolved llama-server executable the
	// supervisor-owned local executor helper is allowed to launch.
	LocalExecutorPath string
	// StageExecutorPath is the qm-stage-exec binary the governor's stage
	// broker launches, confined, on the daemon's behalf (Windows/macOS).
	// Empty disables ONNX helper launches through the broker.
	StageExecutorPath string
	// ChainSkippy is the Skippy binary the stage broker may launch as a
	// restricted chain stage on Windows, with no capabilities and no access
	// to the daemon's private state.
	ChainSkippy string
	// StageOnnxRuntime is the ONNX Runtime library stage helpers may load.
	StageOnnxRuntime string
	InnerBinary      string
	// inheritFiles are extra handles the launched daemon inherits (the
	// Windows stage broker pipes).
	inheritFiles []*os.File
	Stdout       io.Writer
	Stderr       io.Writer
	Env          []string
	LookPath     func(string) (string, error)
	SystemdProbe func(string) error
}

type parsedDaemonArgs struct {
	stateDir       string
	addr           string
	addrEquals     bool
	addrValueStart int
	hasAddr        bool
	requestsURL    string
	requestsSet    bool
	trackers       []string
	relays         []string
	llamaServer    string
	sidecar        string
	signedCatalog  string
	trustRoots     string
	governorConfig string
	stageExecutor  string
	stageRuntime   string
	gpu            bool

	skippy, skippyRuntime, skippyGPURuntime, chainPortBase string
}

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i > 0 {
			m[kv[:i]] = kv[i+1:]
		}
	}
	return m
}

func splitFlag(tok string) (name, value string, hasEq bool) {
	if !strings.HasPrefix(tok, "-") || tok == "-" || tok == "--" {
		return "", "", false
	}
	name = strings.TrimLeft(tok, "-")
	if i := strings.IndexByte(name, '='); i >= 0 {
		return name[:i], name[i+1:], true
	}
	return name, "", false
}

// parseDaemonArgs understands the qm-daemon flags relevant to sandbox policy;
// unknown flags are left untouched in the argv copy.
func parseDaemonArgs(args []string) (parsedDaemonArgs, error) {
	var p parsedDaemonArgs
	valueFlags := map[string]bool{
		"state-dir": true, "addr": true, "llama-server": true, "sidecar": true,
		"requests-url": true, "governor-config": true, "signed-catalog": true,
		"trust-roots": true, "tracker": true, "relay-url": true, "shared-relay": true,
		"uplink-mbit": true, "p2p-port": true, "context": true,
		"allow-origin": true, "native-approval-token-file": true,
		"sandbox-cpu-pct": true, "sandbox-memory-mib": true, "sandbox-tasks": true,
		"stage-executor": true, "stage-onnxruntime": true,
		"skippy": true, "skippy-runtime": true, "skippy-gpu-runtime": true, "chain-port-base": true,
	}
	boolFlags := map[string]bool{
		"gpu": true, "shared-inference": true, "chain-draft": true, "watch-stdin": true, "assume-idle": true, "version": true,
	}
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			break
		}
		name, val, hasEq := splitFlag(tok)
		if name == "" {
			continue
		}
		if boolFlags[name] {
			if name == "gpu" {
				if hasEq {
					b, err := strconv.ParseBool(val)
					if err != nil {
						return p, fmt.Errorf("bad -gpu value %q", val)
					}
					p.gpu = b
				} else {
					p.gpu = true
				}
			}
			continue
		}
		if !valueFlags[name] {
			continue
		}
		valIdx := -1
		if hasEq {
			valIdx = i
		} else if i+1 < len(args) {
			i++
			val = args[i]
			valIdx = i
		} else {
			return p, fmt.Errorf("flag -%s requires a value", name)
		}
		switch name {
		case "state-dir":
			p.stateDir = val
		case "addr":
			p.addr = val
			p.addrValueStart = valIdx
			p.addrEquals = hasEq
			p.hasAddr = true
		case "requests-url":
			p.requestsURL, p.requestsSet = val, true
		case "tracker":
			p.trackers = append(p.trackers, val)
		case "relay-url", "shared-relay":
			p.relays = append(p.relays, val)
		case "llama-server":
			p.llamaServer = val
		case "sidecar":
			p.sidecar = val
		case "skippy":
			p.skippy = val
		case "skippy-runtime":
			p.skippyRuntime = val
		case "skippy-gpu-runtime":
			p.skippyGPURuntime = val
		case "chain-port-base":
			p.chainPortBase = val
		case "signed-catalog":
			p.signedCatalog = val
		case "trust-roots":
			p.trustRoots = val
		case "governor-config":
			p.governorConfig = val
		case "stage-executor":
			p.stageExecutor = val
		case "stage-onnxruntime":
			p.stageRuntime = val
		}
	}
	return p, nil
}

func defaultDaemonStateDir(env map[string]string) string {
	if v := strings.TrimSpace(env["QUILTMESH_STATE_DIR"]); v != "" {
		return v
	}
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "quiltmesh")
}

func lookPathWith(lookPath func(string) (string, error), name string) (string, error) {
	if lookPath != nil {
		return lookPath(name)
	}
	return exec.LookPath(name)
}

func resolveExistingPath(lookPath func(string) (string, error), path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if strings.ContainsRune(path, filepath.Separator) {
		if abs, err := filepath.Abs(path); err == nil {
			return abs
		}
		return path
	}
	if p, err := lookPathWith(lookPath, path); err == nil {
		return p
	}
	return path
}

func urlPort(raw string) (uint16, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return 0, false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err == nil && n > 0 && n <= 65535 {
			return uint16(n), true
		}
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		return 443, true
	case "http", "ws":
		return 80, true
	default:
		return 0, false
	}
}

func allocateLoopbackPort(host string) (uint16, error) {
	bindHost := host
	if bindHost == "" {
		bindHost = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bindHost, "0"))
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, errors.New("unexpected listener address")
	}
	return uint16(addr.Port), nil
}

func rewriteAddr(args []string, valueIdx int, hasEq bool, addr string) {
	if valueIdx < 0 || valueIdx >= len(args) {
		return
	}
	if hasEq {
		prefix := args[valueIdx]
		if i := strings.IndexByte(prefix, '='); i >= 0 {
			args[valueIdx] = prefix[:i+1] + addr
		}
		return
	}
	args[valueIdx] = addr
}

// defaultStageExecutor finds qm-stage-exec next to the daemon binary or on
// PATH, matching the daemon's own default lookup.
func defaultStageExecutor(daemonBin string) string {
	name := "qm-stage-exec"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if daemonBin != "" {
		p := filepath.Join(filepath.Dir(daemonBin), name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	if p, err := exec.LookPath("qm-stage-exec"); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
	}
	return ""
}

// BuildConfig derives the supervisor config from the daemon command/argv,
// environment and supervisor launch options. It rewrites an ephemeral
// :0 -addr to a concrete loopback port so Landlock can allow exactly that API
// bind port.
func BuildConfig(command []string, env []string, opts LaunchOptions) (Config, error) {
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return Config{}, errors.New("supervisor: empty daemon command")
	}
	envMapVals := envMap(env)
	bin := resolveExistingPath(nil, command[0])
	args := append([]string(nil), command[1:]...)
	parsed, err := parseDaemonArgs(args)
	if err != nil {
		return Config{}, err
	}
	stateDir := strings.TrimSpace(parsed.stateDir)
	if stateDir == "" {
		stateDir = defaultDaemonStateDir(envMapVals)
	}
	if abs, err := filepath.Abs(stateDir); err == nil {
		stateDir = abs
	}
	// Ensure a concrete bind port for the daemon's loopback API.
	addr := parsed.addr
	if !parsed.hasAddr {
		addr = "127.0.0.1:0"
		args = append(args, "-addr", addr)
		parsed.addrValueStart = len(args) - 1
		parsed.addrEquals = false
		parsed.hasAddr = true
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return Config{}, fmt.Errorf("supervisor: bad daemon -addr %q: %w", addr, err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 0 || portNum > 65535 {
		return Config{}, fmt.Errorf("supervisor: bad daemon -addr port %q", portStr)
	}
	var bindPort uint16
	if portNum == 0 {
		bindPort, err = allocateLoopbackPort(host)
		if err != nil {
			return Config{}, fmt.Errorf("supervisor: allocate loopback port: %w", err)
		}
		addr = net.JoinHostPort(host, strconv.Itoa(int(bindPort)))
		rewriteAddr(args, parsed.addrValueStart, parsed.addrEquals, addr)
	} else {
		bindPort = uint16(portNum)
	}

	ports := map[uint16]bool{443: true}
	if parsed.requestsSet {
		if p, ok := urlPort(parsed.requestsURL); ok {
			ports[p] = true
		}
	} else if raw := envMapVals["QUILTMESH_REQUESTS_URL"]; raw != "" {
		if p, ok := urlPort(raw); ok {
			ports[p] = true
		}
	} else {
		// The daemon default is the public HTTPS requests board (port 443,
		// already allowed above); local/loopback services remain opt-in.
		ports[443] = true
	}
	for _, raw := range parsed.trackers {
		if p, ok := urlPort(raw); ok {
			ports[p] = true
		}
	}
	for _, raw := range parsed.relays {
		if p, ok := urlPort(raw); ok {
			ports[p] = true
		}
	}
	for _, raw := range strings.Split(envMapVals["QUILTMESH_RELAYS"], ",") {
		if p, ok := urlPort(strings.TrimSpace(raw)); ok {
			ports[p] = true
		}
	}
	for _, p := range opts.ExtraConnectPorts {
		if p > 0 {
			ports[p] = true
		}
	}
	// A chain donor's Skippy child can use only ports the daemon can.
	var chainPorts []uint16
	if parsed.chainPortBase != "" {
		base, err := strconv.Atoi(parsed.chainPortBase)
		if err != nil || base < 1024 || base+chainPortCount > 1<<16 {
			return Config{}, fmt.Errorf("supervisor: bad daemon -chain-port-base %q", parsed.chainPortBase)
		}
		for i := range chainPortCount {
			chainPorts = append(chainPorts, uint16(base+i))
			ports[uint16(base+i)] = true
		}
	}
	connectPorts := make([]uint16, 0, len(ports))
	for p := range ports {
		connectPorts = append(connectPorts, p)
	}
	sort.Slice(connectPorts, func(i, j int) bool { return connectPorts[i] < connectPorts[j] })

	roDirs := map[string]bool{
		filepath.Dir(bin): true,
	}
	execDirs := map[string]bool{
		filepath.Dir(bin): true,
	}
	for _, d := range opts.ExtraReadOnly {
		if d = strings.TrimSpace(d); d != "" {
			if abs, err := filepath.Abs(d); err == nil {
				d = abs
			}
			roDirs[d] = true
		}
	}
	var roFiles []string
	if envMapVals["QUILTMESH_GOVERNOR_CONFIG"] != "" {
		roFiles = append(roFiles, envMapVals["QUILTMESH_GOVERNOR_CONFIG"])
	}
	if parsed.governorConfig != "" {
		roFiles = append(roFiles, parsed.governorConfig)
	}
	llama := parsed.llamaServer
	if llama == "" {
		llama = envMapVals["QUILTMESH_LLAMA_SERVER"]
	}
	llamaPath := resolveExistingPath(nil, llama)
	if llamaPath == "" {
		if p, err := lookPathWith(nil, "llama-server"); err == nil {
			llamaPath = p
		}
	}
	if llamaPath != "" {
		roDirs[filepath.Dir(llamaPath)] = true
		execDirs[filepath.Dir(llamaPath)] = true
	}
	sidecar := parsed.sidecar
	if sidecar == "" {
		sidecar = envMapVals["QUILTMESH_SIDECAR"]
	}
	if sc := resolveExistingPath(nil, sidecar); sc != "" {
		roDirs[filepath.Dir(sc)] = true
		execDirs[filepath.Dir(sc)] = true
	}
	var chainDirs []string
	chainSkippy := ""
	if sk := resolveExistingPath(nil, parsed.skippy); sk != "" {
		if abs, err := filepath.Abs(sk); err == nil {
			sk = abs
		}
		if st, err := os.Stat(sk); err == nil && st.Mode().IsRegular() {
			chainSkippy = sk
		}
		chainDirs = append(chainDirs, filepath.Dir(sk))
	} else if parsed.skippy != "" {
		chainDirs = append(chainDirs, filepath.Dir(parsed.skippy))
	}
	if parsed.skippyRuntime != "" {
		chainDirs = append(chainDirs, parsed.skippyRuntime)
	}
	if parsed.skippyGPURuntime != "" {
		chainDirs = append(chainDirs, parsed.skippyGPURuntime)
	}
	for _, d := range chainDirs {
		if abs, err := filepath.Abs(d); err == nil {
			roDirs[abs] = true
			execDirs[abs] = true
		}
	}
	signedCatalog := parsed.signedCatalog
	if signedCatalog == "" {
		signedCatalog = envMapVals["QUILTMESH_SIGNED_CATALOG"]
	}
	if signedCatalog != "" {
		if abs, err := filepath.Abs(signedCatalog); err == nil {
			signedCatalog = abs
		}
		roDirs[signedCatalog] = true
	}
	trustRoots := parsed.trustRoots
	if trustRoots == "" {
		trustRoots = envMapVals["QUILTMESH_TRUST_ROOTS"]
	}
	if trustRoots != "" {
		if abs, err := filepath.Abs(trustRoots); err == nil {
			trustRoots = abs
		}
		roDirs[filepath.Dir(trustRoots)] = true
	}
	stageExec := parsed.stageExecutor
	if stageExec == "" {
		stageExec = envMapVals["QUILTMESH_STAGE_EXECUTOR"]
	}
	stageExecPath := resolveExistingPath(nil, stageExec)
	if stageExecPath == "" {
		stageExecPath = defaultStageExecutor(bin)
	}
	stageRuntime := parsed.stageRuntime
	if stageRuntime == "" {
		stageRuntime = envMapVals["QUILTMESH_ONNXRUNTIME"]
	}
	if stageRuntime = strings.TrimSpace(stageRuntime); stageRuntime != "" {
		if abs, err := filepath.Abs(stageRuntime); err == nil {
			stageRuntime = abs
		}
	}
	roList := make([]string, 0, len(roDirs))
	for d := range roDirs {
		roList = append(roList, d)
	}
	sort.Strings(roList)
	execList := make([]string, 0, len(execDirs))
	for d := range execDirs {
		execList = append(execList, d)
	}
	sort.Strings(execList)

	memoryBytes := opts.MemoryBytes
	memoryMiB := opts.MemoryMiB
	if memoryBytes == 0 && memoryMiB > 0 {
		memoryBytes = memoryMiB << 20
	}
	if memoryMiB == 0 && memoryBytes > 0 {
		memoryMiB = memoryBytes >> 20
	}
	return Config{
		Command:           append([]string{bin}, args...),
		DaemonStateDir:    stateDir,
		BindPort:          bindPort,
		ExtraBindPorts:    chainPorts,
		ConnectPorts:      connectPorts,
		ExtraReadOnly:     roList,
		ExecDirs:          execList,
		ExtraROFiles:      roFiles,
		LocalExecutorPath: llamaPath,
		StageExecutorPath: stageExecPath,
		ChainSkippy:       chainSkippy,
		StageOnnxRuntime:  stageRuntime,
		GPU:               parsed.gpu,
		CPUPct:            opts.CPUPct,
		MemoryMiB:         memoryMiB,
		MemoryBytes:       memoryBytes,
		TasksMax:          opts.TasksMax,
		Env:               append([]string(nil), env...),
	}, nil
}

// OffersGPU reports whether the daemon command runs chain stages and env offers
// them a GPU.
func OffersGPU(command []string, env governor.Envelope) bool {
	if len(command) == 0 || !env.SharedMode || !env.Resources.GPU.Enabled || env.Resources.GPU.VRAMBytes == 0 {
		return false
	}
	p, err := parseDaemonArgs(command[1:])
	return err == nil && p.skippy != ""
}
