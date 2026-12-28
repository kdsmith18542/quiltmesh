//go:build windows

package download

import (
	"errors"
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

// markSparse marks a new file sparse before it is extended, so unwritten
// ranges stay holes and do not take disk space.
func markSparse(f *os.File) error {
	var returned uint32
	err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &returned, nil)
	if err != nil {
		return ErrNoSparseFiles
	}
	return nil
}

// sparseSupported reports ErrNoSparseFiles if f, just truncated to size and
// not yet written, already takes up that much disk. It also accepts files
// marked sparse before reaching this check.
func sparseSupported(f *os.File, size int64) error {
	var info fileStandardInfo
	err := windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	if err != nil {
		return errors.New("download: no file system information")
	}
	if info.AllocationSize >= size {
		return ErrNoSparseFiles
	}
	return nil
}
