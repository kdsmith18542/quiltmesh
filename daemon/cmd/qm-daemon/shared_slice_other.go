//go:build !linux && !windows

package main

import "io/fs"

// allocatedBytes counts a file in full on systems without sparse slices.
func allocatedBytes(_ string, info fs.FileInfo) uint64 { return uint64(info.Size()) }
