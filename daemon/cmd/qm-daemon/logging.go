package main

import (
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/logfile"
)

// setupLogFile mirrors the standard logger to a size-capped file in the state
// directory. The packaged app discards daemon output, so without this an
// installed daemon keeps no log at all. Failure to open the file is not
// fatal: logging continues on stderr.
func setupLogFile(stateDir, flagValue string) func() {
	path := flagValue
	if path == "off" {
		return nil
	}
	if path == "" {
		if stateDir == "" {
			return nil
		}
		path = filepath.Join(stateDir, "logs", "daemon.log")
	}
	w, err := logfile.Open(path, logfile.DefaultMaxBytes)
	if err != nil {
		log.Printf("daemon log file unavailable: %v", err)
		return nil
	}
	log.SetOutput(io.MultiWriter(os.Stderr, w))
	log.Printf("qm-daemon %s starting", version)
	return func() { _ = w.Close() }
}
