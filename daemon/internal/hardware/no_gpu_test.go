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

func TestHasRealAdapterIgnoresBasicDisplay(t *testing.T) {
	if hasRealAdapter(nil) ||
		hasRealAdapter([]displayAdapter{{Name: "Microsoft Basic Display Adapter", MemoryBytes: 8 << 30}}) ||
		hasRealAdapter([]displayAdapter{{Name: "Microsoft Hyper-V Video", MemoryBytes: 0}}) {
		t.Fatal("basic or virtual display adapter counted as a GPU")
	}
	if !hasRealAdapter([]displayAdapter{{Name: "NVIDIA GeForce GTX 1050 Ti", MemoryBytes: 4 << 30}}) {
		t.Fatal("real GPU not counted")
	}
	if !hasRealAdapter([]displayAdapter{{Name: "Intel(R) UHD Graphics 630", MemoryBytes: 0}}) {
		t.Fatal("real adapter with unknown memory not counted")
	}
}
