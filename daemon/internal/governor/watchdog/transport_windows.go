//go:build windows

package watchdog

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/winpipe"
)

func namedPipeHTTPClient(pipe string) (*http.Client, error) {
	pipe = strings.TrimSpace(pipe)
	if !strings.HasPrefix(strings.ToLower(pipe), `\\.\pipe\`) {
		return nil, errors.New("watchdog: named-pipe endpoint must start with \\\\.\\pipe\\")
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return winpipe.DialPipeContext(ctx, pipe)
		},
		DisableCompression: true,
	}
	return &http.Client{Transport: tr, Timeout: 2 * time.Second}, nil
}
