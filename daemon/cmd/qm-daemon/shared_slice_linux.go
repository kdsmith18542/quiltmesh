package main

import (
	"io/fs"
	"syscall"
)

// allocatedBytes is the disk a file takes up, which for a sparse file is less
// than its size.
func allocatedBytes(_ string, info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Blocks) * 512
	}
	return uint64(info.Size())
}
