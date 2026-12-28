package main

import (
	"context"
	"net"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
)

func dialPipe(ctx context.Context, pipe string) (net.Conn, error) {
	return winpipe.DialPipeContext(ctx, pipe)
}
