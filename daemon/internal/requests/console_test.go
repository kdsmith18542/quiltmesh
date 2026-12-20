package requests

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func getConsolePath(t *testing.T, env *testEnv, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	env.h.ServeHTTP(rec, req)
	return rec
}

func TestMaintainerConsoleAssetsCSPAndNoSecrets(t *testing.T) {
	env := newTestEnv(t, "admin-console-secret-token")
	for _, tc := range []struct {
		path        string
		contentType string
		mustContain []string
	}{
		{"/admin", "text/html", []string{"Quiltmesh request board console", "/admin/console.js", "/admin/console.css", "Admin token"}},
		{"/admin/console.js", "text/javascript", []string{"textContent", "function api(", "loadReports", "parseManifestLines"}},
		{"/admin/console.css", "text/css", []string{".card", "input, select, textarea, button"}},
	} {
		w := getConsolePath(t, env, tc.path)
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", tc.path, w.Code, w.Body)
		}
		if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, tc.contentType) {
			t.Fatalf("%s content-type = %q", tc.path, ct)
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" ||
			w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("%s headers = %v", tc.path, w.Header())
		}
		csp := w.Header().Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'", "base-uri 'none'", "form-action 'none'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, want) {
				t.Fatalf("%s CSP missing %q: %s", tc.path, want, csp)
			}
		}
		body := w.Body.String()
		if strings.Contains(body, "admin-console-secret-token") {
			t.Fatalf("%s leaked admin token", tc.path)
		}
		for _, want := range tc.mustContain {
			if !strings.Contains(body, want) {
				t.Fatalf("%s body missing %q", tc.path, want)
			}
		}
		for _, bad := range []string{"http://", "https://", "innerHTML", "localStorage", "sessionStorage", "document.cookie", "eval(", "new Function", "WebSocket", "sendBeacon", "dangerouslySetInnerHTML"} {
			if strings.Contains(body, bad) {
				t.Fatalf("%s contains forbidden token %q", tc.path, bad)
			}
		}
	}
	// Console page is static same-origin markup: no inline executable scripts.
	page := getConsolePath(t, env, "/admin").Body.String()
	if strings.Count(page, "<script") != 1 || !strings.Contains(page, `<script src="/admin/console.js" defer></script>`) {
		t.Fatalf("console page script tags = %s", page)
	}
	// Console endpoints are hidden when the admin token is disabled.
	disabled := newTestEnv(t, "")
	for _, path := range []string{"/admin", "/admin/console.js", "/admin/console.css"} {
		if w := getConsolePath(t, disabled, path); w.Code != http.StatusNotFound {
			t.Fatalf("disabled console %s = %d", path, w.Code)
		}
	}
}

func TestMaintainerConsoleWorkflowStillUsesAuthenticatedAdminAPIs(t *testing.T) {
	env := newTestEnv(t, "admin-secret-token")
	rec := env.do("POST", "/v0/requests", validCreate(bucketFor(70), "Console Workflow Model"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	req := decodeRequest(t, rec)
	// Without the bearer token the console's API calls fail closed.
	if rec := getConsolePath(t, env, "/v0/admin/reports"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("reports without token = %d %s", rec.Code, rec.Body)
	}
	// The same PATCH/tombstone APIs the console calls remain authenticated and
	// preserve votes/local files while updating request metadata.
	review := env.doAdmin("PATCH", "/v0/requests/"+req.ID, "admin-secret-token", map[string]any{
		"status": "under_review", "statusNote": "license check",
	})
	if review.Code != http.StatusOK || !strings.Contains(review.Body.String(), `"status":"under_review"`) {
		t.Fatalf("console review = %d %s", review.Code, review.Body)
	}
	digest := "man:" + strings.Repeat("ef", 32)
	accept := env.doAdmin("PATCH", "/v0/requests/"+req.ID, "admin-secret-token", map[string]any{
		"status": "accepted", "statusNote": "verified", "manifests": []map[string]any{{"manifest": digest, "variants": []string{"Q4_K_M"}}},
	})
	if accept.Code != http.StatusOK || !strings.Contains(accept.Body.String(), digest) {
		t.Fatalf("console accept = %d %s", accept.Code, accept.Body)
	}
	tomb := env.doAdmin("POST", "/v0/admin/tombstone", "admin-secret-token", map[string]any{"manifest": digest, "note": "upstream takedown"})
	if tomb.Code != http.StatusOK || !strings.Contains(tomb.Body.String(), `"status":"tombstoned"`) {
		t.Fatalf("console tombstone = %d %s", tomb.Code, tomb.Body)
	}
}
