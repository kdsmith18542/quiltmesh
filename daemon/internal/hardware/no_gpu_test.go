package hardware

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNoGPUUnder(t *testing.T) {
	root := t.TempDir()
	if noGPUUnder(root) {
		t.Error("no GPU reported without a readable /sys")
	}
	add := func(p string) string {
		p = filepath.Join(root, p)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	add("sys/class/drm/card0") // a display without a render device
	if !noGPUUnder(root) {
		t.Error("a PC without a render device counts as having a GPU")
	}
	for _, p := range []string{"sys/class/drm/renderD128", "dev/dri/renderD128", "dev/nvidiactl"} {
		dir := add(p)
		if noGPUUnder(root) {
			t.Errorf("%s not seen", p)
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
	}
}
