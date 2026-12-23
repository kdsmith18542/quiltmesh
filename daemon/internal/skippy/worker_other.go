//go:build !linux

package skippy

import (
	"context"
	"errors"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
)

var errNotLinux = errors.New("skippy: chain stages need Linux")

// Start is implemented on Linux only.
func Start(context.Context, Options, Job) (sharednode.ChainWorker, error) {
	return nil, errNotLinux
}

// ResidentTensors is implemented on Linux only.
func ResidentTensors(context.Context, Options, uint64, uint64, uint64) ([]string, error) {
	return nil, errNotLinux
}
