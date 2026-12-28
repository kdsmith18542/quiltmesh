package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSpeedMovesBytesBothWays(t *testing.T) {
	s, _, _ := newTestServer(t, 8)
	srv := httptest.NewServer(s)
	defer srv.Close()
	const n = 3<<20 + 7
	resp, err := http.Get(fmt.Sprintf("%s/speed?bytes=%d", srv.URL, n))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if err != nil || got != n || resp.StatusCode != http.StatusOK {
		t.Fatalf("download: %d bytes, status %d, err %v", got, resp.StatusCode, err)
	}
	// Twice, so the second reuses the connection.
	for range 2 {
		resp, err = http.Post(srv.URL+"/speed", "application/octet-stream", bytes.NewReader(make([]byte, n)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("upload status %d", resp.StatusCode)
		}
	}
	if len(s.inflight) != 0 {
		t.Fatalf("requests still counted: %v", s.inflight)
	}
}

func TestSpeedRefusals(t *testing.T) {
	s, _, _ := newTestServer(t, 8)
	do := func(method, target string, body io.Reader) int {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(method, target, body))
		return rec.Code
	}
	for _, q := range []string{"", "?bytes=0", "?bytes=-1", "?bytes=x", fmt.Sprintf("?bytes=%d", maxSpeedBytes+1)} {
		if c := do(http.MethodGet, "/speed"+q, nil); c != http.StatusBadRequest {
			t.Errorf("GET %q = %d", q, c)
		}
	}
	if c := do(http.MethodPost, "/speed", bytes.NewReader(make([]byte, maxSpeedBytes+1))); c != http.StatusBadRequest {
		t.Errorf("large POST = %d", c)
	}
	if c := do(http.MethodDelete, "/speed", nil); c != http.StatusMethodNotAllowed {
		t.Errorf("DELETE = %d", c)
	}
	if !s.admitSpeed("192.0.2.1", 0, speedBudget) {
		t.Fatal("an unused budget was refused")
	}
	if c := do(http.MethodGet, "/speed?bytes=1", nil); c != http.StatusTooManyRequests {
		t.Errorf("over budget = %d", c)
	}
	if c := do(http.MethodPost, "/speed", bytes.NewReader([]byte("x"))); c != http.StatusNoContent {
		t.Errorf("the other direction has its own budget, got %d", c)
	}
	s.admitSpeed("2001:db8::1", 0, speedBudget)
	if s.admitSpeed("2001:db8::2", 0, 1) {
		t.Error("one home got a budget for each of its IPv6 addresses")
	}
	if !s.admitSpeed("2001:db8:0:1::1", 0, 1) {
		t.Error("another home was refused")
	}
}
