//go:build windows

package supervisor

import (
	"strconv"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
	"golang.org/x/sys/windows"
)

func startTestStageBroker(t *testing.T, scfg stagebroker.ServerConfig) *stagebroker.Client {
	t.Helper()
	p, err := stagebroker.NewPipes()
	if err != nil {
		t.Fatal(err)
	}
	// This process stands in for the daemon: helper stdio handles are
	// duplicated into it. The client must own its own copies of the daemon
	// ends; wrapping p.DaemonRead/Write's handle values a second time would
	// double-close them.
	self := windows.CurrentProcess()
	var r, w windows.Handle
	if err := windows.DuplicateHandle(self, windows.Handle(p.DaemonRead.Fd()), self, &r, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		t.Fatal(err)
	}
	if err := windows.DuplicateHandle(self, windows.Handle(p.DaemonWrite.Fd()), self, &w, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		t.Fatal(err)
	}
	_ = p.DaemonRead.Close()
	_ = p.DaemonWrite.Close()
	go func() { _ = stagebroker.Serve(p, windows.CurrentProcess, scfg) }()
	c, err := stagebroker.Dial("handles:" + strconv.FormatUint(uint64(r), 10) + "," + strconv.FormatUint(uint64(w), 10))
	if err != nil {
		t.Fatal(err)
	}
	return c
}
