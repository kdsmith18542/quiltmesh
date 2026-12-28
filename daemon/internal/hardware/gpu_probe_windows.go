//go:build windows

package hardware

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows/registry"
)

// displayClassKey lists every display adapter with its driver description
// and dedicated memory size; reading it needs no GPU tools and covers
// NVIDIA, AMD and Intel.
const displayClassKey = `SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}`

func detectPlatformGPU() (string, float64) {
	adapters, err := windowsDisplayAdapters()
	if err != nil {
		return "", 0
	}
	return pickAdapter(adapters)
}

func windowsDisplayAdapters() ([]displayAdapter, error) {
	root, err := registry.OpenKey(registry.LOCAL_MACHINE, displayClassKey, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	names, err := root.ReadSubKeyNames(64)
	if err != nil && len(names) == 0 {
		return nil, err
	}
	adapters := make([]displayAdapter, 0, len(names))
	for _, sub := range names {
		if len(sub) != 4 { // adapter instances are 0000, 0001, ...
			continue
		}
		k, err := registry.OpenKey(root, sub, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		desc, _, _ := k.GetStringValue("DriverDesc")
		var mem uint64
		if v, _, err := k.GetIntegerValue("HardwareInformation.qwMemorySize"); err == nil {
			mem = v
		} else if raw, _, err := k.GetBinaryValue("HardwareInformation.qwMemorySize"); err == nil {
			mem = memoryFromBinary(raw)
		} else if v, _, err := k.GetIntegerValue("HardwareInformation.MemorySize"); err == nil {
			mem = v
		} else if raw, _, err := k.GetBinaryValue("HardwareInformation.MemorySize"); err == nil {
			mem = memoryFromBinary(raw)
		}
		k.Close()
		adapters = append(adapters, displayAdapter{Name: desc, MemoryBytes: mem})
	}
	return adapters, nil
}

func nvidiaSMIPath() string {
	if p, err := exec.LookPath("nvidia-smi.exe"); err == nil {
		return p
	}
	candidates := []string{
		filepath.Join(os.Getenv("SystemRoot"), "System32", "nvidia-smi.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "NVIDIA Corporation", "NVSMI", "nvidia-smi.exe"),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

const createNoWindow = 0x08000000

// hideWindow stops a console tool from flashing a window when the daemon runs
// without a console.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
