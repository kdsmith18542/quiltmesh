package hardware

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type amdFdInfo struct {
	Pdev      string
	ClientID  string
	VRAMBytes uint64
	HasVRAM   bool
}

// parseAMDGPUFDInfo parses one /proc/<pid>/fdinfo/<fd> for the amdgpu DRM
// client memory keys. isAMDGPU is false for another driver's fd; valid is
// false when an amdgpu memory value is present but malformed.
func parseAMDGPUFDInfo(raw string) (info amdFdInfo, isAMDGPU, valid bool) {
	fields := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	if fields["drm-driver"] != "amdgpu" {
		return amdFdInfo{}, false, true
	}
	info.Pdev = fields["drm-pdev"]
	info.ClientID = fields["drm-client-id"]
	parseSize := func(key string) (uint64, bool, bool) { // value, present, valid
		raw, ok := fields[key]
		if !ok {
			return 0, false, true
		}
		v, ok := parseDRMUsageBytes(raw)
		return v, true, ok
	}
	resident, hasResident, ok1 := parseSize("drm-resident-vram")
	legacy, hasLegacy, ok2 := parseSize("drm-memory-vram")
	total, hasTotal, ok3 := parseSize("drm-total-vram")
	evicted, _, ok4 := parseSize("amd-evicted-vram")
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return info, true, false
	}
	switch {
	case hasResident:
		info.VRAMBytes, info.HasVRAM = resident, true
	case hasLegacy:
		info.VRAMBytes, info.HasVRAM = legacy, true
	case hasTotal:
		if evicted > total {
			evicted = total
		}
		info.VRAMBytes, info.HasVRAM = total-evicted, true
	}
	return info, true, true
}

func parseDRMUsageBytes(raw string) (uint64, bool) {
	parts := strings.Fields(raw)
	if len(parts) == 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return 0, false
	}
	unit := "b"
	if len(parts) > 1 {
		unit = strings.ToLower(parts[1])
	}
	var mult uint64
	switch unit {
	case "b", "bytes":
		mult = 1
	case "kib":
		mult = 1 << 10
	case "mib":
		mult = 1 << 20
	case "gib":
		mult = 1 << 30
	default:
		return 0, false
	}
	if n > math.MaxUint64/mult {
		return 0, false
	}
	return n * mult, true
}

// scanAMDGPUProcesses reads amdgpu per-process VRAM from fdinfo under procRoot.
// Duplicate fds of the same DRM client are counted once.
func scanAMDGPUProcesses(procRoot string) ([]GPUProcessUsage, bool) {
	if procRoot == "" {
		procRoot = "/proc"
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, false
	}
	byPID := map[int]uint64{}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		fdDir := filepath.Join(procRoot, entry.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue // another user's process or a process that exited
		}
		seen := map[string]bool{}
		for _, fd := range fds {
			fdPath := filepath.Join(fdDir, fd.Name())
			target, err := os.Readlink(fdPath)
			if err != nil || !strings.HasPrefix(target, "/dev/dri/") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(procRoot, entry.Name(), "fdinfo", fd.Name()))
			if err != nil {
				continue
			}
			info, isAMD, valid := parseAMDGPUFDInfo(string(raw))
			if !isAMD {
				continue
			}
			if !valid {
				return nil, false
			}
			key := "fd:" + fd.Name()
			if info.ClientID != "" {
				key = info.Pdev + "\x00" + info.ClientID
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			sum, ok := bytesAdd(byPID[pid], info.VRAMBytes)
			if !ok {
				return nil, false
			}
			byPID[pid] = sum
		}
	}
	out := make([]GPUProcessUsage, 0, len(byPID))
	for pid, bytes := range byPID {
		out = append(out, GPUProcessUsage{PID: pid, VRAMBytes: bytes})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, true
}
