package hardware

import (
	"math"
	"strconv"
	"strings"
)

// gpuCounterItem is one decoded Windows GPU performance counter sample.
type gpuCounterItem struct {
	Name  string
	Value float64
	Valid bool
}

func counterBytes(v float64) (uint64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v >= float64(^uint64(0)) {
		return 0, false
	}
	return uint64(math.Round(v)), true
}

// parseWindowsProcessMemory turns Windows "GPU Process Memory(*)\Dedicated
// Usage" instances (pid_<pid>_luid_...) into per-PID bytes, summing multiple
// adapters for the same process. The desktop itself is always listed, so an
// empty list means that nothing was read.
func parseWindowsProcessMemory(items []gpuCounterItem) ([]GPUProcessUsage, bool) {
	if len(items) == 0 {
		return nil, false
	}
	byPID := map[int]uint64{}
	for _, item := range items {
		if !item.Valid {
			return nil, false
		}
		if !strings.HasPrefix(item.Name, "pid_") {
			return nil, false
		}
		rest := strings.TrimPrefix(item.Name, "pid_")
		num := rest
		if i := strings.IndexByte(rest, '_'); i >= 0 {
			num = rest[:i]
		}
		pid, err := strconv.ParseInt(num, 10, 32)
		if err != nil || pid < 0 {
			return nil, false
		}
		bytes, ok := counterBytes(item.Value)
		if !ok {
			return nil, false
		}
		sum, ok := bytesAdd(byPID[int(pid)], bytes)
		if !ok {
			return nil, false
		}
		byPID[int(pid)] = sum
	}
	out := make([]GPUProcessUsage, 0, len(byPID))
	for pid, bytes := range byPID {
		out = append(out, GPUProcessUsage{PID: pid, VRAMBytes: bytes})
	}
	return out, true
}

// parseWindowsEngineUtilization reads Windows "GPU Engine(*)\Utilization
// Percentage" instances. It sums concurrent process usage per engine type and
// takes the busiest type, capped at 100%.
func parseWindowsEngineUtilization(items []gpuCounterItem) (float64, bool) {
	byEngine := map[string]float64{}
	for _, item := range items {
		if !item.Valid || math.IsNaN(item.Value) || math.IsInf(item.Value, 0) || item.Value < 0 {
			return 0, false
		}
		i := strings.LastIndex(item.Name, "_engtype_")
		if i < 0 {
			return 0, false
		}
		engine := item.Name[i+len("_engtype_"):]
		if engine == "" {
			return 0, false
		}
		byEngine[engine] += item.Value
	}
	busy := 0.0
	for _, v := range byEngine {
		if v > busy {
			busy = v
		}
	}
	if busy > 100 {
		busy = 100
	}
	return busy, true
}

func sumWindowsAdapterMemory(items []gpuCounterItem) (uint64, bool) {
	var total uint64
	for _, item := range items {
		if !item.Valid {
			return 0, false
		}
		bytes, ok := counterBytes(item.Value)
		if !ok {
			return 0, false
		}
		total, ok = bytesAdd(total, bytes)
		if !ok {
			return 0, false
		}
	}
	return total, true
}
