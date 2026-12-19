//go:build darwin

package hardware

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// readMeminfo uses sysctl(3) directly: the sandboxed daemon may not start
// other programs. vm_stat (which also counts inactive pages) is used when
// it can run; otherwise available memory is free + speculative + purgeable
// pages, which errs low.
func readMeminfo(p *Profile) {
	if v, err := unix.SysctlUint64("hw.memsize"); err == nil {
		p.RAMTotalBytes = v
	}
	var avail uint64
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "vm_stat").Output(); err == nil {
		pageSize, free, inactive, speculative := parseVMStat(string(out))
		avail = (free + inactive + speculative) * pageSize
	} else {
		pageSize, err := unix.SysctlUint32("vm.pagesize")
		if err != nil {
			return
		}
		var pages uint64
		for _, name := range []string{"vm.page_free_count", "vm.page_speculative_count", "vm.page_purgeable_count"} {
			if v, err := unix.SysctlUint32(name); err == nil {
				pages += uint64(v)
			}
		}
		avail = pages * uint64(pageSize)
	}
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
