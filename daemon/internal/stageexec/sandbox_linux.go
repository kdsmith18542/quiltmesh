//go:build linux

package stageexec

// helperSandboxArgs returns the flags that make qm-stage-exec confine itself
// to read-only access for its stage files, ONNX Runtime library and system
// runtime, with no network, writes or child process execution.
func (s *Stage) helperSandboxArgs() ([]string, error) {
	dirs, files, executor, err := s.sandboxPaths()
	if err != nil {
		return nil, err
	}
	if executor != "" {
		files = append(files, executor)
	}
	args := []string{"-sandbox"}
	for _, d := range dirs {
		args = append(args, "-sandbox-ro-dir", d)
	}
	for _, f := range files {
		args = append(args, "-sandbox-ro-file", f)
	}
	switch s.cfg.ExecutionProvider {
	case ProviderCUDA, ProviderTensorRT, ProviderOpenVINO:
		// Accelerator provider libraries open host GPU device nodes; keep
		// the device allowlist gated on the explicitly requested provider.
		args = append(args, "-sandbox-gpu")
	}
	return args, nil
}

func (s *Stage) launchHelper() (*launchedHelper, error) {
	sandboxArgs, err := s.helperSandboxArgs()
	if err != nil {
		return nil, ErrInvalidConfig
	}
	args := append([]string(nil), sandboxArgs...)
	if s.cfg.OnnxRuntimePath != "" {
		args = append(args, "-onnxruntime", s.cfg.OnnxRuntimePath)
	}
	return s.startExecHelper(args)
}
