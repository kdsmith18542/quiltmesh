//go:build !linux && !windows

package skippy

import (
	"context"
	"errors"
	"io"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/supervisor"
)

var errNotLinux = errors.New("skippy: chain stages need Linux or Windows")

func defaultConfine() func(supervisor.Config) ([]string, error) {
	return func(supervisor.Config) ([]string, error) { return nil, errNotLinux }
}

func prepareStagePlatform(*worker, *preparedStage) error { return nil }

func startStagePlatform(*worker, context.Context, *preparedStage, io.Writer) (stageProc, error) {
	return nil, errNotLinux
}
