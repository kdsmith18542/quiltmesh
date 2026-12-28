package hardware

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAMDSysfsSamplerParsesAndAggregatesCards(t *testing.T) {
	root := t.TempDir()
	writeCard := func(name, busy, used, total string) {
		t.Helper()
		dev := filepath.Join(root, name, "device")
		if err := os.MkdirAll(dev, 0o700); err != nil {
			t.Fatal(err)
		}
		for file, value := range map[string]string{
			"gpu_busy_percent": busy, "mem_info_vram_used": used, "mem_info_vram_total": total,
		} {
			if err := os.WriteFile(filepath.Join(dev, file), []byte(value+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeCard("card0", "25", "1048576", "2097152")
	writeCard("card1", "60", "2097152", "4194304")
	// A connector directory and a non-amdgpu card without metrics are skipped.
	if err := os.MkdirAll(filepath.Join(root, "card0-HDMI-A-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "card2", "device"), 0o700); err != nil {
		t.Fatal(err)
	}
	fixed := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	procRoot := t.TempDir()
	s := &AMDSysfsSampler{Root: root, ProcRoot: procRoot, Now: func() time.Time { return fixed }}
	sample, err := s.Sample(context.Background())
	if err != nil || !sample.Available || sample.BusyPct != 60 || sample.VRAMUsedBytes != 3145728 ||
		sample.VRAMTotalBytes != 6291456 || !sample.ProcessesKnown || sample.Source != "amdgpu-sysfs" || !sample.At.Equal(fixed) {
		t.Fatalf("amd sample = %+v err=%v", sample, err)
	}
	if err := writeCardValue(root, "card0", "gpu_busy_percent", "120"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sample(context.Background()); !errors.Is(err, ErrGPUMeteringUnavailable) {
		t.Fatalf("invalid busy metric error = %v", err)
	}
	if _, err := (&AMDSysfsSampler{Root: filepath.Join(root, "missing")}).Sample(context.Background()); !errors.Is(err, ErrGPUMeteringUnavailable) {
		t.Fatalf("missing root error = %v", err)
	}
	if _, err := (&AMDSysfsSampler{Root: t.TempDir()}).Sample(context.Background()); !errors.Is(err, ErrGPUMeteringUnavailable) {
		t.Fatalf("no cards error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Sample(ctx); !errors.Is(err, ErrGPUMeteringUnavailable) {
		t.Fatalf("cancelled sample error = %v", err)
	}
}

func writeCardValue(root, card, file, value string) error {
	dev := filepath.Join(root, card, "device")
	return os.WriteFile(filepath.Join(dev, file), []byte(value), 0o600)
}

type staticSampler struct {
	sample GPUSample
	err    error
}

func (s staticSampler) Sample(context.Context) (GPUSample, error) { return s.sample, s.err }

func TestFallbackGPUSamplerOrderAndUnavailable(t *testing.T) {
	good := GPUSample{Available: true, Source: "second", BusyPct: 10}
	f := &FallbackGPUSampler{Samplers: []GPUSampler{
		staticSampler{err: ErrGPUMeteringUnavailable},
		staticSampler{sample: good},
	}}
	got, err := f.Sample(context.Background())
	if err != nil || got.Source != "second" || got.BusyPct != 10 {
		t.Fatalf("fallback = %+v err=%v", got, err)
	}
	allBad := &FallbackGPUSampler{Samplers: []GPUSampler{
		staticSampler{err: ErrGPUMeteringUnavailable},
		staticSampler{sample: GPUSample{Available: false}},
	}}
	if _, err := allBad.Sample(context.Background()); !errors.Is(err, ErrGPUMeteringUnavailable) {
		t.Fatalf("all-unavailable fallback error = %v", err)
	}
	if Got := DefaultGPUSampler(); Got == nil {
		t.Fatal("default sampler nil")
	}
}

func TestParseAMDGPUFDInfo(t *testing.T) {
	raw := "drm-driver:\tamdgpu\ndrm-pdev:\t0000:03:00.0\ndrm-client-id:\t42\ndrm-resident-vram:\t2 MiB\ndrm-total-vram:\t4 MiB\namd-evicted-vram:\t1 MiB\n"
	info, isAMD, valid := parseAMDGPUFDInfo(raw)
	if !isAMD || !valid || info.ClientID != "42" || info.Pdev != "0000:03:00.0" || info.VRAMBytes != 2<<20 {
		t.Fatalf("parsed = %+v isAMD=%v valid=%v", info, isAMD, valid)
	}
	legacy := "drm-driver: amdgpu\ndrm-client-id: 7\ndrm-memory-vram: 64 KiB\n"
	info, isAMD, valid = parseAMDGPUFDInfo(legacy)
	if !isAMD || !valid || info.VRAMBytes != 64<<10 {
		t.Fatalf("legacy = %+v isAMD=%v valid=%v", info, isAMD, valid)
	}
	totalOnly := "drm-driver: amdgpu\ndrm-client-id: 9\ndrm-total-vram: 10 MiB\namd-evicted-vram: 3 MiB\n"
	info, isAMD, valid = parseAMDGPUFDInfo(totalOnly)
	if !isAMD || !valid || info.VRAMBytes != 7<<20 {
		t.Fatalf("total/evicted = %+v isAMD=%v valid=%v", info, isAMD, valid)
	}
	if _, isAMD, valid := parseAMDGPUFDInfo("drm-driver: i915\ndrm-memory-vram: 1 MiB\n"); isAMD || !valid {
		t.Fatal("non-amdgpu fdinfo treated as amdgpu")
	}
	if _, isAMD, valid := parseAMDGPUFDInfo("drm-driver: amdgpu\ndrm-memory-vram: bogus\n"); !isAMD || valid {
		t.Fatal("malformed amdgpu memory accepted")
	}
}
