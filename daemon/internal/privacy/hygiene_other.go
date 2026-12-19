//go:build !linux && !darwin

package privacy

// DisableCoreDumps is a no-op on platforms without Unix RLIMIT_CORE.
func DisableCoreDumps() error { return nil }
