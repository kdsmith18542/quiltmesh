package watchdog

import (
	"os"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
)

// Pin machine totals so the 10%-of-machine memory ceiling does not depend on
// the test host's RAM or GPU.
func TestMain(m *testing.M) {
	restore := governor.OverrideMachineMemory(governor.MachineMemory{RAMBytes: 64 << 30, VRAMBytes: 16 << 30})
	code := m.Run()
	restore()
	os.Exit(code)
}
