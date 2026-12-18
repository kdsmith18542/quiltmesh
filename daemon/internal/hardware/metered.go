package hardware

import (
	"os"
	"strings"
	"sync"
	"time"
)

const meteredCacheTTL = 30 * time.Second

var meteredCache struct {
	mu      sync.Mutex
	checked time.Time
	value   bool
}

// IsMetered reports whether the active internet connection is metered.
// QUILTMESH_METERED=1/0 overrides detection for testing or unusual setups.
// Detection is best-effort: unknown/unsupported platforms return false.
// Results are cached briefly because guard polling is frequent.
func IsMetered() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("QUILTMESH_METERED"))) {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	}
	meteredCache.mu.Lock()
	defer meteredCache.mu.Unlock()
	now := time.Now()
	if !meteredCache.checked.IsZero() && now.Sub(meteredCache.checked) < meteredCacheTTL {
		return meteredCache.value
	}
	meteredCache.value = detectMetered()
	meteredCache.checked = now
	return meteredCache.value
}
