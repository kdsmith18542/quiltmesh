//go:build linux

package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/landlock-lsm/go-landlock/landlock"
	llsyscall "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// stageGPUDevicePaths returns existing accelerator device nodes that an
// explicitly requested GPU execution provider may need. Rules are only added
// when the helper is configured for an accelerator provider.
func stageGPUDevicePaths() []string {
	patterns := []string{
		"/dev/nvidiactl",
		"/dev/nvidia-uvm",
		"/dev/nvidia-uvm-tools",
		"/dev/nvidia-modeset",
		"/dev/nvidia[0-9]*",
		"/dev/nvidia-caps/*",
		"/dev/dri/renderD*",
		"/dev/kfd",
	}
	seen := map[string]bool{}
	var out []string
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(pattern)
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil || info.IsDir() {
				continue
			}
			clean := filepath.Clean(m)
			if !seen[clean] {
				seen[clean] = true
				out = append(out, clean)
			}
		}
	}
	sort.Strings(out)
	return out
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

// ApplyStageSandbox restricts the calling qm-stage-exec process with a
// dedicated Linux Landlock filesystem allowlist plus a seccomp syscall filter.
// Unlike the daemon's supervisor domain, it grants no writable state
// directory and no network sockets: only the system runtime directories,
// the stage graph/weight/ONNX runtime files, and character devices needed by
// the Go/ONNX runtimes are reachable. It fails closed if either layer cannot
// be enforced.
func ApplyStageSandbox(opts StageSandboxOptions) (Report, error) {
	abi, err := llsyscall.LandlockGetABIVersion()
	if err != nil || abi <= 0 {
		return Report{}, fmt.Errorf("%w: landlock unavailable", ErrStageSandboxUnavailable)
	}
	dirs, files, err := validateStageSandboxPaths(opts.ReadOnlyDirs, opts.ReadOnlyFiles)
	if err != nil {
		return Report{}, err
	}
	// System runtime trees only; no home, /tmp, state, /etc (except loader and
	// timezone cache), network configuration or other user data.
	roDirs := []string{"/usr", "/lib", "/lib64", "/bin", "/sbin"}
	roDirs = append(roDirs, dirs...)
	roFiles := []string{
		"/etc/ld.so.cache",
		"/etc/ld.so.preload",
		"/etc/localtime",
		"/dev/urandom",
		"/dev/random",
	}
	roFiles = append(roFiles, files...)
	var gpuDevicePaths []string
	if opts.AllowGPU {
		// CUDA/ONNX Runtime read CPU topology and process memory layout plus
		// NVIDIA driver metadata during device initialization; permit only
		// these read-only introspection paths, never general /proc or /sys.
		roDirs = append(roDirs,
			"/sys/devices/system/cpu",
			"/sys/devices/system/node",
			"/sys/bus/pci/devices",
			"/sys/devices/system/memory",
		)
		roFiles = append(roFiles,
			"/proc/cpuinfo",
			"/proc/stat",
			"/proc/self/maps",
			"/proc/self/cmdline",
			"/proc/self/status",
			"/proc/devices",
			"/proc/modules",
			"/proc/sys/vm/mmap_min_addr",
			"/sys/devices/system/memory/block_size_bytes",
		)
		if info, err := os.Stat("/proc/driver/nvidia"); err == nil && info.IsDir() {
			roDirs = append(roDirs, "/proc/driver/nvidia")
		}
		gpuDevicePaths = stageGPUDevicePaths()
	}
	rules := []landlock.Rule{
		landlock.RODirs(roDirs...).IgnoreIfMissing(),
		landlock.ROFiles(roFiles...).IgnoreIfMissing(),
		landlock.RWFiles("/dev/null", "/dev/zero", "/dev/full").IgnoreIfMissing(),
	}
	if len(gpuDevicePaths) > 0 {
		rules = append(rules, landlock.RWFiles(gpuDevicePaths...).WithIoctlDev().IgnoreIfMissing())
	}
	if opts.AllowGPU {
		// Runtime worker threads set their own /proc/self/task/<tid>/comm
		// label. Restrict writable procfs access to this process's task dir.
		rules = append(rules, landlock.RWDirs("/proc/self/task").IgnoreIfMissing())
	}
	// V8 carries all FS rights plus TCP-network and IPC-scope restrictions; no
	// network rules means TCP bind/connect and cross-domain IPC fail closed.
	if err := landlock.V8.BestEffort().Restrict(rules...); err != nil {
		return Report{}, fmt.Errorf("%w: landlock restrict: %v", ErrStageSandboxUnavailable, err)
	}
	if err := denyStageHelperSyscalls(opts.AllowGPU); err != nil {
		return Report{}, fmt.Errorf("%w: seccomp: %v", ErrStageSandboxUnavailable, err)
	}
	return FinalizeReport(Report{
		Platform:    "linux",
		Layers:      []Layer{{Name: "landlock", Status: StatusEnforced}, {Name: "seccomp", Status: StatusEnforced}},
		LandlockABI: abi,
		Supervised:  true,
	}), nil
}

// StageSandboxSupported reports whether the current kernel exposes Landlock.
func StageSandboxSupported() bool {
	abi, err := llsyscall.LandlockGetABIVersion()
	return err == nil && abi > 0
}
