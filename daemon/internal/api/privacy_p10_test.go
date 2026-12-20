package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestP10APITokenHostOriginPreflightAndNoStore is the P10 regression gate for
// the daemon loopback API: bearer token required, exact Host allowlist against
// DNS-rebinding, exact Origin allowlist/refusal, native approval header never
// exposed to CORS, and no-store JSON responses.
func TestP10APITokenHostOriginPreflightAndNoStore(t *testing.T) {
	env := setup(t)
	env.srv.nativeToken = "native-secret"
	h := env.srv.Handler()

	status := request(h, http.MethodGet, "/api/status", "")
	if status.Code != http.StatusOK {
		t.Fatalf("valid status = %d %s", status.Code, status.Body)
	}
	if status.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status Cache-Control = %q", status.Header().Get("Cache-Control"))
	}

	// Missing/wrong bearer token fails closed; error responses are no-store.
	for _, hdr := range []string{"", "Bearer wrong", "Basic test-token"} {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		r.Host = "127.0.0.1:8791"
		if hdr != "" {
			r.Header.Set("Authorization", hdr)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("auth %q = %d headers=%v", hdr, w.Code, w.Header())
		}
	}

	// DNS-rebinding/loopback attacks: non-allowlisted Host rejected even with
	// valid token, including different loopback port and evil hostnames.
	for _, host := range []string{"evil.example:8791", "127.0.0.1:9999", "localhost:8791", "127.0.0.1.evil.example:8791"} {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		r.Host = host
		r.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusMisdirectedRequest {
			t.Fatalf("bad host %q = %d %s", host, w.Code, w.Body)
		}
	}

	// Foreign Origin rejected; allowed Origin echoes exact CORS origin.
	for _, origin := range []string{"http://evil.example", "https://tauri.localhost.evil.example", "null"} {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		r.Host = "127.0.0.1:8791"
		r.Header.Set("Authorization", "Bearer test-token")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("foreign origin %q = %d headers=%v", origin, w.Code, w.Header())
		}
	}
	for _, origin := range []string{"http://127.0.0.1:1420", "tauri://localhost"} {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		r.Host = "127.0.0.1:8791"
		r.Header.Set("Authorization", "Bearer test-token")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || w.Header().Get("Access-Control-Allow-Origin") != origin {
			t.Fatalf("allowed origin %q = %d headers=%v", origin, w.Code, w.Header())
		}
	}

	// Allowed preflight needs no token but never exposes the native approval
	// header or wildcard/credentials to web content.
	r := httptest.NewRequest(http.MethodOptions, "/api/status", nil)
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Origin", "tauri://localhost")
	r.Header.Set("Access-Control-Request-Method", "PUT")
	r.Header.Set("Access-Control-Request-Headers", "X-QM-Native-Approval, Authorization")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent ||
		w.Header().Get("Access-Control-Allow-Origin") != "tauri://localhost" ||
		w.Header().Get("Access-Control-Allow-Credentials") != "" ||
		strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "X-QM-Native-Approval") {
		t.Fatalf("preflight = %d headers=%v", w.Code, w.Header())
	}
	// Foreign preflight rejected.
	r = httptest.NewRequest(http.MethodOptions, "/api/status", nil)
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Origin", "http://evil.example")
	r.Header.Set("Access-Control-Request-Method", "GET")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("foreign preflight = %d", w.Code)
	}
	// Native raise endpoint cannot be reached from a foreign origin/cross-site
	// request even if the caller somehow has the local bearer token.
	r = httptest.NewRequest(http.MethodPut, "/api/governor/native", strings.NewReader(`{"v":0}`))
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Authorization", "Bearer test-token")
	r.Header.Set("Origin", "http://evil.example")
	r.Header.Set("X-QM-Native-Approval", "native-secret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin native request = %d %s", w.Code, w.Body)
	}
}
