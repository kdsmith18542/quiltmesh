package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func checkBucket(t *testing.T, body map[string]any) {
	t.Helper()
	raw, _ := body["bucket"].(string)
	if raw == "" || len(raw) > 128 {
		t.Fatalf("missing bucket: %+v", body)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(decoded) != 32 {
		t.Fatalf("bucket %q is not 32 random bytes: %v", raw, err)
	}
	for _, forbidden := range []string{"prompt", "reply", "content", "messages", "weights", "device", "account"} {
		if _, ok := body[forbidden]; ok {
			t.Fatalf("body contains forbidden field %q: %+v", forbidden, body)
		}
	}
}

func TestRequestsCommands(t *testing.T) {
	record := `{"id":"req-1","modelName":"Test Model","upstream":{"host":"huggingface.co","repo":"org/model"},"license":{"spdx":"Apache-2.0"},"wantedVariants":["Q4_K_M"],"notes":"public note","status":"open","votes":2,"createdAt":"2026-12-28T00:00:00Z"}`
	d := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/requests":
			_, _ = w.Write([]byte(`{"requests":[` + record + `],"nextCursor":"next-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/requests/req-1":
			_, _ = w.Write([]byte(record))
		case r.Method == http.MethodPost && r.URL.Path == "/api/requests":
			var got map[string]any
			_ = json.Unmarshal(body, &got)
			checkBucket(t, got)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(record))
		case r.Method == http.MethodPost && r.URL.Path == "/api/requests/req-1/vote":
			var got map[string]any
			_ = json.Unmarshal(body, &got)
			checkBucket(t, got)
			_, _ = w.Write([]byte(`{"id":"req-1","votes":3}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/requests/req-1/report":
			var got map[string]any
			_ = json.Unmarshal(body, &got)
			checkBucket(t, got)
			if got["reason"] != "spam" {
				t.Errorf("report body = %+v", got)
			}
			if v, ok := got["note"]; ok && v != "duplicate" {
				t.Errorf("report note = %+v", got)
			}
			if v, ok := got["contact"]; ok && v != "me@example.invalid" {
				t.Errorf("report contact = %+v", got)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, errs, code := d.qm(t, "requests", "list", "--status", "open", "--q", "llama", "--sort", "votes", "--limit", "10", "--cursor", "cur-a")
	if code != 0 || errs != "" || !strings.Contains(out, "req-1") || !strings.Contains(out, "Test Model") || !strings.Contains(out, "More: --cursor next-1") {
		t.Fatalf("requests list exit=%d out=%q err=%q", code, out, errs)
	}
	reqs := d.takeRequests()
	if len(reqs) != 1 || reqs[0].Path != "/api/requests" {
		t.Fatalf("requests = %+v", reqs)
	}
	for _, want := range []string{"status=open", "q=llama", "sort=votes", "limit=10", "cursor=cur-a"} {
		if !strings.Contains(reqs[0].Query, want) {
			t.Fatalf("query %q missing %q", reqs[0].Query, want)
		}
	}
	// Positional status is accepted and wrapped JSON preserves fields.
	out, _, code = d.qm(t, "requests", "list", "open", "--json")
	if code != 0 {
		t.Fatalf("list json exit=%d", code)
	}
	var listWrapper struct {
		V       int            `json:"v"`
		Command string         `json:"command"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &listWrapper); err != nil || listWrapper.Command != "requests list" ||
		len(listWrapper.Data["requests"].([]any)) != 1 {
		t.Fatalf("list wrapper = %s err=%v", out, err)
	}
	if got := d.takeRequests()[0].Query; got != "status=open" {
		t.Fatalf("positional status query = %q", got)
	}

	out, _, code = d.qm(t, "requests", "show", "req-1", "--json")
	if code != 0 || !strings.Contains(out, `"modelName": "Test Model"`) {
		t.Fatalf("show exit=%d out=%s", code, out)
	}
	out, _, code = d.qm(t, "requests", "show", "req-1")
	if code != 0 || !strings.Contains(out, "Test Model") || !strings.Contains(out, "Apache-2.0") || !strings.Contains(out, "public note") {
		t.Fatalf("show human exit=%d out=%q", code, out)
	}
	d.takeRequests()

	out, errs, code = d.qm(t, "requests", "submit", "--model", "New Model", "--host", "huggingface.co",
		"--repo", "org/new", "--file", "model.gguf", "--license", "MIT",
		"--variant", "Q4_K_M", "--variant", "Q8_0", "--notes", "please add")
	if code != 0 || errs != "" || !strings.Contains(out, "Submitted request req-1") {
		t.Fatalf("submit exit=%d out=%q err=%q", code, out, errs)
	}
	reqs = d.takeRequests()
	if len(reqs) != 1 || reqs[0].Method != http.MethodPost || reqs[0].Path != "/api/requests" {
		t.Fatalf("submit request = %+v", reqs)
	}
	var submitted map[string]any
	if err := json.Unmarshal(reqs[0].Body, &submitted); err != nil {
		t.Fatal(err)
	}
	if submitted["modelName"] != "New Model" || submitted["notes"] != "please add" ||
		submitted["license"].(map[string]any)["spdx"] != "MIT" ||
		submitted["upstream"].(map[string]any)["host"] != "huggingface.co" ||
		len(submitted["wantedVariants"].([]any)) != 2 {
		t.Fatalf("submitted body = %+v", submitted)
	}
	out, _, code = d.qm(t, "requests", "submit", "--model", "X", "--host", "huggingface.co", "--license", "MIT", "--json")
	if code != 0 || !strings.Contains(out, `"merged": false`) {
		t.Fatalf("submit json exit=%d out=%s", code, out)
	}
	d.takeRequests()

	out, errs, code = d.qm(t, "requests", "vote", "req-1")
	if code != 0 || errs != "" || !strings.Contains(out, "3 votes") {
		t.Fatalf("vote exit=%d out=%q err=%q", code, out, errs)
	}
	if reqs := d.takeRequests(); len(reqs) != 1 || reqs[0].Path != "/api/requests/req-1/vote" {
		t.Fatalf("vote request = %+v", reqs)
	}
	out, _, code = d.qm(t, "requests", "vote", "req-1", "--json")
	if code != 0 || !strings.Contains(out, `"votes": 3`) {
		t.Fatalf("vote json exit=%d out=%s", code, out)
	}
	d.takeRequests()

	out, errs, code = d.qm(t, "requests", "report", "req-1", "--reason", "spam", "--note", "duplicate", "--contact", "me@example.invalid")
	if code != 0 || errs != "" || !strings.Contains(out, "Reported req-1") {
		t.Fatalf("report exit=%d out=%q err=%q", code, out, errs)
	}
	if reqs := d.takeRequests(); len(reqs) != 1 || reqs[0].Path != "/api/requests/req-1/report" ||
		!strings.Contains(string(reqs[0].Body), `"note":"duplicate"`) || !strings.Contains(string(reqs[0].Body), `"contact":"me@example.invalid"`) {
		t.Fatalf("report request = %+v", reqs)
	}
	out, _, code = d.qm(t, "requests", "report", "req-1", "--reason", "spam", "--json")
	if code != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("report json exit=%d out=%s", code, out)
	}
	// Usage errors.
	for _, line := range []string{"requests submit", "requests submit --model X --host huggingface.co", "requests report req-1", "requests list --sort nope", "requests list open extra"} {
		if _, errs, code := d.qm(t, strings.Fields(line)...); code != exitUsage || errs == "" {
			t.Errorf("%s: exit=%d err=%q", line, code, errs)
		}
	}
	entries, _ := os.ReadDir(d.dir)
	if len(entries) != 1 || entries[0].Name() != "daemon.json" {
		t.Fatalf("requests wrote files: %v", entries)
	}
}

func TestRequestsRateLimitError(t *testing.T) {
	d := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"anonymous request rate limit exceeded"}`))
	})
	_, errs, code := d.qm(t, "requests", "submit", "--model", "X", "--host", "huggingface.co", "--license", "MIT")
	if code != exitFailed || !strings.Contains(errs, "rate limit") {
		t.Fatalf("rate limit exit=%d err=%q", code, errs)
	}
}
