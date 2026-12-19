//go:build linux

package infer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// moveProcessToCgroup places pid into the supervisor-provided Local-inference
// executor cgroup. The path is validated to be a cgroup v2 procs file under
// /sys/fs/cgroup so a tampered path cannot redirect writes elsewhere.
func moveProcessToCgroup(pid int, procsPath string) error {
	if procsPath == "" {
		return nil
	}
	clean := filepath.Clean(procsPath)
	if !filepath.IsAbs(clean) || !strings.HasPrefix(clean, "/sys/fs/cgroup/") || filepath.Base(clean) != "cgroup.procs" {
		return fmt.Errorf("invalid local executor cgroup procs path %q", procsPath)
	}
	f, err := os.OpenFile(clean, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := fmt.Fprintf(f, "%d\n", pid); err != nil {
		return err
	}
	return nil
}
