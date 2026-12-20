// Package hardware detects a conservative hardware profile for the UI and
// the future compiler. The MVP only needs plain facts (CPU, RAM, disk and an
// optional NVIDIA name/VRAM query); it never initialises a GPU context.
package hardware

import (
	"context"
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
	detectNVIDIA(&p)
	return p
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
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits").Output()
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
