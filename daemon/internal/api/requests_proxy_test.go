package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type upstreamCall struct {
	method string
	path   string
	query  string
	body   string
	auth   string
	ctype  string
}

type proxyUpstream struct {
	mu    sync.Mutex
	calls []upstreamCall
}

func (p *proxyUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.calls = append(p.calls, upstreamCall{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			body:   string(raw),
			auth:   r.Header.Get("Authorization"),
			ctype:  r.Header.Get("Content-Type"),
		})
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		path := strings.TrimPrefix(r.URL.Path, "/base")
		switch {
		case r.Method == http.MethodGet && path == "/v0/requests":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"requests":[],"nextCursor":"next-1"}`))
		case r.Method == http.MethodPost && path == "/v0/requests":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"req-2026-0001","status":"open","votes":0}`))
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/v0/requests/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"req-2026-0001","modelName":"Test"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/vote"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"req-2026-0001","votes":3}`))
		case r.Method == http.MethodPost && path == "/v0/answers/report":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/report"):
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	})
}

func (p *proxyUpstream) snapshot() []upstreamCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]upstreamCall(nil), p.calls...)
}

func TestRequestsProxyForwardsMetadataOnlyAndNoLocalToken(t *testing.T) {
	up := &proxyUpstream{}
	upSrv := httptest.NewServer(up.handler())
	defer upSrv.Close()
	env := setupWithRequests(t, upSrv.URL+"/base/")
	h := env.srv.Handler()

	// List query passes through exactly to the public qm-requests route.
	w := request(h, http.MethodGet, "/api/requests?status=open&q=deep+seek&sort=votes&limit=5&cursor=next-1", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"nextCursor":"next-1"`) {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("response headers = %v", w.Header())
	}
	// Create body forwards metadata (including client anonymous bucket) unchanged.
	body := `{"bucket":"anonymous-token","modelName":"Demo","upstream":{"host":"huggingface.co","repo":"org/demo"},"license":{"spdx":"MIT"},"wantedVariants":["Q4_K_M"],"notes":"public note"}`
	w = request(h, http.MethodPost, "/api/requests", body)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"id":"req-2026-0001"`) {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	// Get/vote/report map to public routes.
	for _, tc := range []struct {
		method string
		path   string
		body   string
		status int
	}{
		{http.MethodGet, "/api/requests/req-2026-0001", "", http.StatusOK},
		{http.MethodPost, "/api/requests/req-2026-0001/vote", `{"bucket":"b"}`, http.StatusOK},
		{http.MethodPost, "/api/requests/req-2026-0001/report", `{"bucket":"b","reason":"spam"}`, http.StatusAccepted},
	} {
		w := request(h, tc.method, tc.path, tc.body)
		if w.Code != tc.status {
			t.Fatalf("%s %s = %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}

	calls := up.snapshot()
	if len(calls) != 5 {
		t.Fatalf("upstream calls = %d: %+v", len(calls), calls)
	}
	for i, call := range calls {
		if call.auth != "" {
			t.Fatalf("call %d leaked local bearer token upstream: %q", i, call.auth)
		}
	}
	if calls[0].method != http.MethodGet || calls[0].path != "/base/v0/requests" ||
		!strings.Contains(calls[0].query, "status=open") || !strings.Contains(calls[0].query, "q=deep+seek") {
		t.Fatalf("list call = %+v", calls[0])
	}
	if calls[1].method != http.MethodPost || calls[1].path != "/base/v0/requests" || calls[1].body != body || calls[1].ctype != "application/json" {
		t.Fatalf("create call = %+v", calls[1])
	}
	if calls[2].path != "/base/v0/requests/req-2026-0001" || calls[3].path != "/base/v0/requests/req-2026-0001/vote" ||
		calls[4].path != "/base/v0/requests/req-2026-0001/report" {
		t.Fatalf("route mapping = %+v", calls)
	}
}

func TestSharedAnswerReportProxyAndGate(t *testing.T) {
	up := &proxyUpstream{}
	upSrv := httptest.NewServer(up.handler())
	defer upSrv.Close()
	env := setupWithRequests(t, upSrv.URL+"/base/")
	h := env.srv.Handler()
	body := `{"bucket":"anonymous-token","model":"qwen3-8b-q4km","reason":"harmful content","note":"private note"}`

	// Public builds without Shared inference do not expose the report path.
	if w := request(h, http.MethodPost, "/api/shared/reports", body); w.Code != http.StatusNotFound {
		t.Fatalf("disabled shared report = %d %s", w.Code, w.Body)
	}
	if len(up.snapshot()) != 0 {
		t.Fatalf("disabled report reached upstream: %+v", up.snapshot())
	}
	env.srv.sharedInference = true
	w := request(h, http.MethodPost, "/api/shared/reports", body)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("shared answer report = %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("response headers = %v", w.Header())
	}
	calls := up.snapshot()
	if len(calls) != 1 || calls[0].method != http.MethodPost || calls[0].path != "/base/v0/answers/report" ||
		calls[0].body != body || calls[0].ctype != "application/json" || calls[0].auth != "" {
		t.Fatalf("shared answer report upstream = %+v", calls)
	}
	// Oversized bodies are rejected before reaching the board.
	huge := `{"bucket":"b","model":"m","reason":"` + strings.Repeat("a", maxProxyRequestBody) + `"}`
	if w := request(h, http.MethodPost, "/api/shared/reports", huge); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized shared report = %d %s", w.Code, w.Body)
	}
	// No requests board configured is a clear 503 for a valid report.
	noBoard := setup(t)
	noBoard.srv.sharedInference = true
	if w := request(noBoard.srv.Handler(), http.MethodPost, "/api/shared/reports", body); w.Code != http.StatusServiceUnavailable ||
		!strings.Contains(w.Body.String(), "not configured") {
		t.Fatalf("unconfigured shared report = %d %s", w.Code, w.Body)
	}
}

func TestRequestsProxyRejectsBadInputAndNoAdminPassthrough(t *testing.T) {
	up := &proxyUpstream{}
	upSrv := httptest.NewServer(up.handler())
	defer upSrv.Close()
	env := setupWithRequests(t, upSrv.URL)
	h := env.srv.Handler()

	if w := request(h, http.MethodPost, "/api/requests/bad!id/vote", `{"bucket":"b"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("bad id = %d %s", w.Code, w.Body)
	}
	// Admin routes are not proxied through the daemon API.
	if w := request(h, http.MethodPatch, "/api/requests/req-2026-0001", `{"status":"accepted"}`); w.Code != http.StatusMethodNotAllowed && w.Code != http.StatusNotFound {
		t.Fatalf("admin patch = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodGet, "/api/admin/reports", ""); w.Code != http.StatusNotFound {
		t.Fatalf("admin reports = %d %s", w.Code, w.Body)
	}
	// Oversized metadata body rejected before upstream.
	huge := `{"bucket":"b","notes":"` + strings.Repeat("a", maxProxyRequestBody) + `"}`
	if w := request(h, http.MethodPost, "/api/requests", huge); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize = %d %s", w.Code, w.Body)
	}
	// Local API auth is still required.
	r := httptest.NewRequest(http.MethodGet, "/api/requests", nil)
	r.Host = "127.0.0.1:8791"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated proxy = %d", w.Code)
	}
	if len(up.snapshot()) != 0 {
		t.Fatalf("rejected requests reached upstream: %+v", up.snapshot())
	}
}

func TestRequestsProxyNotConfiguredAndUnavailable(t *testing.T) {
	env := setup(t) // RequestsURL empty -> disabled
	if w := request(env.srv.Handler(), http.MethodGet, "/api/requests", ""); w.Code != http.StatusServiceUnavailable ||
		!strings.Contains(w.Body.String(), "not configured") {
		t.Fatalf("disabled proxy = %d %s", w.Code, w.Body)
	}
	// Invalid base URLs fail closed at construction.
	for _, bad := range []string{"ftp://example.com", "://bad", "https://user:pass@example.com", "http://"} {
		if _, err := New(Config{Store: env.st, Token: "x", RequestsURL: bad}); err == nil {
			t.Fatalf("accepted invalid requests URL %q", bad)
		}
	}
	// Upstream down -> generic 502, no local token or body leak.
	upSrv := httptest.NewServer(http.NotFoundHandler())
	upURL := upSrv.URL
	upSrv.Close()
	env2 := setupWithRequests(t, upURL)
	w := request(env2.srv.Handler(), http.MethodGet, "/api/requests", "")
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "request board unavailable") {
		t.Fatalf("unavailable proxy = %d %s", w.Code, w.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body) != 1 {
		t.Fatalf("error body = %s", w.Body)
	}
}
