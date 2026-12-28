//go:build windows

package supervisor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

// TestWindowsMeteredInsideAppContainer shows whether the daemon's own probe
// works inside the AppContainer. It accepts a matching yes/no answer or the
// explicit unknown state, but never a wrong known value.
func TestWindowsMeteredInsideAppContainer(t *testing.T) {
	outside := hardware.DetectMetered()
	cfg := helperConfig(t, "metered")
	if err := os.MkdirAll(cfg.DaemonStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	cfg.Stdout, cfg.Stderr = &stdout, &stderr
	h, err := Start(cfg)
	if err != nil {
		t.Fatalf("Start: %v stderr=%s", err, stderr.String())
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		h.Stop(2 * time.Second)
		t.Fatalf("metered helper timed out; report=%s stderr=%s", h.Report().Summary(), stderr.String())
	}
	if iso, ok := h.Report().LayerStatusOf("isolation"); !ok || iso.Status != StatusEnforced {
		t.Fatalf("metered probe did not run inside the AppContainer: isolation=%+v report=%s stderr=%s", iso, h.Report().Summary(), stderr.String())
	}
	raw, err := os.ReadFile(filepath.Join(cfg.DaemonStateDir, "metered.txt"))
	if err != nil {
		t.Fatalf("helper did not write metered state: %v stderr=%s", err, stderr.String())
	}
	inside := hardware.ParseMeteredState(string(raw))
	if !inside.Known() && inside != hardware.MeteredUnknown {
		t.Fatalf("inside state = %q", inside)
	}
	t.Logf("metered inside AppContainer = %s (outside = %s)", inside, outside)
	if inside != hardware.MeteredUnknown && inside != outside {
		t.Fatalf("inside = %s, outside = %s", inside, outside)
	}
}
