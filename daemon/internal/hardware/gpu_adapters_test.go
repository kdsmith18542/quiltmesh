package hardware

import (
	"math"
	"testing"
)

func TestPickAdapterPrefersLargestRealGPU(t *testing.T) {
	name, vram := pickAdapter([]displayAdapter{
		{Name: "Microsoft Basic Display Adapter", MemoryBytes: 8 << 30},
		{Name: "Intel(R) UHD Graphics 630", MemoryBytes: 128 << 20},
		{Name: "NVIDIA GeForce GTX 1050 Ti", MemoryBytes: 4 << 30},
		{Name: "Microsoft Remote Display Adapter", MemoryBytes: 16 << 30},
		{Name: "", MemoryBytes: 32 << 30},
	})
	if name != "NVIDIA GeForce GTX 1050 Ti" || math.Abs(vram-4) > 1e-9 {
		t.Fatalf("picked %q %.2f GB", name, vram)
	}
}

func TestPickAdapterNone(t *testing.T) {
	if name, vram := pickAdapter([]displayAdapter{{Name: "AMD Radeon", MemoryBytes: 0}}); name != "" || vram != 0 {
		t.Fatalf("picked %q %.2f", name, vram)
	}
}

func TestMemoryFromBinary(t *testing.T) {
	if got := memoryFromBinary([]byte{0, 0, 0, 0, 1, 0, 0, 0}); got != 4<<30 {
		t.Fatalf("qword = %d", got)
	}
	if got := memoryFromBinary([]byte{0, 0, 0, 0x80}); got != 2<<30 {
		t.Fatalf("dword = %d", got)
	}
	if got := memoryFromBinary([]byte{1, 2}); got != 0 {
		t.Fatalf("short = %d", got)
	}
}

func TestHostGPUEnvRoundTrip(t *testing.T) {
	env := HostGPUEnv("NVIDIA GeForce GTX 1050 Ti", 4)
	if len(env) != 2 {
		t.Fatalf("env = %v", env)
	}
	t.Setenv(EnvHostGPU, "NVIDIA GeForce GTX 1050 Ti")
	t.Setenv(EnvHostVRAMMiB, "4096")
	name, vram, ok := HostGPUFromEnv()
	if !ok || name != "NVIDIA GeForce GTX 1050 Ti" || vram != 4 {
		t.Fatalf("from env = %q %.2f %v", name, vram, ok)
	}
	if HostGPUEnv("", 4) != nil || HostGPUEnv("x", 0) != nil {
		t.Fatal("empty GPU should give no env")
	}
	t.Setenv(EnvHostVRAMMiB, "lots")
	if _, _, ok := HostGPUFromEnv(); ok {
		t.Fatal("bad VRAM accepted")
	}
}
