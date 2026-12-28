package watchdog

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

// DefaultStateDir returns the governor-owned state directory, deliberately
// separate from the daemon state directory. Override with
// QUILTMESH_GOVERNOR_STATE_DIR.
func DefaultStateDir() string {
	if v := strings.TrimSpace(os.Getenv("QUILTMESH_GOVERNOR_STATE_DIR")); v != "" {
		return v
	}
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "quiltmesh-governor")
}

// DefaultConfigPath returns <DefaultStateDir>/governor.json.
func DefaultConfigPath() string {
	return filepath.Join(DefaultStateDir(), "governor.json")
}

// ConfigFile is written 0600 by the governor process for daemon clients. It
// never contains the native approval token.
type ConfigFile struct {
	URL string `json:"url"`
	// Pipe is an optional Windows named-pipe path the daemon inside an
	// AppContainer uses for watchdog IPC (loopback TCP is isolated there).
	Pipe      string    `json:"pipe,omitempty"`
	Token     string    `json:"token"`
	PID       int       `json:"pid,omitempty"`
	Version   string    `json:"version,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
}

func randomHex16() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// WriteConfigFile atomically writes the 0600 governor config file in dir.
func WriteConfigFile(dir, url, token, version string) (string, error) {
	return WriteConfigFileWithPipe(dir, url, "", token, version)
}

// WriteConfigFileWithPipe writes the config including an optional Windows
// named-pipe IPC path.
func WriteConfigFileWithPipe(dir, url, pipe, token, version string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	cfg := ConfigFile{
		URL:       url,
		Pipe:      pipe,
		Token:     token,
		PID:       os.Getpid(),
		Version:   version,
		StartedAt: time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	path := filepath.Join(dir, "governor.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return "", err
	}
	if err := securefile.Restrict(tmp); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := securefile.Restrict(path); err != nil {
		return "", err
	}
	return path, nil
}

// ReadConfigFile reads and validates a 0600 governor config file.
func ReadConfigFile(path string) (ConfigFile, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return ConfigFile{}, err
	}
	if !info.Mode().IsRegular() {
		return ConfigFile{}, fmt.Errorf("governor config %s is not a regular file", path)
	}
	if !securefile.Private(path, info) {
		return ConfigFile{}, fmt.Errorf("governor config %s is group/world accessible (want 0600)", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ConfigFile{}, err
	}
	var cfg ConfigFile
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return ConfigFile{}, fmt.Errorf("invalid governor config: %w", err)
	}
	if strings.TrimSpace(cfg.URL) == "" || strings.TrimSpace(cfg.Token) == "" {
		return ConfigFile{}, errors.New("governor config missing url/token")
	}
	return cfg, nil
}
