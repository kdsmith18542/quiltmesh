//go:build windows

package hardware

func defaultGPUSampler() GPUSampler {
	return &WindowsGPUSampler{}
}
