package supervisor

import (
	"strings"
	"testing"
)

func TestBuildStageSeatbeltProfileDeniesNetworkWritesAndExec(t *testing.T) {
	profile := BuildStageSeatbeltProfile(stageSeatbeltPolicy{
		Executors:     []string{"/Applications/Quiltmesh.app/Contents/MacOS/qm-stage-exec"},
		ReadOnlyDirs:  []string{"/opt/homebrew/Cellar/onnxruntime/1.22.0/lib"},
		ReadOnlyFiles: []string{"/Users/test/Library/Application Support/Quiltmesh/stages/s0.onnx", "/Users/test/Library/Application Support/Quiltmesh/stages/s0.onnx"},
	})
	for _, want := range []string{
		"(version 1)",
		"(deny default)",
		`(allow process-exec (literal "/Applications/Quiltmesh.app/Contents/MacOS/qm-stage-exec"))`,
		`(allow file-read* (subpath "/opt/homebrew/Cellar/onnxruntime/1.22.0/lib"))`,
		`(allow file-read* (literal "/Users/test/Library/Application Support/Quiltmesh/stages/s0.onnx"))`,
		`(allow file-write-data (literal "/dev/null"))`,
	} {
		if !strings.Contains(profile, want) {
			t.Errorf("stage profile missing %q\n%s", want, profile)
		}
	}
	for _, banned := range []string{
		"network",
		"process-fork",
		"file-write*",
		"(subpath \"/Users",
		"/private/tmp",
		"/private/var/folders",
		"iokit-open",
		"mach-lookup",
	} {
		if strings.Contains(profile, banned) {
			t.Errorf("stage profile grants %q:\n%s", banned, profile)
		}
	}
	if n := strings.Count(profile, "process-exec"); n != 1 {
		t.Errorf("stage profile has %d process-exec rules, want 1:\n%s", n, profile)
	}
	gpu := BuildStageSeatbeltProfile(stageSeatbeltPolicy{Executors: []string{"/x/qm-stage-exec"}, GPU: true})
	if !strings.Contains(gpu, "(allow iokit-open)") || !strings.Contains(gpu, "MTLCompilerService") {
		t.Errorf("GPU stage profile missing accelerator access:\n%s", gpu)
	}
	if strings.Contains(gpu, "network") || strings.Contains(gpu, "file-write*") || strings.Contains(gpu, "process-fork") {
		t.Errorf("GPU stage profile weakened network/write/fork denial:\n%s", gpu)
	}
}
