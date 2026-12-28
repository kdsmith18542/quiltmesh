package securefile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// DamagedSuffix is added to the name of a file that SetAsideIfDamaged moves.
const DamagedSuffix = ".damaged"

// Write replaces path with raw, readable by its owner only. The bytes reach
// the disk before the old file is replaced, so a power cut leaves either the
// old or the new file.
func Write(path string, raw []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	err = Restrict(tmp.Name())
	if err == nil {
		_, err = tmp.Write(raw)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// SetAsideIfDamaged renames a private JSON file whose content is not JSON at
// all, as after a power cut or a disk fault, and reports whether it did. A
// readable file with unexpected values is left for its owner to judge.
func SetAsideIfDamaged(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || !Private(path, info) {
		return false, nil // the owner refuses these
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if json.Valid(raw) {
		return false, nil
	}
	return true, os.Rename(path, path+DamagedSuffix)
}
