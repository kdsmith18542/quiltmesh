//go:build !linux && !windows

package download

import "os"

// markSparse is a no-op on systems without sparse-file support.
func markSparse(*os.File) error { return nil }

// sparseSupported refuses every file: slices are used on Linux and Windows only.
func sparseSupported(*os.File, int64) error { return ErrNoSparseFiles }
