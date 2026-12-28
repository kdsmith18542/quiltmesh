package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

type qmRequestRecord struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   []byte
}

type qmTestDaemon struct {
	dir      string
	mu       sync.Mutex
	requests []qmRequestRecord
	srv      *httptest.Server
	handler  func(w http.ResponseWriter, r *http.Request, body []byte)
}

func startQMTestDaemon(t *testing.T, handler func(http.ResponseWriter, *http.Request, []byte)) *qmTestDaemon {
	t.Helper()
	d := &qmTestDaemon{dir: t.TempDir(), handler: handler}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.requests = append(d.requests, qmRequestRecord{
			Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
			Header: r.Header.Clone(), Body: body,
		})
		d.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		d.handler(w, r, body)
	}))
	t.Cleanup(d.srv.Close)
	raw, _ := json.Marshal(map[string]string{"url": d.srv.URL, "token": testToken})
	if err := securefile.Write(filepath.Join(d.dir, "daemon.json"), raw); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *qmTestDaemon) takeRequests() []qmRequestRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.requests
	d.requests = nil
	return out
}

func (d *qmTestDaemon) qm(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	return d.qmInput(t, context.Background(), "", false, args...)
}

func (d *qmTestDaemon) qmInput(t *testing.T, ctx context.Context, input string, tty bool, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	oldStdin, oldTerminal := stdinReader, stdinTerminal
	stdinReader = bytes.NewBufferString(input)
	stdinTerminal = func() bool { return tty }
	t.Cleanup(func() {
		stdinReader, stdinTerminal = oldStdin, oldTerminal
	})
	var out, errs bytes.Buffer
	code = run(ctx, append(args, "--state-dir", d.dir), &out, &errs)
	if bytes.Contains(out.Bytes(), []byte(testToken)) || bytes.Contains(errs.Bytes(), []byte(testToken)) {
		t.Errorf("%v printed the token", args)
	}
	return out.String(), errs.String(), code
}

func requireJSONLine(t *testing.T, line string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		t.Fatalf("invalid JSON line %q: %v", line, err)
	}
	return obj
}

func jsonLines(t *testing.T, text string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range bytes.Split([]byte(text), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		out = append(out, requireJSONLine(t, string(line)))
	}
	return out
}

func writePrivateFile(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := securefile.Write(path, raw); err != nil {
		t.Fatal(err)
	}
}
