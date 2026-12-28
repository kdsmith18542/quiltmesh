package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

// Exit codes, stable for scripts.
const (
	exitFailed      = 1
	exitUsage       = 2
	exitUnavailable = 3
)

const (
	maxConfigBytes   = 64 << 10
	maxResponseBytes = 16 << 20
	requestTimeout   = 30 * time.Second // the capacity call asks trackers
)

// exitError is an error that ends qm with its own exit code.
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

func failf(code int, format string, args ...any) error {
	return &exitError{code, fmt.Sprintf(format, args...)}
}

func exitCode(err error) int {
	var e *exitError
	if errors.As(err, &e) {
		return e.code
	}
	return exitFailed
}

type client struct {
	base, token string
	http        *http.Client
}

func defaultStateDir() (string, error) {
	if v := os.Getenv("QUILTMESH_STATE_DIR"); v != "" {
		return v, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", failf(exitUsage, "can't find the settings folder; use --state-dir")
	}
	return filepath.Join(dir, "quiltmesh"), nil
}

// connect reads how to reach the daemon from its state directory. It contacts
// nothing yet. Errors never contain the token.
func connect(stateDir string) (*client, error) {
	path := filepath.Join(stateDir, "daemon.json")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, failf(exitUnavailable, "Quiltmesh isn't running (no %s)", path)
	}
	if err != nil {
		return nil, failf(exitUsage, "can't read %s: %v", path, errors.Unwrap(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, failf(exitUsage, "%s is not a regular file", path)
	}
	if !securefile.Private(path, info) {
		return nil, failf(exitUsage, "other users can read %s; restart Quiltmesh, which makes it private again", path)
	}
	var cfg struct {
		URL   string `json:"url"`
		Pipe  string `json:"pipe"`
		Token string `json:"token"`
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigBytes))
	if err != nil || json.Unmarshal(raw, &cfg) != nil || cfg.Token == "" {
		return nil, failf(exitUsage, "%s is damaged; restart Quiltmesh", path)
	}
	// The token goes to this computer only: no proxy and no redirects.
	transport := &http.Transport{}
	base := cfg.URL
	if cfg.Pipe != "" {
		// The daemon still checks for a loopback host name.
		base = "http://127.0.0.1:1"
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialPipe(ctx, cfg.Pipe)
		}
	} else if u, err := url.Parse(base); err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, failf(exitUsage, "%s does not name a daemon on this computer", path)
	}
	return &client{base: base, token: cfg.Token, http: &http.Client{
		Timeout:       requestTimeout,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// get reads one JSON answer of the daemon.
func (c *client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return failf(exitUsage, "the daemon's address is not valid")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return failf(exitFailed, "stopped")
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return failf(exitUnavailable, "Quiltmesh took too long to answer")
		}
		return failf(exitUnavailable, "Quiltmesh isn't answering; is it still running?")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return failf(exitUnavailable, "Quiltmesh's answer could not be read")
	}
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusUnauthorized:
		return failf(exitUnavailable, "Quiltmesh refused the saved access token; restart it")
	default:
		var body struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &body) != nil || body.Error == "" {
			body.Error = http.StatusText(resp.StatusCode)
		}
		return &apiError{resp.StatusCode, body.Error}
	}
	if json.Unmarshal(raw, out) != nil {
		return failf(exitUnavailable, "Quiltmesh's answer was not understood")
	}
	return nil
}

// apiError is an error the daemon itself reported.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func isNotFound(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.status == http.StatusNotFound
}
