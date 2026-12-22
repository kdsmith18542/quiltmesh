//go:build linux

package supervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	llsyscall "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// TestConfinedCommandLimitsFiles runs a child under the inner sandbox only.
func TestConfinedCommandLimitsFiles(t *testing.T) {
	if v, err := llsyscall.LandlockGetABIVersion(); err != nil || v <= 0 {
		t.Skip("Landlock unavailable")
	}
	state, outside := t.TempDir(), t.TempDir()
	mine := filepath.Join(state, "mine")
	secret := filepath.Join(outside, "secret")
	for _, p := range []string{mine, secret} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) error {
		argv, err := ConfinedCommand(Config{Command: []string{"/bin/cat", path}, DaemonStateDir: state})
		if err != nil {
			t.Fatal(err)
		}
		return exec.Command(argv[0], argv[1:]...).Run()
	}
	if err := read(mine); err != nil {
		t.Fatalf("own file: %v", err)
	}
	if err := read(secret); err == nil {
		t.Fatal("the child read a file outside its directories")
	}
}
