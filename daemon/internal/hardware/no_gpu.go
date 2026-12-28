package hardware

import (
	"os"
	"path/filepath"
)

// NoGPU reports whether this PC surely has no graphics device a model could
// run on. It is false when that is unknown.
func NoGPU() bool {
	if _, _, ok := HostGPUFromEnv(); ok {
		return false
	}
	return noGPUPlatform()
}

func noGPUUnder(root string) bool {
	if _, err := os.Stat(filepath.Join(root, "sys/class")); err != nil {
		return false
	}
	for _, pattern := range []string{"sys/class/drm/renderD*", "dev/dri/renderD*", "dev/nvidia*"} {
		if found, err := filepath.Glob(filepath.Join(root, pattern)); err != nil || len(found) > 0 {
			return false
		}
	}
	return true
}
