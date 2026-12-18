//go:build darwin

package hardware

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func readMeminfo(p *Profile) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "sysctl", "-n", "hw.memsize").Output(); err == nil {
		if v, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64); err == nil {
			p.RAMTotalBytes = v
		}
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel2()
	out, err := exec.CommandContext(ctx2, "vm_stat").Output()
	if err != nil {
		return
	}
	pageSize, free, inactive, speculative := parseVMStat(string(out))
	avail := (free + inactive + speculative) * pageSize
	if avail > p.RAMTotalBytes {
		avail = p.RAMTotalBytes
	}
	p.RAMAvailableBytes = avail
}

func parseVMStat(raw string) (pageSize, free, inactive, speculative uint64) {
	pageSize = 4096
	for _, line := range strings.Split(raw, "\n") {
		if i := strings.Index(line, "page size of "); i >= 0 {
			rest := line[i+len("page size of "):]
			if fields := strings.Fields(rest); len(fields) > 0 {
				if v, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
					pageSize = v
				}
			}
		}
		switch {
		case strings.HasPrefix(line, "Pages free:"):
			free = parsePageCount(line)
		case strings.HasPrefix(line, "Pages inactive:"):
			inactive = parsePageCount(line)
		case strings.HasPrefix(line, "Pages speculative:"):
			speculative = parsePageCount(line)
		}
	}
	return pageSize, free, inactive, speculative
}

func parsePageCount(line string) uint64 {
	_, rest, ok := strings.Cut(line, ":")
	if !ok {
		return 0
	}
	rest = strings.TrimSuffix(strings.TrimSpace(rest), ".")
	v, err := strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return 0
	}
	return v
}
