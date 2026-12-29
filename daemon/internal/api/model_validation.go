package api

import (
	"os"
	"time"
)

type modelCheck struct {
	size    int64
	modTime time.Time
	err     error
}

// validateLocalModel caches the GGUF validation verdict by path, size and
// modification time. A local chat or embedding request must not re-read a
// multi-gigabyte model header on every call; a changed file is checked again.
func (s *Server) validateLocalModel(path string) error {
	info, statErr := os.Stat(path)
	if statErr != nil {
		// Let the validator report the missing/unreadable file (and keep
		// injected test validators working for paths that do not exist).
		return s.validateModel(path)
	}
	s.validationMu.Lock()
	if check, ok := s.modelChecks[path]; ok && check.size == info.Size() && check.modTime.Equal(info.ModTime()) {
		s.validationMu.Unlock()
		return check.err
	}
	s.validationMu.Unlock()

	err := s.validateModel(path)
	s.validationMu.Lock()
	if s.modelChecks == nil {
		s.modelChecks = map[string]modelCheck{}
	}
	if len(s.modelChecks) >= 64 {
		clear(s.modelChecks)
	}
	s.modelChecks[path] = modelCheck{size: info.Size(), modTime: info.ModTime(), err: err}
	s.validationMu.Unlock()
	return err
}
