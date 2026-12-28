package requests

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type testEnv struct {
	t          *testing.T
	clock      *time.Time
	path       string
	store      *Store
	srv        *Server
	h          http.Handler
	adminToken string
}

func bucketFor(seed byte) string {
	b := bytes.Repeat([]byte{seed}, 32)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newTestEnv(t *testing.T, adminToken string) *testEnv {
	t.Helper()
	clock := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "data", "requests.json")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return clock }
	srv, err := New(Config{
		Store:      st,
		AdminToken: adminToken,
		Now:        now,
		HMACKey:    bytes.Repeat([]byte{0x42}, 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &testEnv{t: t, clock: &clock, path: path, store: st, srv: srv, h: srv.Handler(), adminToken: adminToken}
}

func (e *testEnv) do(method, target string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader io.Reader
	switch v := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(v)
	case string:
		reader = strings.NewReader(v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			e.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) doAdmin(method, target, token string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func validCreate(bucket, model string) CreateInput {
	return CreateInput{
		Bucket:    bucket,
		ModelName: model,
		Upstream: Upstream{
			Host: "huggingface.co",
			Repo: "org/" + strings.ToLower(strings.ReplaceAll(model, " ", "-")),
		},
		License:        License{SPDX: "MIT"},
		WantedVariants: []string{"Q4_K_M"},
		Notes:          "Please add this model.",
	}
}

func decodeRequest(t *testing.T, rec *httptest.ResponseRecorder) Request {
	t.Helper()
	var r Request
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return r
}

func TestCreateListVotePrivacyAndPersistence(t *testing.T) {
	env := newTestEnv(t, "admin-secret-token")
	const canary = "QM-REQUESTS-CANARY-72b4c9"
	bucket := bucketFor(1)
	bucket2 := bucketFor(2)
	in := validCreate(bucket, "DeepSeek R1 Distill")
	in.Upstream.Repo = "deepseek-ai/DeepSeek-R1-Distill-Qwen-14B"
	in.Upstream.File = "Q4_K_M/model.gguf"
	in.License = License{SPDX: "MIT", EvidenceURL: "https://huggingface.co/deepseek-ai/DeepSeek-R1-Distill-Qwen-14B/blob/main/LICENSE"}
	in.WantedVariants = []string{"Q4_K_M", "q4_k_m", "Q8_0"}
	in.Notes = "  " + canary + "  "

	var logBuf strings.Builder
	oldLog := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldLog)

	rec := env.do("POST", "/v0/requests", in)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers = %v", rec.Header())
	}
	if strings.Contains(rec.Body.String(), bucket) || strings.Contains(rec.Body.String(), `"bucket"`) {
		t.Fatalf("response leaked anonymous bucket: %s", rec.Body)
	}
	r := decodeRequest(t, rec)
	if r.ID != "req-2026-0001" || r.ModelName != "DeepSeek R1 Distill" || r.Status != StatusOpen ||
		r.Votes != 0 || r.Notes != canary || r.Upstream.Host != "huggingface.co" || r.Upstream.File != "Q4_K_M/model.gguf" ||
		r.License.SPDX != "MIT" || len(r.WantedVariants) != 2 || r.WantedVariants[0] != "Q4_K_M" || r.WantedVariants[1] != "Q8_0" {
		t.Fatalf("unexpected request: %+v", r)
	}
	if r.CreatedAt != env.clock.UTC() || r.UpdatedAt != env.clock.UTC() {
		t.Fatalf("timestamps = %v %v", r.CreatedAt, r.UpdatedAt)
	}

	// Storage is private and never contains the raw anonymous bucket.
	if runtime.GOOS != "windows" {
		st, err := os.Stat(env.path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("data file mode = %v", st.Mode().Perm())
		}
		dirSt, err := os.Stat(filepath.Dir(env.path))
		if err != nil {
			t.Fatal(err)
		}
		if dirSt.Mode().Perm() != 0o700 {
			t.Fatalf("data dir mode = %v", dirSt.Mode().Perm())
		}
	}
	raw, err := os.ReadFile(env.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), bucket) || strings.Contains(string(raw), `"bucket"`) || strings.Contains(string(raw), `"voted"`) {
		t.Fatalf("anonymous bucket/voter state persisted: %s", raw)
	}

	// Public detail/list return aggregate fields only.
	rec = env.do("GET", "/v0/requests/"+r.ID, nil)
	if rec.Code != 200 || decodeRequest(t, rec).ID != r.ID {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	rec = env.do("GET", "/v0/requests?status=open&q=deepseek&sort=votes", nil)
	if rec.Code != 200 {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	var list listResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Requests) != 1 || list.Requests[0].ID != r.ID {
		t.Fatalf("list body = %s err=%v", rec.Body, err)
	}

	// Votes are aggregate-only and deduped per anonymous bucket in memory.
	rec = env.do("POST", "/v0/requests/"+r.ID+"/vote", map[string]string{"bucket": bucket})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"votes":1`) || strings.Contains(rec.Body.String(), bucket) {
		t.Fatalf("vote 1 = %d %s", rec.Code, rec.Body)
	}
	rec = env.do("POST", "/v0/requests/"+r.ID+"/vote", map[string]string{"bucket": bucket})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already voted") {
		t.Fatalf("duplicate vote = %d %s", rec.Code, rec.Body)
	}
	rec = env.do("POST", "/v0/requests/"+r.ID+"/vote", map[string]string{"bucket": bucket2})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"votes":2`) {
		t.Fatalf("vote 2 = %d %s", rec.Code, rec.Body)
	}
	if got := decodeRequest(t, env.do("GET", "/v0/requests/"+r.ID, nil)).Votes; got != 2 {
		t.Fatalf("votes persisted in memory = %d", got)
	}

	// Reports are private; public responses never contain report fields.
	const reportNote = "QM-REPORT-NOTE-5d5e"
	rec = env.do("POST", "/v0/requests/"+r.ID+"/report", map[string]string{
		"bucket": bucket2, "reason": "license question", "note": reportNote, "contact": "contact@example.invalid",
	})
	if rec.Code != http.StatusAccepted || strings.Contains(rec.Body.String(), reportNote) || strings.Contains(rec.Body.String(), "contact@example.invalid") {
		t.Fatalf("report = %d %s", rec.Code, rec.Body)
	}
	if body := env.do("GET", "/v0/requests/"+r.ID, nil).Body.String(); strings.Contains(body, reportNote) || strings.Contains(body, "contact@example.invalid") {
		t.Fatalf("public detail leaked report: %s", body)
	}

	// Reload from disk preserves votes/metadata and request generation.
	reloaded, err := Open(env.path)
	if err != nil {
		t.Fatal(err)
	}
	loaded := reloaded.List()
	if len(loaded) != 1 || loaded[0].Votes != 2 || loaded[0].ID != r.ID || loaded[0].Notes != canary {
		t.Fatalf("reloaded = %+v", loaded)
	}
	reports := reloaded.Reports()
	if len(reports) != 1 || reports[0].RequestID != r.ID || reports[0].Note != reportNote {
		t.Fatalf("reports = %+v", reports)
	}
	// A fresh server can create the next ID.
	env2 := newTestEnv(t, "admin-secret-token")
	rec = env2.do("POST", "/v0/requests", validCreate(bucketFor(3), "Second Model"))
	if rec.Code != 201 {
		t.Fatalf("second create = %d %s", rec.Code, rec.Body)
	}
	if got := decodeRequest(t, rec).ID; got != "req-2026-0001" {
		t.Fatalf("unexpected id %q", got)
	}

	if strings.Contains(logBuf.String(), canary) || strings.Contains(logBuf.String(), bucket) || strings.Contains(logBuf.String(), reportNote) {
		t.Fatalf("request/vote content appeared in logs: %q", logBuf.String())
	}
}

func TestMetadataOnlyValidationAndSanitization(t *testing.T) {
	env := newTestEnv(t, "")
	env.srv.maxBody = 8192

	// Content types that could carry files are rejected.
	for _, ct := range []string{"multipart/form-data; boundary=x", "application/octet-stream", "", "text/plain"} {
		req := httptest.NewRequest("POST", "/v0/requests", strings.NewReader("not json"))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		rec := httptest.NewRecorder()
		env.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("content-type %q status = %d body=%s", ct, rec.Code, rec.Body)
		}
	}

	// Unknown upload-like fields are rejected by strict decoding.
	raw := `{"bucket":"` + bucketFor(4) + `","modelName":"M","upstream":{"host":"huggingface.co","repo":"org/m"},"license":{"spdx":"MIT"},"wantedVariants":[],"notes":"","file":"base64data"}`
	rec := env.do("POST", "/v0/requests", raw)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid JSON body") {
		t.Fatalf("unknown field = %d %s", rec.Code, rec.Body)
	}

	// Oversize bodies fail closed.
	huge := validCreate(bucketFor(4), "Big")
	huge.Notes = strings.Repeat("a", 9000)
	rec = env.do("POST", "/v0/requests", huge)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize body = %d %s", rec.Code, rec.Body)
	}

	// Control characters are stripped; notes are plain text in JSON.
	clean := validCreate(bucketFor(5), "Model\x00 \x1bName")
	clean.Upstream.Repo = "org/sanitized-model"
	clean.Notes = "line1\r\n<script>alert(1)</script>\x07"
	rec = env.do("POST", "/v0/requests", clean)
	if rec.Code != http.StatusCreated {
		t.Fatalf("sanitize create = %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "<script>") {
		t.Fatalf("response contained unescaped script text: %s", rec.Body)
	}
	got := decodeRequest(t, rec)
	if got.ModelName != "Model Name" || got.Notes != "line1\n<script>alert(1)</script>" {
		t.Fatalf("sanitized fields = %q %q", got.ModelName, got.Notes)
	}
	if strings.ContainsAny(got.ModelName+got.Notes, "\x00\x1b\x07\r") {
		t.Fatalf("control characters survived: %q %q", got.ModelName, got.Notes)
	}

	// Invalid metadata never reaches the store.
	bad := []struct {
		name string
		mut  func(*CreateInput)
	}{
		{"no model name", func(in *CreateInput) { in.ModelName = "  " }},
		{"no variant slash", func(in *CreateInput) { in.Upstream.Repo = "single" }},
		{"traversal repo", func(in *CreateInput) { in.Upstream.Repo = "org/../bad" }},
		{"no repo or url", func(in *CreateInput) { in.Upstream.Repo = "" }},
		{"http url", func(in *CreateInput) { in.Upstream.URL = "http://huggingface.co/org/m" }},
		{"localhost url", func(in *CreateInput) { in.Upstream.URL = "https://localhost/org/m" }},
		{"private ip", func(in *CreateInput) { in.Upstream.Host = "127.0.0.1" }},
		{"host mismatch", func(in *CreateInput) {
			in.Upstream.URL = "https://example.com/org/m"
			in.Upstream.Host = "huggingface.co"
		}},
		{"credentials url", func(in *CreateInput) { in.Upstream.URL = "https://user:pass@huggingface.co/x" }},
		{"bad spdx", func(in *CreateInput) { in.License.SPDX = "not a license!" }},
		{"missing spdx", func(in *CreateInput) { in.License.SPDX = "" }},
		{"http evidence", func(in *CreateInput) { in.License.EvidenceURL = "http://huggingface.co/license" }},
		{"bad file", func(in *CreateInput) { in.Upstream.File = "../secret.gguf" }},
		{"bad variant", func(in *CreateInput) { in.WantedVariants = []string{"Q4 K"} }},
		{"too many variants", func(in *CreateInput) {
			in.WantedVariants = []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8", "a9", "a10", "a11", "a12", "a13"}
		}},
		{"notes too long", func(in *CreateInput) { in.Notes = strings.Repeat("a", 2001) }},
	}
	for i, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			in := validCreate(bucketFor(byte(10+i)), "Bad Model")
			tc.mut(&in)
			rec := env.do("POST", "/v0/requests", in)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
			}
		})
	}
	if got := len(env.store.List()); got != 1 {
		t.Fatalf("invalid requests stored: %d", got)
	}

	// URL-only requests with derived host are accepted.
	urlOnly := validCreate(bucketFor(40), "URL Model")
	urlOnly.Upstream = Upstream{URL: "https://huggingface.co/org/model/resolve/abc/model.gguf"}
	rec = env.do("POST", "/v0/requests", urlOnly)
	if rec.Code != 201 || decodeRequest(t, rec).Upstream.Host != "huggingface.co" {
		t.Fatalf("url-only create = %d %s", rec.Code, rec.Body)
	}
}

func TestDedupeMergeAndCursorPagination(t *testing.T) {
	env := newTestEnv(t, "admin")
	b1 := bucketFor(1)
	b2 := bucketFor(2)

	first := validCreate(b1, "Qwen3 8B")
	first.Upstream.Repo = "Qwen/Qwen3-8B-GGUF"
	first.WantedVariants = []string{"Q8_0"}
	rec := env.do("POST", "/v0/requests", first)
	if rec.Code != 201 {
		t.Fatalf("first create = %d %s", rec.Code, rec.Body)
	}
	r1 := decodeRequest(t, rec)
	rec = env.do("POST", "/v0/requests/"+r1.ID+"/vote", map[string]string{"bucket": b2})
	if rec.Code != 200 {
		t.Fatalf("vote = %d %s", rec.Code, rec.Body)
	}

	*env.clock = env.clock.Add(time.Minute)
	dup := validCreate(b2, "qwen3 8b") // different display name
	dup.Upstream.Host = "HuggingFace.co"
	dup.Upstream.Repo = "qwen/qwen3-8B-GGUF.git"
	dup.Upstream.URL = "https://huggingface.co/Qwen/Qwen3-8B-GGUF/resolve/abc/model.gguf"
	dup.WantedVariants = []string{"q4_k_m"}
	dup.License.SPDX = "mit"
	dup.Notes = "second note"
	rec = env.do("POST", "/v0/requests", dup)
	if rec.Code != http.StatusOK {
		t.Fatalf("duplicate create = %d %s", rec.Code, rec.Body)
	}
	merged := decodeRequest(t, rec)
	if merged.ID != r1.ID || merged.Votes != 1 || merged.ModelName != r1.ModelName || merged.Notes != r1.Notes ||
		len(merged.WantedVariants) != 2 || merged.WantedVariants[0] != "Q8_0" || merged.WantedVariants[1] != "q4_k_m" ||
		!merged.UpdatedAt.After(r1.UpdatedAt) || !merged.CreatedAt.Equal(r1.CreatedAt) {
		t.Fatalf("merged = %+v (r1=%+v)", merged, r1)
	}

	// Different file is a distinct model variant request.
	other := validCreate(b1, "Qwen3 8B")
	other.Upstream.Repo = "Qwen/Qwen3-8B-GGUF"
	other.Upstream.File = "Q4_K_M/model.gguf"
	other.WantedVariants = []string{"Q8_0"}
	rec = env.do("POST", "/v0/requests", other)
	if rec.Code != 201 || decodeRequest(t, rec).ID == r1.ID {
		t.Fatalf("different file create = %d %s", rec.Code, rec.Body)
	}

	// Declined canonical requests do not absorb new requests.
	declined := validCreate(b1, "Declined Model")
	declined.Upstream.Repo = "org/declined"
	rec = env.do("POST", "/v0/requests", declined)
	if rec.Code != 201 {
		t.Fatalf("declined setup = %d %s", rec.Code, rec.Body)
	}
	decID := decodeRequest(t, rec).ID
	patch := AdminPatch{Status: strPtr(StatusDeclined), StatusNote: strPtr("not redistributable")}
	if rec = env.doAdmin("PATCH", "/v0/requests/"+decID, "admin", patch); rec.Code != 200 {
		t.Fatalf("decline patch = %d %s", rec.Code, rec.Body)
	}
	reRequest := validCreate(b1, "Declined Model")
	reRequest.Upstream.Repo = "org/declined"
	rec = env.do("POST", "/v0/requests", reRequest)
	if rec.Code != 201 {
		t.Fatalf("rerequest = %d %s", rec.Code, rec.Body)
	}

	// Add enough requests for pagination and sorting.
	for _, name := range []string{"Alpha Model", "Beta Model", "Gamma Model"} {
		in := validCreate(b1, name)
		in.Upstream.Repo = "org/" + strings.ToLower(strings.ReplaceAll(name, " ", "-"))
		if rec := env.do("POST", "/v0/requests", in); rec.Code != 201 {
			t.Fatalf("seed %s = %d %s", name, rec.Code, rec.Body)
		}
	}
	rec = env.do("GET", "/v0/requests?status=open&sort=votes&limit=2", nil)
	if rec.Code != 200 {
		t.Fatalf("page1 = %d %s", rec.Code, rec.Body)
	}
	var page1 listResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &page1); err != nil {
		t.Fatal(err)
	}
	if len(page1.Requests) != 2 || page1.Requests[0].ID != r1.ID || page1.NextCursor == "" {
		t.Fatalf("page1 = %+v", page1)
	}
	rec = env.do("GET", "/v0/requests?status=open&sort=votes&limit=2&cursor="+page1.NextCursor, nil)
	var page2 listResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &page2); err != nil || len(page2.Requests) == 0 {
		t.Fatalf("page2 = %d %s err=%v", rec.Code, rec.Body, err)
	}
	seen := map[string]bool{}
	for _, r := range append(page1.Requests, page2.Requests...) {
		if seen[r.ID] {
			t.Fatalf("duplicate across pages: %s", r.ID)
		}
		seen[r.ID] = true
	}
	for _, bad := range []string{
		"/v0/requests?limit=0",
		"/v0/requests?limit=101",
		"/v0/requests?sort=new",
		"/v0/requests?status=pending",
		"/v0/requests?cursor=!!!",
		"/v0/requests?q=" + strings.Repeat("x", 201),
	} {
		if rec := env.do("GET", bad, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s", bad, rec.Code, rec.Body)
		}
	}
	rec = env.do("GET", "/v0/requests?status=declined", nil)
	var declinedList listResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &declinedList); err != nil || len(declinedList.Requests) != 1 || declinedList.Requests[0].ID != decID {
		t.Fatalf("status filter = %s err=%v", rec.Body, err)
	}
	rec = env.do("GET", "/v0/requests?q=gamma", nil)
	var searchList listResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &searchList); err != nil || len(searchList.Requests) != 1 || searchList.Requests[0].ModelName != "Gamma Model" {
		t.Fatalf("search = %s err=%v", rec.Body, err)
	}
}

func timePtr(t time.Time) *time.Time { return &t }
func strPtr(s string) *string        { return &s }

func TestAnonymousRateLimitsAndDayRollover(t *testing.T) {
	env := newTestEnv(t, "")
	b := bucketFor(7)
	for i := 0; i < maxOpenPerBucketPerDay; i++ {
		in := validCreate(b, "Model "+string(rune('A'+i)))
		in.Upstream.Repo = "org/model-" + string(rune('a'+i))
		if rec := env.do("POST", "/v0/requests", in); rec.Code != 201 {
			t.Fatalf("create %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	over := validCreate(b, "Over Limit")
	over.Upstream.Repo = "org/over"
	if rec := env.do("POST", "/v0/requests", over); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("21st create = %d %s", rec.Code, rec.Body)
	}
	// Next UTC day resets the daily anonymous bucket state.
	*env.clock = env.clock.Add(24 * time.Hour)
	if rec := env.do("POST", "/v0/requests", over); rec.Code != 201 {
		t.Fatalf("next-day create = %d %s", rec.Code, rec.Body)
	}

	// Vote/report caps and invalid bucket syntax.
	env.srv.limiter.perBucket.votes = 2
	ids := []string{}
	for i := 0; i < 3; i++ {
		in := validCreate(bucketFor(byte(20+i)), "Vote Target "+string(rune('A'+i)))
		in.Upstream.Repo = "org/vote-" + string(rune('a'+i))
		rec := env.do("POST", "/v0/requests", in)
		if rec.Code != 201 {
			t.Fatalf("vote target create = %d %s", rec.Code, rec.Body)
		}
		ids = append(ids, decodeRequest(t, rec).ID)
	}
	vb := bucketFor(8)
	for i := 0; i < 2; i++ {
		if rec := env.do("POST", "/v0/requests/"+ids[i]+"/vote", map[string]string{"bucket": vb}); rec.Code != 200 {
			t.Fatalf("vote %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	if rec := env.do("POST", "/v0/requests/"+ids[2]+"/vote", map[string]string{"bucket": vb}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("vote over cap = %d %s", rec.Code, rec.Body)
	}
	if rec := env.do("POST", "/v0/requests/"+ids[0]+"/vote", map[string]string{"bucket": vb}); rec.Code != http.StatusConflict {
		t.Fatalf("repeat vote = %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []string{"", "short", strings.Repeat("A", 200)} {
		if rec := env.do("POST", "/v0/requests/"+ids[0]+"/vote", map[string]string{"bucket": bad}); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad bucket %q = %d %s", bad, rec.Code, rec.Body)
		}
	}

	env.srv.limiter.perBucket.reports = 2
	rb := bucketFor(9)
	for i := 0; i < 2; i++ {
		rec := env.do("POST", "/v0/requests/"+ids[0]+"/report", map[string]string{"bucket": rb, "reason": "spam"})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("report %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	if rec := env.do("POST", "/v0/requests/"+ids[0]+"/report", map[string]string{"bucket": rb, "reason": "spam"}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("report over cap = %d %s", rec.Code, rec.Body)
	}
}

func TestAdminPatchReviewGatesAndVotesAdvisory(t *testing.T) {
	env := newTestEnv(t, "admin-secret-token")
	in := validCreate(bucketFor(30), "Review Model")
	in.Upstream.Repo = "org/review"
	rec := env.do("POST", "/v0/requests", in)
	if rec.Code != 201 {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	id := decodeRequest(t, rec).ID
	for i := byte(31); i < 35; i++ {
		if rec := env.do("POST", "/v0/requests/"+id+"/vote", map[string]string{"bucket": bucketFor(i)}); rec.Code != 200 {
			t.Fatalf("vote = %d %s", rec.Code, rec.Body)
		}
	}
	// Votes alone never accept or publish a request.
	afterVotes := decodeRequest(t, env.do("GET", "/v0/requests/"+id, nil))
	if afterVotes.Votes != 4 || afterVotes.Status != StatusOpen || len(afterVotes.Manifests) != 0 {
		t.Fatalf("votes changed review state: %+v", afterVotes)
	}

	if rec := env.doAdmin("PATCH", "/v0/requests/"+id, "", map[string]any{"status": "under_review"}); rec.Code != 401 {
		t.Fatalf("unauthenticated patch = %d %s", rec.Code, rec.Body)
	}
	if rec := env.doAdmin("PATCH", "/v0/requests/"+id, "wrong", map[string]any{"status": "under_review"}); rec.Code != 401 {
		t.Fatalf("wrong token patch = %d %s", rec.Code, rec.Body)
	}
	if rec := env.doAdmin("PATCH", "/v0/requests/"+id, "admin-secret-token", map[string]any{}); rec.Code != 400 {
		t.Fatalf("empty patch = %d %s", rec.Code, rec.Body)
	}
	rec = env.doAdmin("PATCH", "/v0/requests/"+id, "admin-secret-token", map[string]any{
		"status": "under_review", "statusNote": "checking license\x00 and provenance\n",
	})
	if rec.Code != 200 {
		t.Fatalf("review patch = %d %s", rec.Code, rec.Body)
	}
	review := decodeRequest(t, rec)
	if review.Status != StatusUnderReview || review.StatusNote != "checking license  and provenance" || review.Votes != 4 {
		t.Fatalf("reviewed = %+v", review)
	}

	for _, body := range []map[string]any{
		{"status": "bogus"},
		{"status": "duplicate"},
		{"status": "duplicate", "duplicateOf": id},
		{"status": "duplicate", "duplicateOf": "req-2026-9999"},
		{"status": "accepted"},
		{"manifests": []map[string]any{{"manifest": "not-a-digest"}}},
	} {
		if rec := env.doAdmin("PATCH", "/v0/requests/"+id, "admin-secret-token", body); rec.Code != 400 {
			t.Fatalf("bad patch %v = %d %s", body, rec.Code, rec.Body)
		}
	}

	// Duplicate target validation and status change.
	second := validCreate(bucketFor(36), "Second Review")
	second.Upstream.Repo = "org/second"
	rec = env.do("POST", "/v0/requests", second)
	if rec.Code != 201 {
		t.Fatalf("second create = %d %s", rec.Code, rec.Body)
	}
	secondID := decodeRequest(t, rec).ID
	rec = env.doAdmin("PATCH", "/v0/requests/"+secondID, "admin-secret-token", map[string]any{
		"status": "duplicate", "duplicateOf": id,
	})
	if rec.Code != 200 || decodeRequest(t, rec).DuplicateOf != id {
		t.Fatalf("duplicate patch = %d %s", rec.Code, rec.Body)
	}
	rec = env.doAdmin("PATCH", "/v0/requests/"+secondID, "admin-secret-token", map[string]any{"status": "under_review"})
	if rec.Code != 200 || decodeRequest(t, rec).DuplicateOf != "" {
		t.Fatalf("leaving duplicate = %d %s", rec.Code, rec.Body)
	}

	// Accept requires a linked signed-manifest digest; request service only
	// stores the link and never publishes/serves model files.
	digest := "man:" + strings.Repeat("a", 64)
	rec = env.doAdmin("PATCH", "/v0/requests/"+id, "admin-secret-token", map[string]any{
		"status":    "accepted",
		"manifests": []map[string]any{{"manifest": digest, "variants": []string{"Q4_K_M", "q4_k_m"}}},
	})
	if rec.Code != 200 {
		t.Fatalf("accept patch = %d %s", rec.Code, rec.Body)
	}
	accepted := decodeRequest(t, rec)
	if accepted.Status != StatusAccepted || len(accepted.Manifests) != 1 || accepted.Manifests[0].Manifest != digest ||
		len(accepted.Manifests[0].Variants) != 1 || accepted.Manifests[0].Variants[0] != "Q4_K_M" || accepted.Votes != 4 {
		t.Fatalf("accepted = %+v", accepted)
	}
	// Later decline/tombstone changes status but leaves local links intact.
	rec = env.doAdmin("PATCH", "/v0/requests/"+id, "admin-secret-token", map[string]any{"status": "tombstoned", "statusNote": "upstream takedown"})
	if rec.Code != 200 || decodeRequest(t, rec).Status != StatusTombstoned {
		t.Fatalf("tombstone patch = %d %s", rec.Code, rec.Body)
	}

	// Admin reports endpoint requires token, returns reports privately.
	if rec := env.doAdmin("GET", "/v0/admin/reports", "", map[string]any{}); rec.Code != 401 {
		// GET helper sends body; still exercises auth.
		t.Fatalf("unauth reports = %d %s", rec.Code, rec.Body)
	}
	rec = env.do("POST", "/v0/requests/"+id+"/report", map[string]string{"bucket": bucketFor(37), "reason": "legal", "note": "private note"})
	if rec.Code != 202 {
		t.Fatalf("report = %d %s", rec.Code, rec.Body)
	}
	req := httptest.NewRequest("GET", "/v0/admin/reports", nil)
	req.Header.Set("Authorization", "Bearer admin-secret-token")
	w := httptest.NewRecorder()
	env.h.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "private note") || !strings.Contains(w.Body.String(), `"requestId":"`+id+`"`) {
		t.Fatalf("admin reports = %d %s", w.Code, w.Body)
	}

	// With no admin token configured, admin routes are not exposed.
	noAdmin := newTestEnv(t, "")
	rec = noAdmin.do("POST", "/v0/requests", validCreate(bucketFor(38), "No Admin"))
	if rec.Code != 201 {
		t.Fatalf("setup no admin = %d %s", rec.Code, rec.Body)
	}
	naID := decodeRequest(t, rec).ID
	if rec := noAdmin.doAdmin("PATCH", "/v0/requests/"+naID, "anything", map[string]any{"status": "declined"}); rec.Code != http.StatusNotFound {
		t.Fatalf("disabled admin patch = %d %s", rec.Code, rec.Body)
	}
	if rec := noAdmin.doAdmin("GET", "/v0/admin/reports", "anything", map[string]any{}); rec.Code != http.StatusNotFound {
		t.Fatalf("disabled reports = %d %s", rec.Code, rec.Body)
	}
}

func TestStoreOpenErrors(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("accepted empty path")
	}
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(bad); err == nil {
		t.Fatal("accepted invalid JSON")
	}
	ver := filepath.Join(dir, "version.json")
	if err := os.WriteFile(ver, []byte(`{"version":99,"requests":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ver); err == nil {
		t.Fatal("accepted unsupported version")
	}
	dup := filepath.Join(dir, "dup.json")
	if err := os.WriteFile(dup, []byte(`{"version":1,"requests":[{"id":"req-2026-0001"},{"id":"req-2026-0001"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dup); err == nil {
		t.Fatal("accepted duplicate IDs")
	}
	if _, err := New(Config{}); err == nil {
		t.Fatal("accepted missing store")
	}
}

func TestAnswerReportPrivacyValidationAndAdminQueue(t *testing.T) {
	env := newTestEnv(t, "admin-secret-token")
	bucket := bucketFor(60)
	const note = "QM-ANSWER-REPORT-NOTE-2b91"
	rec := env.do("POST", "/v0/answers/report", map[string]string{
		"bucket": bucket, "model": "qwen3-8b-q4km", "reason": "harmful content",
		"note": note, "contact": "contact@example.invalid",
	})
	if rec.Code != http.StatusAccepted ||
		strings.Contains(rec.Body.String(), note) || strings.Contains(rec.Body.String(), "contact@example.invalid") {
		t.Fatalf("answer report = %d %s", rec.Code, rec.Body)
	}
	// Unknown prompt/reply fields are rejected, not stored or echoed.
	for _, body := range []map[string]any{
		{"bucket": bucketFor(61), "model": "qwen3-8b-q4km", "reason": "harmful", "prompt": "QM-PROMPT-CANARY"},
		{"bucket": bucketFor(62), "model": "bad model!", "reason": "harmful"},
		{"bucket": bucketFor(63), "model": "qwen3-8b-q4km", "reason": ""},
	} {
		rec := env.do("POST", "/v0/answers/report", body)
		if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "QM-PROMPT-CANARY") {
			t.Fatalf("bad answer report %+v = %d %s", body, rec.Code, rec.Body)
		}
	}
	if rec := env.do("POST", "/v0/answers/report", map[string]string{
		"bucket": "not-a-bucket", "model": "qwen3-8b-q4km", "reason": "harmful",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad bucket = %d %s", rec.Code, rec.Body)
	}

	// Admin queue exposes the answer metadata and optional note only with the token.
	req := httptest.NewRequest("GET", "/v0/admin/reports", nil)
	req.Header.Set("Authorization", "Bearer admin-secret-token")
	w := httptest.NewRecorder()
	env.h.ServeHTTP(w, req)
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, `"kind":"answer"`) ||
		!strings.Contains(body, `"model":"qwen3-8b-q4km"`) ||
		!strings.Contains(body, `"reason":"harmful content"`) || !strings.Contains(body, note) ||
		!strings.Contains(body, "contact@example.invalid") {
		t.Fatalf("admin answer reports = %d %s", w.Code, body)
	}
	// Persistence keeps the answer report and does not create a request record.
	reloaded, err := Open(env.path)
	if err != nil {
		t.Fatal(err)
	}
	reports := reloaded.Reports()
	if len(reports) != 1 || reports[0].Kind != ReportKindAnswer || reports[0].RequestID != "" ||
		reports[0].Model != "qwen3-8b-q4km" || reports[0].Note != note {
		t.Fatalf("reloaded answer reports = %+v", reports)
	}
	if got := reloaded.List(); len(got) != 0 {
		t.Fatalf("answer report created a request record: %+v", got)
	}

	limited := newTestEnv(t, "")
	limited.srv.limiter.perBucket.reports = 1
	for i := 0; i < 2; i++ {
		rec := limited.do("POST", "/v0/answers/report", map[string]string{
			"bucket": bucketFor(64), "model": "qwen3-8b-q4km", "reason": "spam",
		})
		want := http.StatusAccepted
		if i == 1 {
			want = http.StatusTooManyRequests
		}
		if rec.Code != want {
			t.Fatalf("answer report %d = %d %s", i, rec.Code, rec.Body)
		}
	}
}

func TestHealthStatsAndHeaders(t *testing.T) {
	env := newTestEnv(t, "")
	rec := env.do("GET", "/healthz", nil)
	if rec.Code != 200 || rec.Body.String() != "ok\n" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("health = %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = env.do("POST", "/v0/requests", validCreate(bucketFor(50), "Stats Model"))
	if rec.Code != 201 {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	rec = env.do("GET", "/v0/stats", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"requests":1`) || !strings.Contains(rec.Body.String(), `"open":1`) {
		t.Fatalf("stats = %d %s", rec.Code, rec.Body)
	}
	if rec := env.do("GET", "/v0/requests/missing", nil); rec.Code != 404 {
		t.Fatalf("missing detail = %d", rec.Code)
	}
	if rec := env.do("POST", "/v0/requests/missing/vote", map[string]string{"bucket": bucketFor(51)}); rec.Code != 404 {
		t.Fatalf("missing vote = %d", rec.Code)
	}
	if rec := env.do("POST", "/v0/requests/missing/report", map[string]string{"bucket": bucketFor(51), "reason": "spam"}); rec.Code != 404 {
		t.Fatalf("missing report = %d", rec.Code)
	}
}

func TestCreateAcceptsEmbeddingClass(t *testing.T) {
	env := newTestEnv(t, "")
	in := validCreate(bucketFor(40), "nomic-embed")
	in.Class = "embedding"
	rec := env.do("POST", "/v0/requests", in)
	if rec.Code != 200 && rec.Code != 201 {
		t.Fatalf("embedding class rejected: %d %s", rec.Code, rec.Body)
	}
	var created struct {
		Class string `json:"class"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Class != "embedding" {
		t.Fatalf("class=%q", created.Class)
	}
	bad := validCreate(bucketFor(41), "bad")
	bad.Class = "reranker"
	if rec := env.do("POST", "/v0/requests", bad); rec.Code == 200 {
		t.Fatalf("accepted unknown class: %s", rec.Body)
	}
	chat := validCreate(bucketFor(42), "chat model")
	chat.Class = "chat"
	if rec := env.do("POST", "/v0/requests", chat); rec.Code != 200 && rec.Code != 201 {
		t.Fatalf("chat class rejected: %s", rec.Body)
	}
}

func (e *testEnv) from(address, target string, body any) int {
	e.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", address)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec.Code
}

func freshBucket(n int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("bucket-%020d", n)))
}

func TestNewBucketsDoNotAvoidTheAddressLimits(t *testing.T) {
	env := newTestEnv(t, "")
	env.srv.trustProxy = true
	const attacker, visitor = "192.0.2.1", "192.0.2.2"
	n := 0
	accepted := func(address, target string, tries int, body func(bucket string, i int) any) int {
		ok := 0
		for i := range tries {
			n++
			switch code := env.from(address, target, body(freshBucket(n), i)); code {
			case http.StatusOK, http.StatusCreated, http.StatusAccepted:
				ok++
			case http.StatusTooManyRequests:
			default:
				t.Fatalf("%s = %d", target, code)
			}
		}
		return ok
	}
	create := func(bucket string, i int) any { return validCreate(bucket, fmt.Sprintf("Model %d", n)) }
	vote := func(bucket string, _ int) any { return voteInput{Bucket: bucket} }
	report := func(bucket string, _ int) any { return reportInput{Bucket: bucket, Reason: "spam"} }
	id := func(i int) string { return env.store.List()[i].ID }

	if got := accepted(attacker, "/v0/requests", 60, create); got != maxOpenPerAddressPerDay {
		t.Errorf("one address created %d requests", got)
	}
	if got := accepted(attacker, "/v0/requests/"+id(0)+"/vote", 20, vote); got != maxVotesPerAddressPerRequestADay {
		t.Errorf("one address voted %d times for one request", got)
	}
	if got := accepted(attacker, "/v0/requests/"+id(0)+"/report", 60, report); got != maxReportsPerAddressPerDay {
		t.Errorf("one address sent %d reports", got)
	}
	for _, target := range []struct {
		path string
		body func(string, int) any
	}{{"/v0/requests", create}, {"/v0/requests/" + id(0) + "/vote", vote}, {"/v0/requests/" + id(0) + "/report", report}} {
		if accepted(visitor, target.path, 1, target.body) != 1 {
			t.Errorf("another visitor was refused at %s", target.path)
		}
	}
	*env.clock = env.clock.Add(24 * time.Hour)
	if accepted(attacker, "/v0/requests", 1, create) != 1 {
		t.Error("limits did not reset the next day")
	}
}

func TestManyAddressesCannotFillTheBoardInOneDay(t *testing.T) {
	env := newTestEnv(t, "")
	env.srv.trustProxy = true
	env.srv.limiter.maxCreates = 5
	for i := range 5 {
		address := fmt.Sprintf("192.0.2.%d", i+1)
		body := validCreate(freshBucket(100+i), fmt.Sprintf("Model %d", i))
		if code := env.from(address, "/v0/requests", body); code != http.StatusCreated {
			t.Fatalf("address %d create = %d", i+1, code)
		}
	}
	blocked := validCreate(freshBucket(200), "One More Model")
	if code := env.from("192.0.2.99", "/v0/requests", blocked); code != http.StatusTooManyRequests {
		t.Fatalf("new address over global cap = %d", code)
	}
	if got := len(env.srv.limiter.addresses); got != 5 {
		t.Fatalf("%d address states after global refusal, want 5", got)
	}
	if got := len(env.store.List()); got != 5 {
		t.Fatalf("%d requests stored, want 5", got)
	}
	*env.clock = env.clock.Add(24 * time.Hour)
	if code := env.from("192.0.2.99", "/v0/requests", blocked); code != http.StatusCreated {
		t.Fatalf("next-day create = %d", code)
	}
}

func TestForwardedAddressIsIgnoredWithoutAProxy(t *testing.T) {
	env := newTestEnv(t, "")
	env.srv.limiter.perAddr.creates = 1
	if code := env.from("192.0.2.1", "/v0/requests", validCreate(freshBucket(1), "One")); code != http.StatusCreated {
		t.Fatalf("first = %d", code)
	}
	if code := env.from("192.0.2.2", "/v0/requests", validCreate(freshBucket(2), "Two")); code != http.StatusTooManyRequests {
		t.Fatalf("forged address = %d", code)
	}
}

func TestFullLimiterStillServesNewClients(t *testing.T) {
	l, err := newLimiter(nil)
	if err != nil {
		t.Fatal(err)
	}
	l.maxStates = 3
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	for i := range 10 {
		c, err := l.clientFor(freshBucket(i), fmt.Sprint("192.0.2.", i))
		if err != nil {
			t.Fatal(err)
		}
		if !l.allowCreate(c, now.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("client %d refused", i)
		}
	}
	if len(l.buckets) != 3 || len(l.addresses) != 3 {
		t.Fatalf("%d buckets, %d addresses", len(l.buckets), len(l.addresses))
	}
	l.forgetPastDays(now.Add(12 * time.Hour))
	if len(l.buckets) != 0 || len(l.addresses) != 0 {
		t.Fatal("counts kept after their day ended")
	}
}

func TestBoardStopsGrowingWhenFull(t *testing.T) {
	env := newTestEnv(t, "")
	for i := range maxOpenRequests {
		env.store.data.Requests = append(env.store.data.Requests, Request{ID: fmt.Sprint("r", i), Status: StatusOpen, ModelName: fmt.Sprint("m", i)})
	}
	env.store.data.Reports = make([]Report, maxReports)
	if rec := env.do(http.MethodPost, "/v0/requests", validCreate(freshBucket(1), "New")); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("create = %d %s", rec.Code, rec.Body)
	}
	if rec := env.do(http.MethodPost, "/v0/requests/r0/report", reportInput{Bucket: freshBucket(1), Reason: "spam"}); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("report = %d %s", rec.Code, rec.Body)
	}
	env.store.data.Requests[0].Status = StatusDeclined
	if rec := env.do(http.MethodPost, "/v0/requests", validCreate(freshBucket(1), "New")); rec.Code != http.StatusCreated {
		t.Errorf("create after a review = %d %s", rec.Code, rec.Body)
	}
}
