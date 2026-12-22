//go:build darwin

package supervisor

import (
	"syscall"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagebroker"
)

func startTestStageBroker(t *testing.T, scfg stagebroker.ServerConfig) *stagebroker.Client {
	t.Helper()
	brokerEnd, daemonEnd, err := stagebroker.NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = stagebroker.Serve(brokerEnd, scfg) }()
	fd, err := syscall.Dup(int(daemonEnd.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	_ = daemonEnd.Close()
	c, err := stagebroker.Dial(stagebroker.Endpoint(fd))
	if err != nil {
		t.Fatal(err)
	}
	return c
}
