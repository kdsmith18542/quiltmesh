//go:build windows

package main

import (
	"io/fs"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileStandardInfo is FILE_STANDARD_INFO (winbase.h).
type fileStandardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  bool
	Directory      bool
}

// allocatedBytes is the disk a file takes up, which for a sparse file is less
// than its logical size.
func allocatedBytes(path string, info fs.FileInfo) uint64 {
	f, err := os.Open(path)
	if err != nil {
		return uint64(info.Size())
	}
	defer f.Close()
	var std fileStandardInfo
	if err := windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&std)), uint32(unsafe.Sizeof(std))); err != nil || std.AllocationSize < 0 {
		return uint64(info.Size())
	}
	return uint64(std.AllocationSize)
}
