//go:build !linux

package stageexec

func (s *Stage) helperSandboxArgs() ([]string, error) { return nil, nil }
