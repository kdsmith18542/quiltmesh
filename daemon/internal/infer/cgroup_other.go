//go:build !linux

package infer

import "fmt"

func moveProcessToCgroup(_ int, procsPath string) error {
	if procsPath == "" {
		return nil
	}
	return fmt.Errorf("local executor cgroup is not supported on this platform")
}
