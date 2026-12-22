// Package hardware detects a conservative hardware profile for the UI and
// the future compiler. The MVP only needs plain facts (CPU, RAM, disk and an
// optional NVIDIA name/VRAM query); it never initialises a GPU context.
package hardware

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type Profile struct {
	OS                string  `json:"os"`
	Arch              string  `json:"arch"`
	CPUCores          int     `json:"cpuCores"`
	RAMTotalBytes     uint64  `json:"ramTotalBytes"`
	RAMAvailableBytes uint64  `json:"ramAvailableBytes"`
	DiskFreeBytes     uint64  `json:"diskFreeBytes"`
	DiskTotalBytes    uint64  `json:"diskTotalBytes,omitempty"`
	GPU               string  `json:"gpu"`
	VRAMGb            float64 `json:"vramGb"`
}

func Detect(stateDir string) Profile {
	p := Profile{
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		CPUCores: runtime.NumCPU(),
		GPU:      "Not detected",
	}
	readMeminfo(&p)
	p.DiskTotalBytes, p.DiskFreeBytes = diskUsage(stateDir)
	if name, vram := DetectGPU(); name != "" {
		p.GPU, p.VRAMGb = name, vram
	} else if name, vram, ok := HostGPUFromEnv(); ok {
		p.GPU, p.VRAMGb = name, vram
	}
	return p
}

// Environment variables a supervisor that runs outside the daemon's sandbox
// uses to pass on the GPU it detected (the sandbox can hide the GPU tools).
const (
	EnvHostGPU     = "QUILTMESH_HOST_GPU"
	EnvHostVRAMMiB = "QUILTMESH_HOST_VRAM_MIB"
)

// DetectGPU returns the largest GPU's name and VRAM in GB, or "" when none is
// found. Platform probes run first (the Windows display driver registry);
// nvidia-smi is the fallback. It never initialises a GPU context.
func DetectGPU() (string, float64) {
	if name, vram := detectPlatformGPU(); name != "" {
		return name, vram
	}
	var p Profile
	detectNVIDIA(&p)
	if p.GPU == "" {
		return "", 0
	}
	return p.GPU, p.VRAMGb
}

// HostGPUEnv returns the environment entries that pass a detected GPU to a
// sandboxed child, or nil when no GPU was found.
func HostGPUEnv(name string, vramGB float64) []string {
	name = strings.TrimSpace(name)
	if name == "" || vramGB <= 0 {
		return nil
	}
	return []string{
		EnvHostGPU + "=" + name,
		EnvHostVRAMMiB + "=" + strconv.FormatInt(int64(vramGB*1024+0.5), 10),
	}
}

// HostGPUFromEnv reads a GPU passed on by the supervisor.
func HostGPUFromEnv() (string, float64, bool) {
	name := strings.TrimSpace(os.Getenv(EnvHostGPU))
	mib, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(EnvHostVRAMMiB)), 64)
	if name == "" || len(name) > 200 || err != nil || mib <= 0 || mib > 1<<24 {
		return "", 0, false
	}
	return name, mib / 1024, true
}

func parseMeminfo(raw string, p *Profile) {
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			p.RAMTotalBytes = kb * 1024
		case "MemAvailable:":
			p.RAMAvailableBytes = kb * 1024
		}
	}
}

func detectNVIDIA(p *Profile) {
	// The first nvidia-smi call after boot can take a few seconds while the
	// driver wakes the card.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path := nvidiaSMIPath()
	if path == "" {
		return
	}
	cmd := exec.CommandContext(ctx, path, "--query-gpu=name,memory.total", "--format=csv,noheader,nounits")
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return
	}
	first := strings.Split(strings.TrimSpace(string(out)), "\n")[0]
	parts := strings.Split(first, ",")
	if len(parts) < 2 {
		return
	}
	name := strings.TrimSpace(parts[0])
	mib, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err != nil {
		name = strings.TrimSpace(parts[0])
	}
	if name != "" {
		p.GPU = name
		p.VRAMGb = mib / 1024
	}
}
