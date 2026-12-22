package hardware

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEffectiveCPUsTakesTightestQuota(t *testing.T) {
	root := t.TempDir()
	write := func(rel, v string) {
		dir := filepath.Join(root, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cpu.max"), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("", "max 100000")
	write("docker", "1100000 100000") // a container limited to 11 CPUs
	write("docker/abc", "max 100000")
	if got := effectiveCPUs(32, root, "0::/docker/abc\n"); got != 11 {
		t.Fatalf("container quota: got %v, want 11", got)
	}
	if got := effectiveCPUs(8, root, "0::/docker/abc\n"); got != 8 {
		t.Fatalf("affinity below quota: got %v, want 8", got)
	}
	if got := effectiveCPUs(32, root, "0::/\n"); got != 32 {
		t.Fatalf("no quota at root: got %v, want 32", got)
	}
	if got := effectiveCPUs(32, root, "12:cpu:/x\n"); got != 32 {
		t.Fatalf("cgroup v1 only: got %v, want 32", got)
	}
	write("half", "50000 100000")
	if got := effectiveCPUs(4, root, "0::/half"); got != 0.5 {
		t.Fatalf("half a CPU: got %v, want 0.5", got)
	}
}

func TestEffectiveCPUsHere(t *testing.T) {
	if n := EffectiveCPUs(); n <= 0 {
		t.Fatalf("EffectiveCPUs() = %v", n)
	}
}
