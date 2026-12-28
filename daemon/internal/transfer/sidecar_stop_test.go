package transfer

import (
	"context"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/fakesidecar"
)

// A command already past startup when Stop runs must fail, not crash.
func TestSidecarStopDuringCommandReturnsError(t *testing.T) {
	s := newSidecar(fakesidecar.Path(), nil)
	s.writeMu.Lock() // hold the command between startup and its write
	result := make(chan error, 1)
	go func() {
		_, _, _, err := s.begin(context.Background(), map[string]any{"cmd": "seed"})
		result <- err
	}()
	time.Sleep(200 * time.Millisecond)
	s.Stop()
	s.writeMu.Unlock()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("command on a stopped sidecar reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("command never returned")
	}
}
