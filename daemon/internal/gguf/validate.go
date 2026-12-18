package gguf

import (
	"os"
	"path/filepath"
)

// ValidateFile checks the strict GGUF header (and therefore the file size /
// layout) before an executor is allowed to open a downloaded model.
func ValidateFile(path string) error {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	_, err = Parse(f, uint64(st.Size()))
	return err
}
