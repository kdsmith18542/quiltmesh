//go:build linux

package supervisor

import (
	"os"
	"path/filepath"
	"strconv"
)

// nvidiaDeviceFiles returns the NVIDIA device files under dev. It asks for
// each by name: a model stage is sandboxed inside the daemon's sandbox, which
// does not let it list /dev.
func nvidiaDeviceFiles(dev string) []string {
	names := []string{"nvidiactl", "nvidia-modeset", "nvidia-uvm", "nvidia-uvm-tools"}
	// One per GPU, numbered by device minor.
	for i := range 256 {
		names = append(names, "nvidia"+strconv.Itoa(i))
	}
	var out []string
	for _, name := range names {
		p := filepath.Join(dev, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			out = append(out, p)
		}
	}
	return out
}
