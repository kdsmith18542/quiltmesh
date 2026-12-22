//go:build !linux

package supervisor

import "errors"

// ConfinedCommand is implemented on Linux only.
func ConfinedCommand(Config) ([]string, error) {
	return nil, errors.New("supervisor: confined commands need Linux")
}
