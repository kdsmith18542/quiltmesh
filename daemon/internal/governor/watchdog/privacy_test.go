package watchdog

import (
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestP3P6WatchdogMetadataAndLogsNeverContainCanaries(t *testing.T) {
	const promptCanary = "QM-P3-WATCHDOG-PROMPT-31d7be"
	const replyCanary = "QM-P6-WATCHDOG-REPLY-8e2f40"
	var logBuf strings.Builder
	oldLog := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldLog)

	_, ts, store := newTestGovernorServer(t, time.Second)
	auth := map[string]string{"Authorization": "Bearer api-secret"}
	native := map[string]string{
		"Authorization":        "Bearer api-secret",
		"X-QM-Native-Approval": "native-secret",
	}
	badBodies := []struct {
		method string
		path   string
		header map[string]string
	}{
		{http.MethodPut, "/v1/envelope", auth},
		{http.MethodPut, "/v1/envelope/native", native},
		{http.MethodPut, "/v1/guards", auth},
		{http.MethodPost, "/v1/admit", auth},
		{http.MethodPost, "/v1/quantum", auth},
		{http.MethodPost, "/v1/preempt", auth},
		{http.MethodPost, "/v1/debit", auth},
		{http.MethodPost, "/v1/leases", auth},
	}
	for _, tc := range badBodies {
		body := map[string]any{
			"v":          0,
			"sharedMode": true,
			"idleKnown":  true,
			"prompt":     promptCanary,
			"answer":     replyCanary,
		}
		resp, raw := doJSON(t, tc.method, ts.URL+tc.path, body, tc.header)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s %s status = %d body=%s", tc.method, tc.path, resp.StatusCode, raw)
		}
		for _, canary := range []string{promptCanary, replyCanary} {
			if strings.Contains(string(raw), canary) {
				t.Fatalf("%s %s response echoed canary: %s", tc.method, tc.path, raw)
			}
		}
	}

	// Canary in lease identifiers/URLs must not be echoed or persisted.
	paths := []string{
		"/v1/leases/" + url.PathEscape(promptCanary),
		"/v1/leases/" + url.PathEscape(promptCanary) + "/renew",
	}
	for _, p := range paths {
		method := http.MethodDelete
		if strings.HasSuffix(p, "/renew") {
			method = http.MethodPost
		}
		resp, raw := doJSON(t, method, ts.URL+p, struct{}{}, auth)
		_ = resp
		for _, canary := range []string{promptCanary, replyCanary} {
			if strings.Contains(string(raw), canary) {
				t.Fatalf("%s %s response echoed canary in URL: %s", method, p, raw)
			}
		}
	}

	// A valid native enable plus status/leases metadata still contains no
	// canary and never persists it.
	resp, raw := doJSON(t, http.MethodPut, ts.URL+"/v1/envelope/native", sharedEnvelope(), native)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "QM-P3-WATCHDOG") || strings.Contains(string(raw), "QM-P6-WATCHDOG") {
		t.Fatalf("native enable = %d %s", resp.StatusCode, raw)
	}
	resp, raw = doJSON(t, http.MethodGet, ts.URL+"/v1/status", nil, auth)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "QM-P3-WATCHDOG") || strings.Contains(string(raw), "QM-P6-WATCHDOG") {
		t.Fatalf("status = %d %s", resp.StatusCode, raw)
	}

	if logBuf.Len() != 0 {
		for _, canary := range []string{promptCanary, replyCanary} {
			if strings.Contains(logBuf.String(), canary) {
				t.Fatalf("watchdog log leaked canary: %s", logBuf.String())
			}
		}
	}
	dir := filepath.Dir(store.Path())
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fileRaw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, canary := range []string{promptCanary, replyCanary} {
			if strings.Contains(string(fileRaw), canary) {
				t.Fatalf("watchdog state file %s persisted canary", path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
