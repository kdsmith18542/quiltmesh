//go:build !linux && !windows && !darwin

package stageexec

// launchHelper refuses to run the stage helper on platforms without a stage
// sandbox implementation (fail closed).
func (s *Stage) launchHelper() (*launchedHelper, error) { return nil, ErrExecutor }
