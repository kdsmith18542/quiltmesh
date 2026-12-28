package watchdog

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

// LoadOrCreateToken loads a 0600 token file (failing closed on group/world
// permissions or an empty token) or creates a fresh 64-hex-character token
// with O_EXCL/0600. If explicitPath is empty, <dir>/<name> is used.
func LoadOrCreateToken(dir, name, explicitPath string) (string, error) {
	path := strings.TrimSpace(explicitPath)
	if path == "" {
		if dir == "" {
			return "", errors.New("watchdog: empty token directory")
		}
		path = filepath.Join(dir, name)
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		info, statErr := os.Lstat(path)
		if statErr != nil {
			return "", statErr
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("token file %s is not a regular file", path)
		}
		if !securefile.Private(path, info) {
			return "", fmt.Errorf("token file %s is group/world accessible (want 0600)", path)
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", fmt.Errorf("token file %s is empty", path)
		}
		return tok, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", err
		}
	}
	return writeNewToken(path)
}

// RandomToken returns a fresh 256-bit random token encoded as 64 hex chars.
func RandomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func writeNewToken(path string) (string, error) {
	tok, err := RandomToken()
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if err := securefile.Restrict(path); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if _, err := f.WriteString(tok + "\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return tok, nil
}
