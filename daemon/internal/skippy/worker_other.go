//go:build !linux

package skippy

import (
	"context"
	"errors"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
)

// Start is implemented on Linux only.
func Start(context.Context, Options, Job) (sharednode.ChainWorker, error) {
	return nil, errors.New("skippy: chain stages need Linux")
}
