package hardware

import (
	"encoding/binary"
	"strings"
)

// displayAdapter is one display adapter as the OS driver registry lists it.
type displayAdapter struct {
	Name        string
	MemoryBytes uint64
}

// pickAdapter returns the adapter with the most dedicated memory, skipping
// software and remote-desktop adapters that have no usable VRAM.
func pickAdapter(adapters []displayAdapter) (string, float64) {
	best := displayAdapter{}
	for _, a := range adapters {
		name := strings.TrimSpace(a.Name)
		lower := strings.ToLower(name)
		if name == "" || a.MemoryBytes == 0 ||
			strings.Contains(lower, "basic display") ||
			strings.Contains(lower, "basic render") ||
			strings.Contains(lower, "remote display") ||
			strings.Contains(lower, "remote desktop") {
			continue
		}
		if a.MemoryBytes > best.MemoryBytes {
			best = displayAdapter{Name: name, MemoryBytes: a.MemoryBytes}
		}
	}
	if best.Name == "" {
		return "", 0
	}
	return best.Name, float64(best.MemoryBytes) / (1 << 30)
}

// memoryFromBinary decodes a little-endian 4- or 8-byte registry memory size.
func memoryFromBinary(raw []byte) uint64 {
	switch {
	case len(raw) >= 8:
		return binary.LittleEndian.Uint64(raw[:8])
	case len(raw) >= 4:
		return uint64(binary.LittleEndian.Uint32(raw[:4]))
	}
	return 0
}
