package privacy

import "runtime"

// Zero overwrites a byte slice with zeros and keeps it alive until the wipe
// completes. It is best-effort: Go strings, copied values, swaps and compiler
// optimizations may retain other copies (08 §6 honest limitation).
func Zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
	runtime.KeepAlive(b)
}

// ZeroUint64 overwrites a numeric buffer with zeros (best effort).
func ZeroUint64(v []uint64) {
	for i := range v {
		v[i] = 0
	}
	runtime.KeepAlive(v)
}
