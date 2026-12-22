package hardware

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// EffectiveCPUs returns how many CPUs this process can keep busy: the CPUs
// it may be scheduled on, lowered by any cgroup v2 cpu.max quota on its
// cgroup or an ancestor (a container's CPU limit, for instance). Outside
// Linux it is the CPU count.
func EffectiveCPUs() float64 {
	n := float64(runtime.NumCPU()) // the affinity mask on Linux
	if runtime.GOOS != "linux" {
		return n
	}
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return n
	}
	return effectiveCPUs(n, "/sys/fs/cgroup", string(raw))
}

// effectiveCPUs lowers cpus to the tightest cpu.max quota found from the
// process's cgroup v2 path (from /proc/self/cgroup) up to the root.
func effectiveCPUs(cpus float64, root, procCgroup string) float64 {
	var rel string
	for _, line := range strings.Split(procCgroup, "\n") {
		if strings.HasPrefix(line, "0::") {
			rel = strings.TrimSpace(strings.TrimPrefix(line, "0::"))
			break
		}
	}
	if rel == "" {
		return cpus
	}
	dir := filepath.Join(root, filepath.Clean("/"+rel))
	for {
		if q, ok := readCPUMax(filepath.Join(dir, "cpu.max")); ok && q < cpus {
			cpus = q
		}
		if dir == root || !strings.HasPrefix(dir, root) {
			break
		}
		dir = filepath.Dir(dir)
	}
	return cpus
}

// readCPUMax parses "quota period" (quota may be "max") as CPUs.
func readCPUMax(path string) (float64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) != 2 || f[0] == "max" {
		return 0, false
	}
	quota, err1 := strconv.ParseFloat(f[0], 64)
	period, err2 := strconv.ParseFloat(f[1], 64)
	if err1 != nil || err2 != nil || quota <= 0 || period <= 0 || math.IsInf(quota, 0) {
		return 0, false
	}
	return quota / period, true
}
