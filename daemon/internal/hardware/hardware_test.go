package hardware

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseMeminfo(t *testing.T) {
	var p Profile
	parseMeminfo("MemTotal:       65536000 kB\nMemFree:        100 kB\nMemAvailable:   52428800 kB\n", &p)
	if p.RAMTotalBytes != 65536000*1024 || p.RAMAvailableBytes != 52428800*1024 {
		t.Fatalf("parsed memory = %+v", p)
	}
}

func TestDetectReturnsBasics(t *testing.T) {
	p := Detect(filepath.Dir(os.TempDir()))
	if p.CPUCores <= 0 || p.OS == "" || p.Arch == "" || p.DiskFreeBytes == 0 || p.DiskTotalBytes == 0 {
		t.Fatalf("incomplete profile: %+v", p)
	}
	sample := SampleSystem(filepath.Dir(os.TempDir()))
	if sample.DiskTotalBytes == 0 || sample.DiskFreeBytes > sample.DiskTotalBytes {
		t.Fatalf("system sample = %+v", sample)
	}
}
