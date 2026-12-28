package main

import (
	"bytes"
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
	exitApproval    = 4
	exitNoRoute     = 5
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
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusForbidden {
		return exitApproval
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

// stdinReader and stdinTerminal are package variables so tests can drive
// prompts and approval checks without a real terminal.
var (
	stdinReader   io.Reader = os.Stdin
	stdinTerminal           = func() bool {
		info, err := os.Stdin.Stat()
		return err == nil && info.Mode()&os.ModeCharDevice != 0
	}
)

func (c *client) newRequest(ctx context.Context, method, path string, in any, headers map[string]string) (*http.Request, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, failf(exitUsage, "could not prepare the request")
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, failf(exitUsage, "the daemon's address is not valid")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

func (c *client) clientFor(stream bool) *http.Client {
	if !stream {
		return c.http
	}
	cp := *c.http
	cp.Timeout = 0
	return &cp
}

// do sends one request and returns a successful response with its body open.
func (c *client) do(ctx context.Context, stream bool, method, path string, in any, headers map[string]string) (*http.Response, error) {
	req, err := c.newRequest(ctx, method, path, in, headers)
	if err != nil {
		return nil, err
	}
	resp, err := c.clientFor(stream).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, failf(exitFailed, "stopped")
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			if ctx.Err() != nil {
				return nil, failf(exitFailed, "stopped")
			}
			return nil, failf(exitUnavailable, "Quiltmesh took too long to answer")
		}
		return nil, failf(exitUnavailable, "Quiltmesh isn't answering; is it still running?")
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, failf(exitUnavailable, "Quiltmesh refused the saved access token; restart it")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		var body struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &body) != nil || body.Error == "" {
			body.Error = http.StatusText(resp.StatusCode)
		}
		return nil, &apiError{resp.StatusCode, body.Error}
	}
	return resp, nil
}

func (c *client) decodeResponse(resp *http.Response, out any) error {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return failf(exitUnavailable, "Quiltmesh's answer could not be read")
	}
	if out != nil && json.Unmarshal(raw, out) != nil {
		return failf(exitUnavailable, "Quiltmesh's answer was not understood")
	}
	return nil
}

func (c *client) doJSON(ctx context.Context, method, path string, in, out any) error {
	resp, err := c.do(ctx, false, method, path, in, nil)
	if err != nil {
		return err
	}
	return c.decodeResponse(resp, out)
}

func (c *client) doJSONStatus(ctx context.Context, method, path string, in, out any) (int, error) {
	resp, err := c.do(ctx, false, method, path, in, nil)
	if err != nil {
		return 0, err
	}
	status := resp.StatusCode
	return status, c.decodeResponse(resp, out)
}

func (c *client) doNative(ctx context.Context, method, path string, in, out any, token string) error {
	resp, err := c.do(ctx, false, method, path, in, map[string]string{"X-QM-Native-Approval": token})
	if err != nil {
		return err
	}
	return c.decodeResponse(resp, out)
}
