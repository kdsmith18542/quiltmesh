//go:build windows

package hardware

import (
	"syscall"
	"time"
	"unsafe"
)

type lastInputInfo struct {
	Size uint32
	Time uint32
}

var (
	user32               = syscall.NewLazyDLL("user32.dll")
	procGetLastInputInfo = user32.NewProc("GetLastInputInfo")
	procGetTickCount     = kernel32.NewProc("GetTickCount")
)

func idleFor() (time.Duration, bool) {
	var li lastInputInfo
	li.Size = uint32(unsafe.Sizeof(li))
	r1, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&li)))
	if r1 == 0 {
		return 0, false
	}
	ticks, _, _ := procGetTickCount.Call()
	now := uint32(ticks)
	idleMs := now - li.Time
	return time.Duration(idleMs) * time.Millisecond, true
}
