//go:build !windows

package hardware

func defaultGPUSampler() GPUSampler {
	return &FallbackGPUSampler{Samplers: []GPUSampler{&NVIDIASampler{}, &AMDSysfsSampler{}}}
}
