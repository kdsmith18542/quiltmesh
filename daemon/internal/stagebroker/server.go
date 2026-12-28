package stagebroker

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode"
)

// Spec is one confined helper launch (mirrors Spec;
// kept here so the supervisor can import this package).
type Spec struct {
	Executor      string
	Args          []string
	ReadOnlyDirs  []string
	ReadOnlyFiles []string
	AllowGPU      bool
	MemoryBytes   uint64
	ParentJob     uintptr
	Env           []string
}

// Helper is the broker's view of a launched helper. supervisor.StageHelper
// satisfies it; tests use fakes.
type Helper interface {
	PID() int
	Done() <-chan struct{}
	Kill()
	Files() []*os.File
	CloseFiles()
}

// Launcher starts one confined helper (supervisor.StartStageHelper in the
// governor).
type Launcher func(Spec) (Helper, error)

// ChainSpec is one confined Skippy stage launch. The executable is fixed by
// the broker policy; the daemon supplies only the stage arguments, work
// directory, environment and paths it may read.
type ChainSpec struct {
	Executable    string
	Args          []string
	Dir           string
	Env           []string
	ReadOnlyDirs  []string
	ReadOnlyFiles []string
	ParentJob     uintptr
}

// ChainLauncher starts one confined chain stage (Windows only in practice).
type ChainLauncher func(ChainSpec) (Helper, error)

// ServerConfig is the broker policy. Executor and ChainExecutable are fixed;
// requests cannot name another program. Every requested path must be an
// AllowedFiles entry or lie under an AllowedRoots directory: the paths the
// supervised daemon itself may read, plus the configured ONNX Runtime
// directory.
type ServerConfig struct {
	Executor        string
	ChainExecutable string
	AllowedRoots    []string
	AllowedFiles    []string
	// MemoryBytes is the per-helper job memory cap (Windows).
	MemoryBytes uint64
	// ParentJob nests helper jobs under the daemon's Job Object (Windows).
	ParentJob   uintptr
	Env         []string
	Launch      Launcher
	ChainLaunch ChainLauncher
	// OnSpawn lets the supervisor account helper processes (macOS watchdog).
	OnSpawn func(pid int)
}

type server struct {
	cfg     ServerConfig
	t       transport
	mu      sync.Mutex
	helpers map[uint64]Helper
	closed  bool
}

func cleanAbs(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" || !filepath.IsAbs(p) {
		return "", false
	}
	return filepath.Clean(p), true
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func underRoot(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.VolumeName(p), filepath.VolumeName(root)) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// allowed reports whether p (absolute, cleaned) is readable under the
// policy. Symlinks are resolved so a link inside a root cannot point out.
func (s *server) allowed(p string) bool {
	candidates := []string{p}
	if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
		candidates = []string{real}
	}
	for _, c := range candidates {
		ok := false
		for _, f := range s.cfg.AllowedFiles {
			if samePath(c, f) {
				ok = true
			}
		}
		for _, r := range s.cfg.AllowedRoots {
			if underRoot(c, r) {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

var errPolicy = errors.New("path outside broker policy")

func (s *server) specFor(req *wireMsg) (Spec, error) {
	spec := Spec{
		Executor:    s.cfg.Executor,
		Args:        []string{"-sandbox"},
		AllowGPU:    req.GPU,
		MemoryBytes: s.cfg.MemoryBytes,
		ParentJob:   s.cfg.ParentJob,
		Env:         append([]string(nil), s.cfg.Env...),
	}
	if req.GPU {
		spec.Args = append(spec.Args, "-sandbox-gpu")
	}
	if len(req.ReadOnlyDirs) > 8 || len(req.ReadOnlyFiles) > 300 {
		return spec, errPolicy
	}
	for _, d := range req.ReadOnlyDirs {
		c, ok := cleanAbs(d)
		if !ok || !s.allowed(c) {
			return spec, errPolicy
		}
		spec.ReadOnlyDirs = append(spec.ReadOnlyDirs, c)
	}
	for _, f := range req.ReadOnlyFiles {
		c, ok := cleanAbs(f)
		if !ok || !s.allowed(c) {
			return spec, errPolicy
		}
		spec.ReadOnlyFiles = append(spec.ReadOnlyFiles, c)
	}
	if req.OnnxRuntime != "" {
		c, ok := cleanAbs(req.OnnxRuntime)
		if !ok || !s.allowed(c) {
			return spec, errPolicy
		}
		info, err := os.Stat(c)
		if err != nil {
			return spec, errPolicy
		}
		if info.IsDir() {
			spec.ReadOnlyDirs = append(spec.ReadOnlyDirs, c)
		} else {
			spec.ReadOnlyDirs = append(spec.ReadOnlyDirs, filepath.Dir(c))
			if !s.allowed(filepath.Dir(c)) {
				return spec, errPolicy
			}
		}
		spec.Args = append(spec.Args, "-onnxruntime", c)
	}
	return spec, nil
}

func badArg(arg string) bool {
	if len(arg) > 4096 || strings.IndexByte(arg, 0) >= 0 {
		return true
	}
	for _, r := range arg {
		if unicode.IsControl(r) && r != '\t' {
			return true
		}
	}
	return false
}

func looksAbsolutePath(arg string) bool {
	if filepath.IsAbs(arg) {
		return true
	}
	if runtime.GOOS == "windows" && len(arg) >= 3 && arg[1] == ':' && (arg[2] == '\\' || arg[2] == '/') {
		return true
	}
	if strings.HasPrefix(arg, `\\`) {
		return true
	}
	return false
}

func (s *server) chainSpecFor(req *wireMsg) (ChainSpec, error) {
	spec := ChainSpec{
		Executable: s.cfg.ChainExecutable,
		ParentJob:  s.cfg.ParentJob,
	}
	if spec.Executable == "" || s.cfg.ChainLaunch == nil {
		return spec, errPolicy
	}
	dir, ok := cleanAbs(req.Dir)
	if !ok || !s.allowed(dir) {
		return spec, errPolicy
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return spec, errPolicy
	}
	spec.Dir = dir
	if len(req.Args) > 96 || len(req.Env) > 96 {
		return spec, errPolicy
	}
	for _, a := range req.Args {
		if badArg(a) {
			return spec, errPolicy
		}
		if looksAbsolutePath(a) {
			c, ok := cleanAbs(a)
			if !ok || !s.allowed(c) {
				return spec, errPolicy
			}
		}
		spec.Args = append(spec.Args, a)
	}
	for _, kv := range req.Env {
		if len(kv) > 8192 || strings.IndexByte(kv, 0) >= 0 {
			return spec, errPolicy
		}
		spec.Env = append(spec.Env, kv)
	}
	if len(req.ReadOnlyDirs) > 16 || len(req.ReadOnlyFiles) > 300 {
		return spec, errPolicy
	}
	for _, d := range req.ReadOnlyDirs {
		c, ok := cleanAbs(d)
		if !ok || !s.allowed(c) {
			return spec, errPolicy
		}
		spec.ReadOnlyDirs = append(spec.ReadOnlyDirs, c)
	}
	for _, f := range req.ReadOnlyFiles {
		c, ok := cleanAbs(f)
		if !ok || !s.allowed(c) {
			return spec, errPolicy
		}
		spec.ReadOnlyFiles = append(spec.ReadOnlyFiles, c)
	}
	return spec, nil
}

func (s *server) handleSpawn(req *wireMsg) {
	resp := &wireMsg{Type: "spawned", ID: req.ID, Kind: req.Kind}
	s.mu.Lock()
	_, dup := s.helpers[req.ID]
	closed := s.closed
	s.mu.Unlock()
	if dup || closed || req.ID == 0 {
		resp.Error = "rejected: bad id"
		_ = s.t.send(resp, nil)
		return
	}
	var h Helper
	var err error
	if req.Kind == "chain" {
		var spec ChainSpec
		spec, err = s.chainSpecFor(req)
		if err == nil {
			h, err = s.cfg.ChainLaunch(spec)
		}
	} else if req.Kind == "" {
		var spec Spec
		spec, err = s.specFor(req)
		if err == nil {
			h, err = s.cfg.Launch(spec)
		}
	} else {
		err = errPolicy
	}
	if err != nil {
		reason := "launch failed"
		if errors.Is(err, errPolicy) {
			reason = "rejected: path outside broker policy"
		} else {
			log.Printf("stage broker %s launch failed: %v", req.Kind, err)
		}
		resp.Error = reason
		_ = s.t.send(resp, nil)
		return
	}
	if req.Kind == "chain" {
		if files := h.Files(); len(files) != 2 {
			h.Kill()
			h.CloseFiles()
			resp.Error = "launch failed"
			_ = s.t.send(resp, nil)
			return
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		h.Kill()
		h.CloseFiles()
		return
	}
	s.helpers[req.ID] = h
	s.mu.Unlock()
	if s.cfg.OnSpawn != nil {
		s.cfg.OnSpawn(h.PID())
	}
	files := h.Files()
	resp.OK = true
	resp.PID = h.PID()
	resp.Files = len(files)
	err = s.t.send(resp, files)
	// The daemon now owns its copies; drop the broker's so helper EOF and
	// broken-pipe detection work.
	h.CloseFiles()
	if err != nil {
		h.Kill()
		return
	}
	go func(id uint64, h Helper) {
		<-h.Done()
		s.mu.Lock()
		if s.helpers[id] == h {
			delete(s.helpers, id)
		}
		closed := s.closed
		s.mu.Unlock()
		if !closed {
			msg := &wireMsg{Type: "exit", ID: id}
			if ec, ok := h.(interface{ ExitCode() int }); ok {
				msg.ExitCode = ec.ExitCode()
			}
			_ = s.t.send(msg, nil)
		}
	}(req.ID, h)
}

func (s *server) handleKill(req *wireMsg) {
	s.mu.Lock()
	h := s.helpers[req.ID]
	s.mu.Unlock()
	if h != nil {
		h.Kill()
	}
}

func (s *server) shutdown() {
	s.mu.Lock()
	s.closed = true
	helpers := make([]Helper, 0, len(s.helpers))
	for id, h := range s.helpers {
		helpers = append(helpers, h)
		delete(s.helpers, id)
	}
	s.mu.Unlock()
	for _, h := range helpers {
		h.Kill()
	}
	_ = s.t.close()
}

func normalizeServerConfig(cfg ServerConfig) (ServerConfig, error) {
	if cfg.Executor == "" && cfg.ChainExecutable == "" {
		return cfg, errors.New("stagebroker: executor must be absolute")
	}
	if cfg.Executor != "" {
		exe, ok := cleanAbs(cfg.Executor)
		if !ok {
			return cfg, errors.New("stagebroker: executor must be absolute")
		}
		if info, err := os.Stat(exe); err != nil || !info.Mode().IsRegular() {
			return cfg, errors.New("stagebroker: executor unavailable")
		}
		cfg.Executor = exe
		if cfg.Launch == nil {
			return cfg, errors.New("stagebroker: missing launcher")
		}
	}
	if cfg.ChainExecutable != "" {
		exe, ok := cleanAbs(cfg.ChainExecutable)
		if !ok {
			return cfg, errors.New("stagebroker: chain executor must be absolute")
		}
		if info, err := os.Stat(exe); err != nil || !info.Mode().IsRegular() {
			return cfg, errors.New("stagebroker: chain executor unavailable")
		}
		cfg.ChainExecutable = exe
		if cfg.ChainLaunch == nil {
			return cfg, errors.New("stagebroker: missing chain launcher")
		}
	}
	var roots []string
	for _, r := range cfg.AllowedRoots {
		if c, ok := cleanAbs(r); ok {
			roots = append(roots, c)
			if real, err := filepath.EvalSymlinks(c); err == nil && real != c {
				roots = append(roots, real)
			}
		}
	}
	cfg.AllowedRoots = roots
	var files []string
	for _, f := range cfg.AllowedFiles {
		if c, ok := cleanAbs(f); ok {
			files = append(files, c)
			if real, err := filepath.EvalSymlinks(c); err == nil && real != c {
				files = append(files, real)
			}
		}
	}
	cfg.AllowedFiles = files
	return cfg, nil
}

// serve runs the broker on t until the daemon side closes, then kills every
// helper it launched.
func serve(t transport, cfg ServerConfig) error {
	cfg, err := normalizeServerConfig(cfg)
	if err != nil {
		_ = t.close()
		return err
	}
	s := &server{cfg: cfg, t: t, helpers: map[uint64]Helper{}}
	defer s.shutdown()
	for {
		msg, files, err := t.recv()
		for _, f := range files {
			_ = f.Close() // the daemon never sends files to the broker
		}
		if err != nil {
			return nil
		}
		switch msg.Type {
		case "spawn":
			s.handleSpawn(msg)
		case "kill":
			s.handleKill(msg)
		default:
			return nil
		}
	}
}
