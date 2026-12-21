package watchdog

import (
	"os"
	"runtime"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

// assertPrivateFile checks a governor file is owner-only: mode 0600 on Unix,
// and on Windows (which has no mode bits) a DACL with no broad principals.
func assertPrivateFile(t *testing.T, path, what string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if runtime.GOOS == "windows" {
		if !securefile.Private(path, info) {
			t.Fatalf("%s is readable by broad principals", what)
		}
		return
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode = %o, want 0600", what, info.Mode().Perm())
	}
}
