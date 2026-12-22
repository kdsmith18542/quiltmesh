//go:build !linux && !windows && !darwin

package main

import "fmt"

func applyStageHelperSandbox(enabled, _ bool, _, _ []string) error {
	if !enabled {
		return nil
	}
	return fmt.Errorf("stage sandbox unavailable")
}
