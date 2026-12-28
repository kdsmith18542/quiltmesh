package hardware

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrGPUMeteringUnavailable reports that GPU busy/VRAM counters could not be
// read. Callers must report enforcement as unavailable rather than assuming
// zero usage.
var ErrGPUMeteringUnavailable = errors.New("gpu metering unavailable")

const defaultGPUCommandTimeout = 1500 * time.Millisecond

// GPUProcessUsage is one process's measured VRAM allocation, metadata only.
type GPUProcessUsage struct {
	PID       int    `json:"pid"`
	VRAMBytes uint64 `json:"vramBytes"`
}

// GPUSample is one metadata-only hardware measurement used by the resource
// governor monitor. BusyPct is the driver's utilization reading (a percentage
// of the sampling window); BusyTotal is an optional cumulative GPU-busy
// counter for drivers that expose one. ProcessesKnown must be true only when
// Processes is a complete attribution of GPU compute processes.
type GPUSample struct {
	At             time.Time         `json:"at"`
	Source         string            `json:"source,omitempty"`
	Available      bool              `json:"available"`
	BusyPct        float64           `json:"busyPct"`
	BusyTotal      time.Duration     `json:"busyTotal,omitempty"`
	BusyTotalKnown bool              `json:"busyTotalKnown,omitempty"`
	VRAMUsedBytes  uint64            `json:"vramUsedBytes"`
	VRAMTotalBytes uint64            `json:"vramTotalBytes"`
	Processes      []GPUProcessUsage `json:"processes,omitempty"`
	ProcessesKnown bool              `json:"processesKnown"`
	Approximate    bool              `json:"approximate,omitempty"`
}

// GPUSampler samples GPU busy time and per-process VRAM. Implementations must
// be safe for concurrent use or used by one monitor loop; the monitor
// serializes calls.
type GPUSampler interface {
	Sample(ctx context.Context) (GPUSample, error)
}

// CommandRunner runs a command and returns stdout. It is injectable so the
// NVIDIA sampler can be tested without a GPU.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// NVIDIASampler reads utilization and memory from nvidia-smi. It does not
// initialise a GPU context, so it is safe to run from the governor watchdog.
type NVIDIASampler struct {
	Run CommandRunner
	Now func() time.Time
}

// DefaultGPUSampler returns the production sampler chain. On Linux and macOS
// it uses NVIDIA nvidia-smi first, then Linux amdgpu sysfs busy/VRAM metrics
// (no per-process attribution, so active GPU donation fails closed there). On
// Windows it uses the Windows GPU performance counters, which cover NVIDIA,
// AMD and Intel adapters and provide per-process dedicated memory. On hosts
// with no supported sampler it reports ErrGPUMeteringUnavailable, and the
// resource monitor reports that honestly and fails closed for active GPU
// donation.
func DefaultGPUSampler() GPUSampler {
	return defaultGPUSampler()
}

func (s *NVIDIASampler) Sample(ctx context.Context) (GPUSample, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	run := s.Run
	if run == nil {
		run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		}
	}
	sample := GPUSample{
		At:          now(),
		Source:      "nvidia-smi",
		Approximate: true,
	}
	gctx, cancel := context.WithTimeout(ctx, defaultGPUCommandTimeout)
	raw, err := run(gctx, "nvidia-smi",
		"--query-gpu=utilization.gpu,memory.used,memory.total",
		"--format=csv,noheader,nounits")
	cancel()
	if err != nil {
		return sample, fmt.Errorf("%w: %v", ErrGPUMeteringUnavailable, err)
	}
	busyPct, used, total, err := ParseNVIDIAGPUOutput(string(raw))
	if err != nil {
		return sample, fmt.Errorf("%w: %v", ErrGPUMeteringUnavailable, err)
	}
	sample.Available = true
	sample.BusyPct = busyPct
	sample.VRAMUsedBytes = used
	sample.VRAMTotalBytes = total

	pctx, pcancel := context.WithTimeout(ctx, defaultGPUCommandTimeout)
	rawProcs, perr := run(pctx, "nvidia-smi",
		"--query-compute-apps=pid,used_memory",
		"--format=csv,noheader,nounits")
	pcancel()
	if perr == nil {
		processes, known := ParseNVIDIAProcessOutput(string(rawProcs))
		if known {
			sample.Processes = processes
			sample.ProcessesKnown = true
		}
	}
	return sample, nil
}

// ParseNVIDIAGPUOutput parses nounits CSV rows of
// utilization.gpu,memory.used,memory.total (MiB) and aggregates multiple GPUs
// conservatively: max utilization, summed memory.
func ParseNVIDIAGPUOutput(raw string) (busyPct float64, usedBytes, totalBytes uint64, err error) {
	lines := nonEmptyCSVLines(raw)
	if len(lines) == 0 {
		return 0, 0, 0, errors.New("empty nvidia-smi GPU output")
	}
	for _, line := range lines {
		fields := strings.Split(line, ",")
		if len(fields) != 3 {
			return 0, 0, 0, errors.New("malformed nvidia-smi GPU row")
		}
		utilText := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(fields[0]), "%"))
		util, err := strconv.ParseFloat(utilText, 64)
		if err != nil || math.IsNaN(util) || math.IsInf(util, 0) || util < 0 || util > 100 {
			return 0, 0, 0, errors.New("invalid nvidia-smi utilization")
		}
		if util > busyPct {
			busyPct = util
		}
		usedMiB, err := parseNVIDIAMemoryMiB(fields[1])
		if err != nil {
			return 0, 0, 0, err
		}
		totalMiB, err := parseNVIDIAMemoryMiB(fields[2])
		if err != nil {
			return 0, 0, 0, err
		}
		used, ok := mibToBytesSum(usedBytes, usedMiB)
		if !ok {
			return 0, 0, 0, errors.New("nvidia-smi memory overflow")
		}
		total, ok := mibToBytesSum(totalBytes, totalMiB)
		if !ok {
			return 0, 0, 0, errors.New("nvidia-smi memory overflow")
		}
		usedBytes, totalBytes = used, total
	}
	return busyPct, usedBytes, totalBytes, nil
}

// ParseNVIDIAProcessOutput parses nounits CSV rows of pid,used_memory (MiB)
// from `nvidia-smi --query-compute-apps`. It aggregates multiple entries for
// the same PID and sorts by PID. known is false when the output is
// malformed, so the caller never mistakes unattributed memory for zero
// usage. A process listed by the query is a GPU compute process even when
// its used_memory reads as [N/A] (some drivers); that entry is kept with
// zero bytes rather than failing the whole attribution.
func ParseNVIDIAProcessOutput(raw string) (processes []GPUProcessUsage, known bool) {
	lines := nonEmptyCSVLines(raw)
	byPID := map[int]uint64{}
	for _, line := range lines {
		if strings.Contains(strings.ToLower(line), "no running processes") {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 2 {
			return nil, false
		}
		pidText := strings.TrimSpace(fields[0])
		pid64, err := strconv.ParseInt(pidText, 10, 32)
		if err != nil || pid64 <= 0 {
			return nil, false
		}
		pid := int(pid64)
		memText := strings.TrimSpace(fields[1])
		usedMiB, err := parseNVIDIAMemoryMiB(memText)
		if err != nil {
			// [N/A] / unreadable text: the process is still a GPU compute
			// app. Keep it with zero bytes. A parseable-but-invalid number
			// (negative) is malformed output and fails attribution.
			lower := strings.ToLower(memText)
			if lower == "[n/a]" || lower == "n/a" || lower == "" {
				usedMiB = 0
			} else {
				return nil, false
			}
		}
		bytes, ok := mibToBytes(usedMiB)
		if !ok {
			return nil, false
		}
		sum, ok := bytesAdd(byPID[pid], bytes)
		if !ok {
			return nil, false
		}
		byPID[pid] = sum
	}
	out := make([]GPUProcessUsage, 0, len(byPID))
	for pid, vram := range byPID {
		out = append(out, GPUProcessUsage{PID: pid, VRAMBytes: vram})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, true
}

func nonEmptyCSVLines(raw string) []string {
	var lines []string
	for _, line := range strings.Split(raw, "\n") {
		if line = strings.TrimSpace(strings.TrimSuffix(line, "\r")); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func parseNVIDIAMemoryMiB(raw string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, errors.New("invalid nvidia-smi memory value")
	}
	return v, nil
}

func mibToBytes(mib float64) (uint64, bool) {
	const uint64Limit = float64(^uint64(0))
	bytes := mib * 1024 * 1024
	if math.IsNaN(bytes) || math.IsInf(bytes, 0) || bytes < 0 || bytes >= uint64Limit {
		return 0, false
	}
	return uint64(math.Round(bytes)), true
}

func mibToBytesSum(current uint64, mib float64) (uint64, bool) {
	bytes, ok := mibToBytes(mib)
	if !ok {
		return 0, false
	}
	return bytesAdd(current, bytes)
}

func bytesAdd(a, b uint64) (uint64, bool) {
	if a > ^uint64(0)-b {
		return 0, false
	}
	return a + b, true
}
