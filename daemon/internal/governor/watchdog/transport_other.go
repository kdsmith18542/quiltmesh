//go:build !windows

package watchdog

import (
	"errors"
	"net/http"
)

func namedPipeHTTPClient(string) (*http.Client, error) {
	return nil, errors.New("watchdog: named-pipe IPC is only supported on Windows")
}
