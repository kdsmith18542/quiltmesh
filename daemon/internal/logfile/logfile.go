// Package logfile keeps a small, size-capped daemon log on disk so problems
// on installed machines (where the app discards daemon output) can be read
// afterwards. The log holds the daemon's own metadata messages only; prompt
// and output content never goes through the standard logger.
package logfile

import (
	"fmt"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
)

// DefaultMaxBytes caps the live file; one rotated copy is kept beside it.
const DefaultMaxBytes = 5 << 20

// Setup mirrors the standard logger to <stateDir>/logs/<name>, or to the path
// in override unless that is "off". The packaged app discards the output of
// its programs, so without this they keep no log at all. Failure to open the
// file is not fatal: logging continues on stderr. The returned function closes
// the file and is nil without one.
func Setup(program, stateDir, name, override string) func() {
	path := override
	if path == "off" || (path == "" && stateDir == "") {
		return nil
	}
	if path == "" {
		path = filepath.Join(stateDir, "logs", name)
	}
	w, err := Open(path, DefaultMaxBytes)
	if err != nil {
		log.Printf("log file unavailable: %v", err)
		return nil
	}
	log.SetOutput(io.MultiWriter(os.Stderr, w))
	log.Printf("%s starting", program)
	return func() { _ = w.Close() }
}

// Writer appends to path and rotates it to path+".1" once it passes max
// bytes. It is safe for concurrent use.
type Writer struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

// Open creates the directory (0700) and opens path for appending (0600).
func Open(path string, max int64) (*Writer, error) {
	if path == "" {
		return nil, fmt.Errorf("logfile: empty path")
	}
	if max <= 0 {
		max = DefaultMaxBytes
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	w := &Writer{path: path, max: max}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Writer) openLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if err := securefile.Restrict(w.path); err != nil {
		_ = f.Close()
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	w.f, w.size = f, st.Size()
	return nil
}

func (w *Writer) rotateLocked() error {
	if w.f != nil {
		w.f.Close()
		w.f = nil
	}
	old := w.path + ".1"
	_ = os.Remove(old) // Windows rename does not replace an existing file
	if err := os.Rename(w.path, old); err != nil && !os.IsNotExist(err) {
		return err
	}
	return w.openLocked()
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	if w.size > 0 && w.size+int64(len(p)) > w.max {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// Close closes the file; later writes reopen it.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}
