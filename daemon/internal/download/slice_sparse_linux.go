package download

import (
	"errors"
	"os"
	"syscall"
)

// sparseSupported reports ErrNoSparseFiles if f, just truncated to size and
// not yet written, already takes up that much disk.
func sparseSupported(f *os.File, size int64) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("download: no file system information")
	}
	if int64(st.Blocks)*512 >= size {
		return ErrNoSparseFiles
	}
	return nil
}
