//go:build linux

package infer

import (
	"os"
	"testing"
)

func TestMoveProcessToCgroupValidation(t *testing.T) {
	if err := moveProcessToCgroup(os.Getpid(), ""); err != nil {
		t.Fatalf("empty path should be a no-op: %v", err)
	}
	for _, bad := range []string{
		"/tmp/cgroup.procs",
		"/sys/fs/cgroup/../../tmp/cgroup.procs",
		"/sys/fs/cgroup/user.slice/not-procs",
		"relative/cgroup.procs",
	} {
		if err := moveProcessToCgroup(os.Getpid(), bad); err == nil {
			t.Fatalf("accepted invalid cgroup procs path %q", bad)
		}
	}
}
