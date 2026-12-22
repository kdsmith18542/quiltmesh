//go:build windows

package supervisor

import (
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
	// This process stands in for the daemon: handles are duplicated into it.
	go func() { _ = stagebroker.Serve(p, windows.CurrentProcess, scfg) }()
	c, err := stagebroker.Dial(p.Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	return c
}
