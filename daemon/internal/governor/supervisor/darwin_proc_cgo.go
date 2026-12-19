//go:build darwin && cgo

package supervisor

/*
#include <libproc.h>
#include <sys/resource.h>
#include <mach/mach_time.h>
#include <stdint.h>

static int qm_sup_rusage(int pid, uint64_t *cpu, uint64_t *foot) {
	struct rusage_info_v2 ri;
	if (proc_pid_rusage(pid, RUSAGE_INFO_V2, (rusage_info_t *)&ri) != 0) return -1;
	*cpu = ri.ri_user_time + ri.ri_system_time;
	*foot = ri.ri_phys_footprint;
	return 0;
}
static double qm_sup_timebase(void) {
	mach_timebase_info_data_t t;
	mach_timebase_info(&t);
	return (double)t.numer / (double)t.denom;
}
static int qm_sup_ppid(int pid) {
	struct proc_bsdshortinfo si;
	if (proc_pidinfo(pid, PROC_PIDT_SHORTBSDINFO, 0, &si, sizeof si) != sizeof si) return -1;
	return (int)si.pbsi_ppid;
}
static int qm_sup_path(int pid, char *buf, int n) {
	return proc_pidpath(pid, buf, (uint32_t)n);
}
static int qm_sup_allpids(int *buf, int n) {
	return proc_listallpids(buf, n * (int)sizeof(int));
}
*/
import "C"

import (
	"time"
	"unsafe"
)

const procMetricsAvailable = true

var darwinTimebaseNanos = float64(C.qm_sup_timebase())

// procUsage returns the cumulative CPU time and physical footprint for pid.
func procUsage(pid int) (time.Duration, uint64, bool) {
	var cpu, foot C.uint64_t
	if C.qm_sup_rusage(C.int(pid), &cpu, &foot) != 0 {
		return 0, 0, false
	}
	return time.Duration(float64(cpu) * darwinTimebaseNanos), uint64(foot), true
}

// procParents maps every visible pid to its parent pid.
func procParents() map[int]int {
	const maxPids = 16384
	buf := make([]C.int, maxPids)
	n := int(C.qm_sup_allpids(&buf[0], C.int(len(buf))))
	if n < 0 {
		return nil
	}
	if n > len(buf) {
		n = len(buf)
	}
	m := make(map[int]int, n)
	for i := 0; i < n; i++ {
		p := int(buf[i])
		if p <= 0 {
			continue
		}
		if pp := int(C.qm_sup_ppid(C.int(p))); pp >= 0 {
			m[p] = pp
		}
	}
	return m
}

// procExePath returns the executable path of pid ("" if unknown).
func procExePath(pid int) string {
	buf := make([]byte, 4096)
	n := int(C.qm_sup_path(C.int(pid), (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))))
	if n <= 0 {
		return ""
	}
	return string(buf[:n])
}
