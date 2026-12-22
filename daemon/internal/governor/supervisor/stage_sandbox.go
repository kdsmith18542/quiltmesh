package supervisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// StageSandboxOptions configures the tighter OS sandbox for the separate
// qm-stage-exec helper process. Paths are read-only allowlists; the helper
// has no writable state directory and no network access.
type StageSandboxOptions struct {
	ReadOnlyDirs  []string
	ReadOnlyFiles []string
	// AllowGPU grants write access to accelerator device nodes for an
	// explicitly requested GPU/accelerator execution provider. CPU-only
	// helpers keep the device-free allowlist.
	AllowGPU bool
}

// ErrStageSandboxUnavailable reports that tighter stage-helper confinement is
// not implemented or supported on this platform/kernel. Callers that request
// a sandbox must fail closed rather than running the helper unconfined.
var ErrStageSandboxUnavailable = errors.New("stage sandbox unavailable")

// StageHelperSpec describes one qm-stage-exec launch that the parent confines
// from outside (Windows AppContainer + Job Object, macOS Seatbelt). Linux
// helpers confine themselves instead (ApplyStageSandbox).
type StageHelperSpec struct {
	// Executor is the absolute qm-stage-exec path. It is the only program the
	// confined process may run.
	Executor string
	Args     []string
	// ReadOnlyDirs/ReadOnlyFiles are the only user paths the helper may
	// read: the ONNX Runtime directory and the verified stage graph/weights.
	ReadOnlyDirs  []string
	ReadOnlyFiles []string
	// AllowGPU admits the accelerator services an explicitly requested GPU
	// execution provider needs (macOS IOKit/Metal; DirectML needs nothing
	// extra inside an AppContainer).
	AllowGPU bool
	// MemoryBytes caps the helper's job memory on Windows (0 = no own cap;
	// a ParentJob cap still applies).
	MemoryBytes uint64
	// ParentJob, when non-zero on Windows, is a Job Object handle the helper
	// job is nested under so the daemon's CPU/memory envelope still covers
	// the helper when the governor launches it.
	ParentJob uintptr
	Env       []string
	// Stderr optionally receives the helper's stderr (default: discarded).
	Stderr *os.File
}

// StageHelper is a running confined qm-stage-exec process. Stdin/Stdout are
// the parent's ends of the helper's stdio (the same socket on macOS).
type StageHelper struct {
	Stdin    *os.File
	Stdout   *os.File
	pid      int
	done     chan struct{}
	exitCode int
	killFn   func()
	cpuFn    func() (time.Duration, bool)
	once     sync.Once
}

// PID returns the helper process ID.
func (h *StageHelper) PID() int { return h.pid }

// Done is closed when the helper process has exited.
func (h *StageHelper) Done() <-chan struct{} { return h.done }

// CPUTime returns the helper's user+system CPU time through the launcher's
// own process handle (the confined helper may refuse PID-based queries).
func (h *StageHelper) CPUTime() (time.Duration, bool) {
	if h == nil || h.cpuFn == nil {
		return 0, false
	}
	return h.cpuFn()
}

// ExitCode returns the helper's exit status once Done is closed.
func (h *StageHelper) ExitCode() int {
	<-h.done
	return h.exitCode
}

// Kill terminates the helper (and its job/process group).
func (h *StageHelper) Kill() {
	if h == nil {
		return
	}
	h.once.Do(func() {
		if h.killFn != nil {
			h.killFn()
		}
	})
}

// Files returns the distinct parent-side stdio files (one socket on macOS,
// stdin write end + stdout read end on Windows) in a fixed order.
func (h *StageHelper) Files() []*os.File {
	if h.Stdin == h.Stdout {
		return []*os.File{h.Stdin}
	}
	return []*os.File{h.Stdin, h.Stdout}
}

// CloseFiles releases the parent's copies of the stdio files (after they
// were handed to another process, or when the caller is done).
func (h *StageHelper) CloseFiles() {
	for _, f := range h.Files() {
		if f != nil {
			_ = f.Close()
		}
	}
}

func validateStageSandboxPaths(dirs, files []string) ([]string, []string, error) {
	cleanDirs := make([]string, 0, len(dirs))
	seenDir := map[string]bool{}
	for _, raw := range dirs {
		raw = filepath.Clean(raw)
		if raw == "" || raw == "." || !filepath.IsAbs(raw) {
			return nil, nil, fmt.Errorf("stage sandbox read-only dir must be absolute")
		}
		info, err := os.Stat(raw)
		if err != nil || !info.IsDir() {
			return nil, nil, fmt.Errorf("stage sandbox read-only dir unavailable")
		}
		if !seenDir[raw] {
			seenDir[raw] = true
			cleanDirs = append(cleanDirs, raw)
		}
	}
	cleanFiles := make([]string, 0, len(files))
	seenFile := map[string]bool{}
	for _, raw := range files {
		raw = filepath.Clean(raw)
		if raw == "" || raw == "." || !filepath.IsAbs(raw) {
			return nil, nil, fmt.Errorf("stage sandbox read-only file must be absolute")
		}
		info, err := os.Stat(raw)
		if err != nil || !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("stage sandbox read-only file unavailable")
		}
		if !seenFile[raw] {
			seenFile[raw] = true
			cleanFiles = append(cleanFiles, raw)
		}
	}
	return cleanDirs, cleanFiles, nil
}

// validateStageHelperSpec checks the executor and allowlist paths.
func validateStageHelperSpec(spec StageHelperSpec) (StageHelperSpec, error) {
	exe := filepath.Clean(spec.Executor)
	if exe == "" || exe == "." || !filepath.IsAbs(exe) {
		return spec, fmt.Errorf("stage helper executor must be absolute")
	}
	if info, err := os.Stat(exe); err != nil || !info.Mode().IsRegular() {
		return spec, fmt.Errorf("stage helper executor unavailable")
	}
	dirs, files, err := validateStageSandboxPaths(spec.ReadOnlyDirs, spec.ReadOnlyFiles)
	if err != nil {
		return spec, err
	}
	spec.Executor = exe
	spec.ReadOnlyDirs = dirs
	spec.ReadOnlyFiles = files
	return spec, nil
}
