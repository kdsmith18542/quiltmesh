//go:build linux

package supervisor

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A model stage is sandboxed inside the daemon's sandbox, which lets it open
// the files under /dev it needs but not list /dev.
func TestNvidiaDeviceFilesWithoutListingDev(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list any directory")
	}
	dev := t.TempDir()
	var want []string
	for _, name := range []string{"nvidiactl", "nvidia-modeset", "nvidia-uvm", "nvidia-uvm-tools", "nvidia0", "nvidia11"} {
		p := filepath.Join(dev, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		want = append(want, p)
	}
	if err := os.Mkdir(filepath.Join(dev, "nvidia-caps"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dev, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dev, 0o700) })

	got := nvidiaDeviceFiles(dev)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("device files = %v, want %v", got, want)
	}
}
