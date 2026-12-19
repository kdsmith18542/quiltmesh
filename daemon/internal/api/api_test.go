package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

type fakeDownloads struct {
	mu   sync.Mutex
	jobs map[string]download.Job
}

func newFakeDownloads() *fakeDownloads { return &fakeDownloads{jobs: map[string]download.Job{}} }

func (f *fakeDownloads) Start(id string) (download.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	job := download.Job{ModelID: id, Status: download.StatusDownloading, Progress: 10, TotalBytes: 100}
	f.jobs[id] = job
	return job, nil
}
func (f *fakeDownloads) Pause(id string) (download.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	job, ok := f.jobs[id]
	if !ok {
		return download.Job{}, errors.New("no job")
	}
	job.Status = download.StatusPaused
	f.jobs[id] = job
	return job, nil
}
func (f *fakeDownloads) Cancel(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.jobs, id)
	return nil
}
func (f *fakeDownloads) RemoveLocal(id string) error {
	_ = f.Cancel(id)
	return nil
}
func (f *fakeDownloads) Job(id string) (download.Job, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	return j, ok
}
func (f *fakeDownloads) Jobs() []download.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]download.Job, 0, len(f.jobs))
	for _, j := range f.jobs {
		out = append(out, j)
	}
	return out
}

type fakeExecutor struct {
	mu       sync.Mutex
	calls    int
	messages []infer.Message
	path     string
	err      error
}

func (f *fakeExecutor) Chat(ctx context.Context, modelID, modelPath string, messages []infer.Message, onDelta func(string) error) error {
	f.mu.Lock()
	f.calls++
	f.messages = append([]infer.Message(nil), messages...)
	f.path = modelPath
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if err := onDelta("Hello "); err != nil {
		return err
	}
	return onDelta("world")
}

type testEnv struct {
	srv *Server
	st  *store.Store
	dl  *fakeDownloads
	ex  *fakeExecutor
	dir string
}

func setup(t *testing.T) testEnv {
	t.Helper()
	return setupWithRequests(t, "")
}

func setupWithRequests(t *testing.T, requestsURL string) testEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	dl := newFakeDownloads()
	ex := &fakeExecutor{}
	srv, err := New(Config{
		Catalog:        entries,
		Store:          st,
		Downloads:      dl,
		Executor:       ex,
		Token:          "test-token",
		AllowedHosts:   []string{"127.0.0.1:8791"},
		AllowedOrigins: []string{"http://127.0.0.1:1420", "tauri://localhost"},
		Device:         hardware.Profile{OS: "linux", Arch: "amd64", CPUCores: 4, RAMTotalBytes: 8 << 30},
		ValidateModel:  func(string) error { return nil },
		RequestsURL:    requestsURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	return testEnv{srv: srv, st: st, dl: dl, ex: ex, dir: dir}
}

func request(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestGuards(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()

	// Valid request
	if w := request(h, http.MethodGet, "/api/status", ""); w.Code != http.StatusOK {
		t.Fatalf("valid status = %d body=%s", w.Code, w.Body)
	}
	// Missing token
	r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	r.Host = "127.0.0.1:8791"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("missing token = %d", w.Code)
	}
	// Bad host even with token
	r = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	r.Host = "evil.example:8791"
	r.Header.Set("Authorization", "Bearer test-token")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusMisdirectedRequest {
		t.Fatalf("bad host = %d", w.Code)
	}
	// Foreign origin rejected
	r = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Authorization", "Bearer test-token")
	r.Header.Set("Origin", "http://evil.example")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("foreign origin = %d", w.Code)
	}
	// Allowed origin preflight does not require token, gets CORS headers
	r = httptest.NewRequest(http.MethodOptions, "/api/status", nil)
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Origin", "http://127.0.0.1:1420")
	r.Header.Set("Access-Control-Request-Method", "GET")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "http://127.0.0.1:1420" {
		t.Fatalf("preflight = %d headers=%v", w.Code, w.Header())
	}
	// Allowed origin normal request echoes CORS origin
	r = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Authorization", "Bearer test-token")
	r.Header.Set("Origin", "tauri://localhost")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Header().Get("Access-Control-Allow-Origin") != "tauri://localhost" {
		t.Fatalf("tauri origin = %d headers=%v", w.Code, w.Header())
	}
}

func TestCatalogAndDownloads(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()
	w := request(h, http.MethodGet, "/api/catalog", "")
	if w.Code != http.StatusOK {
		t.Fatalf("catalog = %d %s", w.Code, w.Body)
	}
	var views []ModelView
	if err := json.Unmarshal(w.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 2 || views[0].SizeBytes == 0 || views[0].Downloaded {
		t.Fatalf("catalog views = %+v", views)
	}
	w = request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/download", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("start download = %d %s", w.Code, w.Body)
	}
	w = request(h, http.MethodGet, "/api/catalog", "")
	if !strings.Contains(w.Body.String(), `"job"`) {
		t.Fatalf("catalog missing job status: %s", w.Body)
	}
	w = request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/pause", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"paused"`) {
		t.Fatalf("pause = %d %s", w.Code, w.Body)
	}
	w = request(h, http.MethodGet, "/api/downloads", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"jobs"`) || !strings.Contains(w.Body.String(), `"library"`) {
		t.Fatalf("downloads = %d %s", w.Code, w.Body)
	}
	w = request(h, http.MethodPost, "/api/models/nope/download", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown model download = %d", w.Code)
	}
}

func TestSettingsOnlyLowerCaps(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()
	cur := env.st.Donation()
	cur.SharedMode = true
	cur.Seeding = true
	cur.UploadCapPct = 5
	body, _ := json.Marshal(cur)
	w := request(h, http.MethodPut, "/api/settings", string(body))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"uploadCapPct":5`) || !strings.Contains(w.Body.String(), `"sharedMode":true`) {
		t.Fatalf("lower settings = %d %s", w.Code, w.Body)
	}
	w = request(h, http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"mode":"shared"`) {
		t.Fatalf("shared status = %d %s", w.Code, w.Body)
	}
	raise := cur
	raise.UploadCapPct = 10
	body, _ = json.Marshal(raise)
	w = request(h, http.MethodPut, "/api/settings", string(body))
	if w.Code != http.StatusForbidden {
		t.Fatalf("raise settings = %d %s", w.Code, w.Body)
	}
	future := cur
	future.CPU = true
	body, _ = json.Marshal(future)
	w = request(h, http.MethodPut, "/api/settings", string(body))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("future toggle = %d %s", w.Code, w.Body)
	}
}

func TestChatStreaming(t *testing.T) {
	env := setup(t)
	modelFile := filepath.Join(env.dir, "model.gguf")
	if err := writeFile(modelFile, []byte("placeholder")); err != nil {
		t.Fatal(err)
	}
	if err := env.st.MarkDownloaded(store.LocalModel{
		ID: "qwen3-0.6b-q8", Path: modelFile, Size: 11, SHA256: strings.Repeat("a", 64),
	}); err != nil {
		t.Fatal(err)
	}
	h := env.srv.Handler()
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", body)
	if w.Code != http.StatusOK {
		t.Fatalf("chat status = %d body=%s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type = %q", ct)
	}
	out := w.Body.String()
	if !strings.Contains(out, `{"delta":"Hello "}`) || !strings.Contains(out, `{"delta":"world"}`) || !strings.HasSuffix(out, "data: [DONE]\n\n") {
		t.Fatalf("SSE body = %q", out)
	}
	if env.ex.calls != 1 || env.ex.path != modelFile || len(env.ex.messages) != 1 {
		t.Fatalf("executor call = %+v", env.ex)
	}

	// Not downloaded -> 409
	w = request(h, http.MethodPost, "/api/models/qwen3-8b-q4km/chat", body)
	if w.Code != http.StatusConflict {
		t.Fatalf("chat not downloaded = %d %s", w.Code, w.Body)
	}
	// Invalid role -> 400
	w = request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", `{"messages":[{"role":"root","content":"hi"}]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("chat bad role = %d", w.Code)
	}
	// Validation failure -> 422
	env2 := setup(t)
	env2.st.MarkDownloaded(store.LocalModel{ID: "qwen3-0.6b-q8", Path: modelFile})
	env2.srv.validateModel = func(string) error { return errors.New("bad gguf") }
	w = request(env2.srv.Handler(), http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", body)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("chat bad validation = %d %s", w.Code, w.Body)
	}
	// Executor error is surfaced in SSE
	env3 := setup(t)
	env3.st.MarkDownloaded(store.LocalModel{ID: "qwen3-0.6b-q8", Path: modelFile})
	env3.ex.err = errors.New("llama-server not found")
	w = request(env3.srv.Handler(), http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", body)
	if !strings.Contains(w.Body.String(), `"error":"llama-server not found"`) {
		t.Fatalf("SSE error body = %q", w.Body.String())
	}
}

func TestStatusIncludesUploadUsage(t *testing.T) {
	env := setup(t)
	if _, err := env.st.AddUploadBytes(1_500_000_000, time.Now()); err != nil {
		t.Fatal(err)
	}
	w := request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["uploadBytes"].(float64) != 1_500_000_000 {
		t.Fatalf("uploadBytes = %v", body["uploadBytes"])
	}
	if body["uploadCapBytes"].(float64) != float64(store.MonthlyUploadLimitBytes) {
		t.Fatalf("uploadCapBytes = %v", body["uploadCapBytes"])
	}
	if body["mode"] != "local" {
		t.Fatalf("default mode = %v, want local", body["mode"])
	}
	if month, _ := body["uploadMonth"].(string); len(month) != 7 || month[4] != '-' {
		t.Fatalf("uploadMonth = %q", month)
	}
}

func TestIdleReport(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()
	if w := request(h, http.MethodPut, "/api/idle", `{"idleSeconds":600}`); w.Code != http.StatusNotFound {
		t.Fatalf("without a tracker: status = %d", w.Code)
	}
	env.srv.idle = hardware.NewIdleTracker(false)
	for _, bad := range []string{`{}`, `{"idleSeconds":-1}`, `{"idleSeconds":1,"x":1}`, `{"idleSeconds":"10"}`} {
		if w := request(h, http.MethodPut, "/api/idle", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d", bad, w.Code)
		}
	}
	w := request(h, http.MethodPut, "/api/idle", `{"idleSeconds":600}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	w = request(h, http.MethodGet, "/api/status", "")
	var body struct {
		Idle hardware.IdleState `json:"idle"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Idle.Idle || body.Idle.Source != hardware.IdleSourceReport || body.Idle.Seconds != 600 {
		t.Fatalf("status idle = %+v", body.Idle)
	}
}

func TestPowerReport(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()
	if w := request(h, http.MethodPut, "/api/power", `{"onBattery":false}`); w.Code != http.StatusNotFound {
		t.Fatalf("without a tracker: status = %d", w.Code)
	}
	env.srv.power = hardware.NewPowerTracker()
	for _, bad := range []string{`{}`, `{"onBattery":"no"}`, `{"onBattery":false,"x":1}`, `{"onBattery":null}`} {
		if w := request(h, http.MethodPut, "/api/power", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d", bad, w.Code)
		}
	}
	for _, v := range []bool{true, false} {
		body := `{"onBattery":false}`
		if v {
			body = `{"onBattery":true}`
		}
		if w := request(h, http.MethodPut, "/api/power", body); w.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
		w := request(h, http.MethodGet, "/api/status", "")
		var st struct {
			Power hardware.PowerState `json:"power"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st.Power.OnBattery != v || st.Power.Source != hardware.PowerSourceReport {
			t.Fatalf("status power = %+v, want onBattery %v from report", st.Power, v)
		}
	}
}

type fakeGovernorReporter struct {
	snap governor.GovernorSnapshot
}

func (f fakeGovernorReporter) GovernorSnapshot(time.Time) governor.GovernorSnapshot { return f.snap }

func TestStatusIncludesMetadataOnlyGovernorSnapshot(t *testing.T) {
	env := setup(t)
	cfg := governor.DefaultEnvelope()
	cfg.SharedMode = true
	cfg.Resources.Network.Enabled = true
	cfg.Resources.Network.UpPct = 5
	env.srv.governor = fakeGovernorReporter{snap: governor.GovernorSnapshot{
		Envelope:     cfg,
		CPU:          governor.DutySnapshot{DutyPct: 10, Tokens: 250 * time.Millisecond, WindowSpent: 50 * time.Millisecond},
		GPU:          governor.DutySnapshot{DutyPct: 10, Tokens: 200 * time.Millisecond},
		ActiveLeases: 1,
	}}
	w := request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	var body struct {
		Mode     string                     `json:"mode"`
		Governor *governor.GovernorSnapshot `json:"governor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Governor == nil || body.Governor.ActiveLeases != 1 || !body.Governor.Envelope.SharedMode ||
		body.Governor.Envelope.Resources.Network.UpPct != 5 || body.Governor.CPU.WindowSpent != 50*time.Millisecond ||
		body.Governor.GPU.Tokens != 200*time.Millisecond {
		t.Fatalf("status governor = %+v body=%s", body.Governor, w.Body)
	}
	// The status snapshot is metadata only: no prompt/channel fields exist.
	if strings.Contains(w.Body.String(), "prompt") || strings.Contains(w.Body.String(), "answer") {
		t.Fatalf("governor status carried content fields: %s", w.Body)
	}
}
