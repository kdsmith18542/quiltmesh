//go:build darwin

package main

/*
#include <libproc.h>
#include <sys/resource.h>
#include <mach/mach_time.h>
#include <stdint.h>

static int qm_rusage(int pid, uint64_t *cpu, uint64_t *foot) {
	struct rusage_info_v2 ri;
	if (proc_pid_rusage(pid, RUSAGE_INFO_V2, (rusage_info_t *)&ri) != 0) return -1;
	*cpu = ri.ri_user_time + ri.ri_system_time;
	*foot = ri.ri_phys_footprint;
	return 0;
}
static double qm_timebase(void) {
	mach_timebase_info_data_t t;
	mach_timebase_info(&t);
	return (double)t.numer / (double)t.denom;
}
static int qm_ppid(int pid) {
	struct proc_bsdshortinfo si;
	if (proc_pidinfo(pid, PROC_PIDT_SHORTBSDINFO, 0, &si, sizeof si) != sizeof si) return -1;
	return (int)si.pbsi_ppid;
}
static int qm_path(int pid, char *buf, int n) {
	return proc_pidpath(pid, buf, (uint32_t)n);
}
static int qm_allpids(int *buf, int n) {
	return proc_listallpids(buf, n * (int)sizeof(int));
}
*/
import "C"

import (
	"time"
	"unsafe"
)

var tbNanos = float64(C.qm_timebase())

// usage returns CPU time and physical footprint of one process.
func usage(pid int) (time.Duration, uint64, bool) {
	var cpu, foot C.uint64_t
	if C.qm_rusage(C.int(pid), &cpu, &foot) != 0 {
		return 0, 0, false
	}
	return time.Duration(float64(cpu) * tbNanos), uint64(foot), true
}

// parents maps every visible pid to its parent pid.
func parents() map[int]int {
	buf := make([]C.int, 8192)
	n := int(C.qm_allpids(&buf[0], C.int(len(buf))))
	m := make(map[int]int, n)
	for i := 0; i < n && i < len(buf); i++ {
		p := int(buf[i])
		if p <= 0 {
			continue
		}
		if pp := int(C.qm_ppid(C.int(p))); pp >= 0 {
			m[p] = pp
		}
	}
	return m
}

// exePath returns the executable path of a process ("" if unknown).
func exePath(pid int) string {
	buf := make([]byte, 4096)
	n := int(C.qm_path(C.int(pid), (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))))
	if n <= 0 {
		return ""
	}
	return string(buf[:n])
}
