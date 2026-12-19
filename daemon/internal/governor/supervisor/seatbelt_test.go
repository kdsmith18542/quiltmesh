package supervisor

import (
	"strings"
	"testing"
)

func TestBuildSeatbeltProfile(t *testing.T) {
	profile := BuildSeatbeltProfile(seatbeltPolicy{
		StateDir:       "/Users/test/Library/Application Support/Quiltmesh",
		ExecDirs:       []string{"/Applications/Quiltmesh.app/Contents/MacOS", "/Applications/Quiltmesh.app/Contents/MacOS"},
		ReadOnlyDirs:   []string{"/opt/models"},
		ReadOnlyFiles:  []string{"/Users/test/.config/quiltmesh/governor.json"},
		ReadWriteFiles: []string{"/Users/test/Library/Application Support/Quiltmesh/local-cgroup.procs"},
		LoopbackPorts:  []uint16{8791, 443, 8791},
		GPU:            true,
	})
	for _, want := range []string{
		"(version 1)",
		"(deny default)",
		`(import "system.sb")`,
		`(allow process-exec (subpath "/Applications/Quiltmesh.app/Contents/MacOS"))`,
		`(allow file-read* (subpath "/Users/test/Library/Application Support/Quiltmesh"))`,
		`(allow file-write* (subpath "/Users/test/Library/Application Support/Quiltmesh"))`,
		`(allow file-read* (subpath "/opt/models"))`,
		`(literal "/Users/test/.config/quiltmesh/governor.json")`,
		`(allow file-write* (literal "/Users/test/Library/Application Support/Quiltmesh/local-cgroup.procs"))`,
		`(deny network-outbound (remote ip "localhost:*"))`,
		`(allow network-outbound (remote ip "localhost:443"))`,
		`(allow network-outbound (remote ip "localhost:8791"))`,
		`(allow iokit-open)`,
		`com.apple.MTLCompilerService`,
	} {
		if !strings.Contains(profile, want) {
			t.Errorf("profile missing %q\n%s", want, profile)
		}
	}
	if strings.Count(profile, `(allow process-exec (subpath "/Applications/Quiltmesh.app/Contents/MacOS"))`) != 1 {
		t.Errorf("duplicate exec dir not deduplicated:\n%s", profile)
	}
	if strings.Count(profile, `localhost:8791`) != 1 {
		t.Errorf("duplicate loopback port not deduplicated:\n%s", profile)
	}
	if strings.Contains(profile, `"localhost:0"`) {
		t.Errorf("zero port emitted:\n%s", profile)
	}
	// A profile without GPU must not grant IOKit access.
	noGPU := BuildSeatbeltProfile(seatbeltPolicy{StateDir: "/state", ExecDirs: []string{"/bin"}})
	if strings.Contains(noGPU, "iokit-open") || strings.Contains(noGPU, "MTLCompilerService") {
		t.Errorf("non-GPU profile granted GPU access:\n%s", noGPU)
	}
}
