package hardware

import (
	"os"
	"strings"
	"sync"
	"time"
)

const meteredCacheTTL = 30 * time.Second

// MeteredState is the active connection's metered status. Unknown is kept
// separate from No so a failed or unavailable probe does not silently allow
// sharing over a connection the user pays for by the gigabyte.
type MeteredState string

const (
	MeteredYes     MeteredState = "yes"
	MeteredNo      MeteredState = "no"
	MeteredUnknown MeteredState = "unknown"
)

// Known reports whether the state is a real yes or no reading.
func (s MeteredState) Known() bool { return s == MeteredYes || s == MeteredNo }

// ParseMeteredState parses a strict state token; anything else is unknown.
func ParseMeteredState(raw string) MeteredState {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yes", "1", "true", "metered":
		return MeteredYes
	case "no", "0", "false", "unmetered":
		return MeteredNo
	default:
		return MeteredUnknown
	}
}

var meteredCache struct {
	mu      sync.Mutex
	checked time.Time
	value   MeteredState
}

// DetectMetered reports whether the active internet connection is metered.
// QUILTMESH_METERED=1/0/unknown overrides detection for testing or unusual
// setups. Results are cached briefly because guard polling is frequent.
func DetectMetered() MeteredState {
	if raw, ok := os.LookupEnv("QUILTMESH_METERED"); ok && strings.TrimSpace(raw) != "" {
		return ParseMeteredState(raw)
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
