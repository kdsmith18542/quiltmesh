package supervisor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

func normalizeConfig(cfg Config) (Config, error) {
	if len(cfg.Command) == 0 || strings.TrimSpace(cfg.Command[0]) == "" {
		return Config{}, errors.New("supervisor: empty command")
	}
	if cfg.DaemonStateDir == "" {
		return Config{}, errors.New("supervisor: missing daemon state dir")
	}
	abs, err := filepath.Abs(cfg.DaemonStateDir)
	if err == nil {
		cfg.DaemonStateDir = abs
	}
	if cfg.InnerBinary == "" {
		exe, err := os.Executable()
		if err != nil {
			return Config{}, err
		}
		cfg.InnerBinary = exe
	}
	if abs, err := filepath.Abs(cfg.InnerBinary); err == nil {
		cfg.InnerBinary = abs
	}
	if !filepath.IsAbs(cfg.Command[0]) {
		if p, err := exec.LookPath(cfg.Command[0]); err == nil {
			cfg.Command[0] = p
		}
	}
	if abs, err := filepath.Abs(cfg.Command[0]); err == nil {
		cfg.Command[0] = abs
	}
	if cfg.Env == nil {
		cfg.Env = os.Environ()
	}
	if cfg.MemoryBytes == 0 && cfg.MemoryMiB > 0 {
		cfg.MemoryBytes = cfg.MemoryMiB << 20
	}
	if cfg.MemoryMiB == 0 && cfg.MemoryBytes > 0 {
		cfg.MemoryMiB = cfg.MemoryBytes >> 20
	}
	// Make sure binary directories and the governor config file are readable.
	ro := map[string]bool{}
	for _, d := range cfg.ExtraReadOnly {
		if d = strings.TrimSpace(d); d != "" {
			if abs, err := filepath.Abs(d); err == nil {
				d = abs
			}
			ro[d] = true
		}
	}
	ro[filepath.Dir(cfg.Command[0])] = true
	ro[filepath.Dir(cfg.InnerBinary)] = true
	cfg.ExtraReadOnly = cfg.ExtraReadOnly[:0]
	for d := range ro {
		cfg.ExtraReadOnly = append(cfg.ExtraReadOnly, d)
	}
	exec := map[string]bool{
		filepath.Dir(cfg.Command[0]):  true,
		filepath.Dir(cfg.InnerBinary): true,
	}
	for _, d := range cfg.ExecDirs {
		if d = strings.TrimSpace(d); d != "" {
			if abs, err := filepath.Abs(d); err == nil {
				d = abs
			}
			exec[d] = true
		}
	}
	cfg.ExecDirs = cfg.ExecDirs[:0]
	for d := range exec {
		cfg.ExecDirs = append(cfg.ExecDirs, d)
	}
	sort.Strings(cfg.ExecDirs)
	return cfg, nil
}

func envValueWith(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}
