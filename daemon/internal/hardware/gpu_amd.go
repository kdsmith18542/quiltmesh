package hardware

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// AMDSysfsSampler reads aggregate GPU busy percent and VRAM usage from the
// Linux amdgpu sysfs interface (/sys/class/drm/card*/device). It intentionally
// reports ProcessesKnown=false because sysfs does not provide portable
// per-process attribution; the resource monitor therefore fails closed for
// active GPU donation on AMD hosts rather than overstating enforcement.
type AMDSysfsSampler struct {
	Root string
	Now  func() time.Time
}

func readSysfsUint(path string, max uint64) (uint64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(string(raw))
	text = strings.TrimSuffix(text, "%")
	v, err := strconv.ParseUint(strings.TrimSpace(text), 10, 64)
	if err != nil || v > max {
		return 0, errors.New("invalid sysfs value")
	}
	return v, nil
}

func (s *AMDSysfsSampler) Sample(ctx context.Context) (GPUSample, error) {
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	root := s.Root
	if root == "" {
		root = "/sys/class/drm"
	}
	sample := GPUSample{At: nowFn(), Source: "amdgpu-sysfs", Approximate: true}
	if err := ctx.Err(); err != nil {
		return sample, fmt.Errorf("%w: %v", ErrGPUMeteringUnavailable, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return sample, fmt.Errorf("%w: %v", ErrGPUMeteringUnavailable, err)
	}
	var maxBusy float64
	var usedTotal, vramTotal uint64
	cards := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "card") || strings.Contains(name, "-") {
			continue
		}
		dev := filepath.Join(root, name, "device")
		busyPath := filepath.Join(dev, "gpu_busy_percent")
		if _, err := os.Stat(busyPath); err != nil {
			continue // non-amdgpu DRM card or missing metrics
		}
		busy, err := readSysfsUint(busyPath, 100)
		if err != nil {
			return sample, fmt.Errorf("%w: invalid amdgpu busy metric", ErrGPUMeteringUnavailable)
		}
		used, err := readSysfsUint(filepath.Join(dev, "mem_info_vram_used"), math.MaxUint64)
		if err != nil {
			return sample, fmt.Errorf("%w: invalid amdgpu vram metric", ErrGPUMeteringUnavailable)
		}
		total, err := readSysfsUint(filepath.Join(dev, "mem_info_vram_total"), math.MaxUint64)
		if err != nil {
			return sample, fmt.Errorf("%w: invalid amdgpu vram metric", ErrGPUMeteringUnavailable)
		}
		if used > total {
			return sample, fmt.Errorf("%w: amdgpu vram used exceeds total", ErrGPUMeteringUnavailable)
		}
		if float64(busy) > maxBusy {
			maxBusy = float64(busy)
		}
		sum, ok := bytesAdd(usedTotal, used)
		if !ok {
			return sample, fmt.Errorf("%w: amdgpu vram overflow", ErrGPUMeteringUnavailable)
		}
		usedTotal = sum
		sum, ok = bytesAdd(vramTotal, total)
		if !ok {
			return sample, fmt.Errorf("%w: amdgpu vram overflow", ErrGPUMeteringUnavailable)
		}
		vramTotal = sum
		cards++
	}
	if cards == 0 {
		return sample, fmt.Errorf("%w: no amdgpu sysfs cards found", ErrGPUMeteringUnavailable)
	}
	sample.Available = true
	sample.BusyPct = maxBusy
	sample.VRAMUsedBytes = usedTotal
	sample.VRAMTotalBytes = vramTotal
	sample.ProcessesKnown = false
	return sample, nil
}

// FallbackGPUSampler tries samplers in order and returns the first available
// measurement. If all fail it returns ErrGPUMeteringUnavailable.
type FallbackGPUSampler struct {
	Samplers []GPUSampler
}

func (f *FallbackGPUSampler) Sample(ctx context.Context) (GPUSample, error) {
	var lastErr error
	for _, s := range f.Samplers {
		if s == nil {
			continue
		}
		sample, err := s.Sample(ctx)
		if err == nil && sample.Available {
			return sample, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return GPUSample{At: time.Now(), Available: false}, fmt.Errorf("%w: no supported GPU sampler (%v)", ErrGPUMeteringUnavailable, lastErr)
	}
	return GPUSample{At: time.Now(), Available: false}, fmt.Errorf("%w: no supported GPU sampler", ErrGPUMeteringUnavailable)
}
