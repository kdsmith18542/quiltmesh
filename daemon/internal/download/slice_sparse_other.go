//go:build !linux

package download

import "os"

// sparseSupported refuses every file: slices are used on Linux only.
func sparseSupported(*os.File, int64) error { return ErrNoSparseFiles }
