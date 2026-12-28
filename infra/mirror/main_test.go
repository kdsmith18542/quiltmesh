package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T, perIPLimit int) (*server, string, []byte) {
	t.Helper()
	d := t.TempDir()
	data := []byte(strings.Repeat("0123456789abcdef", 1024))
	sum := sha256.Sum256(data)
	name := hex.EncodeToString(sum[:])
	if err := os.WriteFile(filepath.Join(d, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
	oldDir, oldPerIP, oldTrusted := *dir, *perIP, *trusted
	*dir, *perIP, *trusted = d, perIPLimit, "127.0.0.1"
	t.Cleanup(func() {
		*dir, *perIP, *trusted = oldDir, oldPerIP, oldTrusted
	})
	s := &server{
		b:        &bucket{rate: 100 << 20, last: time.Now()},
		in:       &bucket{rate: 100 << 20, last: time.Now()},
		inflight: map[string]int{},
	}
	return s, name, data
}

func TestServeFileRangesAndHead(t *testing.T) {
	s, name, data := newTestServer(t, 8)

	req := httptest.NewRequest(http.MethodGet, "/m/"+name, nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	res := rec.Result()
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("full GET status = %d", res.StatusCode)
	}
	if string(body) != string(data) {
		t.Fatalf("full GET body mismatch: got %d bytes, want %d", len(body), len(data))
	}
	if got, want := res.Header.Get("ETag"), `"`+name+`"`; got != want {
		t.Fatalf("ETag = %q, want %q", got, want)
	}
	if res.Header.Get("X-Linked-Etag") == "" || res.Header.Get("Cache-Control") == "" {
		t.Fatalf("missing metadata headers: %v", res.Header)
	}

	req = httptest.NewRequest(http.MethodGet, "/m/"+name, nil)
	req.Header.Set("Range", "bytes=10-19")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	res = rec.Result()
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusPartialContent {
		t.Fatalf("range GET status = %d, want 206", res.StatusCode)
	}
	if string(body) != string(data[10:20]) {
		t.Fatalf("range GET body = %q, want %q", body, data[10:20])
	}
	if cr := res.Header.Get("Content-Range"); !strings.HasPrefix(cr, "bytes 10-19/") {
		t.Fatalf("Content-Range = %q", cr)
	}

	req = httptest.NewRequest(http.MethodHead, "/m/"+name, nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	res = rec.Result()
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD status=%d body=%d", res.StatusCode, len(body))
	}
}

func TestServeRejectionsAndHealth(t *testing.T) {
	s, name, _ := newTestServer(t, 8)
	cases := []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/m/not-a-hash", http.StatusNotFound},
		{http.MethodGet, "/m/" + strings.Repeat("0", 64), http.StatusNotFound},
		{http.MethodPost, "/m/" + name, http.StatusMethodNotAllowed},
		{http.MethodGet, "/healthz", http.StatusOK},
		{http.MethodGet, "/", http.StatusNotFound},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, nil)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
}

func TestClientIPParsing(t *testing.T) {
	s := &server{}
	*trusted = "127.0.0.1"
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.RemoteAddr = "127.0.0.1:9999"
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	if got := s.clientIP(req); got != "203.0.113.9" {
		t.Fatalf("trusted proxy client IP = %q", got)
	}
	req.Header.Set("X-Forwarded-For", "not-an-ip")
	if got := s.clientIP(req); got != "127.0.0.1" {
		t.Fatalf("invalid XFF should fall back to peer, got %q", got)
	}
	req.RemoteAddr = "198.51.100.2:9999"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := s.clientIP(req); got != "198.51.100.2" {
		t.Fatalf("untrusted peer XFF spoof accepted: %q", got)
	}
}

func TestPerIPInflightLimit(t *testing.T) {
	s, name, _ := newTestServer(t, 1)
	ip := "203.0.113.5"
	s.inflight[ip] = 1
	req := httptest.NewRequest(http.MethodGet, "/m/"+name, nil)
	req.RemoteAddr = ip + ":4321"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-limit status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
	}
	delete(s.inflight, ip)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/m/"+name, nil))
	// httptest requests default to 192.0.2.1, which is under the limit.
	if rec.Code != http.StatusOK {
		t.Fatalf("after slot release status = %d", rec.Code)
	}
}
