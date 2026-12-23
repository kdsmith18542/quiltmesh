//go:build !linux

package main

import "io/fs"

// allocatedBytes counts a file in full. Slices are used on Linux only.
func allocatedBytes(info fs.FileInfo) uint64 { return uint64(info.Size()) }
