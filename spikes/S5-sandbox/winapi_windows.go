//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// isProcessInJob wraps kernel32!IsProcessInJob (job 0 = any job).
func isProcessInJob(p, job windows.Handle) (bool, error) {
	var res int32
	r, _, e := procIsProcessInJob.Call(uintptr(p), uintptr(job), uintptr(unsafe.Pointer(&res)))
	if r == 0 {
		return false, e
	}
	return res != 0, nil
}

// jobAccounting mirrors JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

const jobObjectBasicAccountingInformation = 1
