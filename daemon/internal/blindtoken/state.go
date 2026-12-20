package blindtoken

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

const (
	stateVersion      = 0
	maxStateFileBytes = 8 << 20
)

func ensureStateDir(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if dir != "." && dir != string(filepath.Separator) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("blindtoken: invalid state directory")
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func readPrivateState(path string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 ||
		!securefile.Private(path, info) || info.Size() <= 0 || info.Size() > maxStateFileBytes {
		return nil, false, errors.New("blindtoken: invalid state file")
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 || len(raw) > maxStateFileBytes {
		return nil, false, errors.New("blindtoken: invalid state file")
	}
	return raw, true, nil
}

func writePrivateState(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(raw) == 0 || len(raw) > maxStateFileBytes {
		return errors.New("blindtoken: state too large")
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(path, 0o600)
}

func decodeStateDigest(s string) ([32]byte, error) {
	var out [32]byte
	if len(s) != 64 {
		return out, errors.New("blindtoken: invalid state digest")
	}
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != 32 {
		return out, errors.New("blindtoken: invalid state digest")
	}
	copy(out[:], raw)
	return out, nil
}

func encodeStateDigest(d [32]byte) string { return hex.EncodeToString(d[:]) }
