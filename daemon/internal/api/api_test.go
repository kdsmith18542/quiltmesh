package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/infer"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

type fakeDownloads struct {
	mu    sync.Mutex
	jobs  map[string]download.Job
	files map[string]bool
}

func newFakeDownloads() *fakeDownloads {
	return &fakeDownloads{jobs: map[string]download.Job{}, files: map[string]bool{}}
}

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
func (f *fakeDownloads) HasFiles(id string) bool { return f.files[id] }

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
	mu        sync.Mutex
	calls     int
	messages  []infer.Message
	path      string
	err       error
	sampling  *catalog.Sampling
	maxTokens uint64
}

func (f *fakeExecutor) Embed(ctx context.Context, req infer.EmbedRequest) (*infer.EmbedResult, error) {
	f.mu.Lock()
	f.calls++
	f.path = req.ModelPath
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &infer.EmbedResult{Dim: 3, Pooling: req.Pooling, Vectors: [][]float32{{1, 2, 3}, {4, 5, 6}}}, nil
}

func (f *fakeExecutor) Chat(ctx context.Context, modelID, modelPath string, messages []infer.Message, sampling *catalog.Sampling, notices infer.Notices, onDelta func(string) error) error {
	return f.chat(0, modelID, modelPath, messages, sampling, notices, onDelta)
}

func (f *fakeExecutor) ChatLimited(ctx context.Context, modelID, modelPath string, messages []infer.Message, sampling *catalog.Sampling, notices infer.Notices, maxTokens uint64, onDelta func(string) error) error {
	return f.chat(maxTokens, modelID, modelPath, messages, sampling, notices, onDelta)
}

func (f *fakeExecutor) chat(maxTokens uint64, modelID, modelPath string, messages []infer.Message, sampling *catalog.Sampling, notices infer.Notices, onDelta func(string) error) error {
	f.mu.Lock()
	f.sampling = sampling
	f.maxTokens = maxTokens
	f.calls++
	f.messages = append([]infer.Message(nil), messages...)
	f.path = modelPath
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if err := notices.Shortened(); err != nil {
		return err
	}
	if err := notices.Thinking(); err != nil {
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
	if len(views) != 13 || views[0].SizeBytes == 0 || views[0].Downloaded {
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

type fakeEnvelopeHook struct {
	mu            sync.Mutex
	settingsCalls int
	envCalls      int
	lastEnv       governor.Envelope
}

func (f *fakeEnvelopeHook) ApplySettings(settings store.DonationSettings) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settingsCalls++
}

func (f *fakeEnvelopeHook) ApplyGovernorEnvelope(env governor.Envelope, settings store.DonationSettings) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.envCalls++
	f.lastEnv = env
}

func (f *fakeEnvelopeHook) counts() (settingsCalls, envCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settingsCalls, f.envCalls
}

func requestHeaders(handler http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Authorization", "Bearer test-token")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestSettingsAndGovernorUIRejectEnableRaiseAndNativePathApplies(t *testing.T) {
	env := setup(t)
	env.srv.nativeToken = "native-secret"
	hook := &fakeEnvelopeHook{}
	env.srv.seeding = hook
	h := env.srv.Handler()

	// Injected UI PUT /api/settings cannot enable Shared mode or seeding.
	uiEnable := env.st.Donation()
	uiEnable.SharedMode = true
	uiEnable.Seeding = true
	uiEnable.UploadCapPct = 5
	body, _ := json.Marshal(uiEnable)
	w := request(h, http.MethodPut, "/api/settings", string(body))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "native approval") {
		t.Fatalf("UI enable settings = %d %s", w.Code, w.Body)
	}
	if _, envCalls := hook.counts(); envCalls != 0 {
		t.Fatalf("rejected UI settings applied hook %d time(s)", envCalls)
	}
	if got := env.st.GovernorEnvelope(); got.SharedMode || got.Resources.Network.Enabled {
		t.Fatalf("rejected UI settings changed envelope: %+v", got)
	}

	// Native endpoint requires the separate native approval token header.
	nativeEnv := env.st.GovernorEnvelope()
	nativeEnv.SharedMode = true
	nativeEnv.Resources.Network.Enabled = true
	nativeBody, _ := json.Marshal(nativeEnv)
	for _, hdr := range []map[string]string{nil, {"X-QM-Native-Approval": "wrong"}} {
		w = requestHeaders(h, http.MethodPut, "/api/governor/native", string(nativeBody), hdr)
		if w.Code != http.StatusForbidden {
			t.Fatalf("native without valid approval = %d %s", w.Code, w.Body)
		}
	}
	if _, envCalls := hook.counts(); envCalls != 0 {
		t.Fatalf("rejected native calls applied hook %d time(s)", envCalls)
	}
	w = requestHeaders(h, http.MethodPut, "/api/governor/native", string(nativeBody), map[string]string{
		"X-QM-Native-Approval": "native-secret",
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"sharedMode":true`) {
		t.Fatalf("native enable = %d %s", w.Code, w.Body)
	}
	if _, envCalls := hook.counts(); envCalls != 1 {
		t.Fatalf("native enable hook calls = %d, want 1", envCalls)
	}
	if env := env.st.GovernorEnvelope(); !env.SharedMode || !env.Resources.Network.Enabled {
		t.Fatalf("native enable not persisted: %+v", env)
	}
	if st := request(h, http.MethodGet, "/api/settings", "").Body.String(); !strings.Contains(st, `"sharedMode":true`) || !strings.Contains(st, `"seeding":true`) {
		t.Fatalf("settings projection after native = %s", st)
	}
	if gov := request(h, http.MethodGet, "/api/governor", "").Body.String(); !strings.Contains(gov, `"sharedMode":true`) || !strings.Contains(gov, `"upPct":10`) {
		t.Fatalf("GET /api/governor = %s", gov)
	}
	if status := request(h, http.MethodGet, "/api/status", "").Body.String(); !strings.Contains(status, `"mode":"shared"`) {
		t.Fatalf("status mode = %s", status)
	}

	// UI can lower caps/disable resources but cannot raise or enable them.
	cur := env.st.Donation()
	lower := cur
	lower.UploadCapPct = 5
	body, _ = json.Marshal(lower)
	w = request(h, http.MethodPut, "/api/settings", string(body))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"uploadCapPct":5`) {
		t.Fatalf("UI lower settings = %d %s", w.Code, w.Body)
	}
	if _, envCalls := hook.counts(); envCalls != 2 {
		t.Fatalf("UI lower hook calls = %d, want 2", envCalls)
	}
	reopened, err := store.Open(filepath.Join(env.dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if envp := reopened.GovernorEnvelope(); !envp.SharedMode || envp.Resources.Network.UpPct != 5 {
		t.Fatalf("UI lower not persisted: %+v", envp)
	}

	raise := lower
	raise.UploadCapPct = 10
	body, _ = json.Marshal(raise)
	w = request(h, http.MethodPut, "/api/settings", string(body))
	if w.Code != http.StatusForbidden {
		t.Fatalf("UI raise settings = %d %s", w.Code, w.Body)
	}
	cpu := lower
	cpu.CPU = true
	body, _ = json.Marshal(cpu)
	w = request(h, http.MethodPut, "/api/settings", string(body))
	if w.Code != http.StatusForbidden {
		t.Fatalf("UI enable CPU = %d %s", w.Code, w.Body)
	}
	// Injected UI envelope endpoint cannot raise a cap either.
	raiseEnv := env.st.GovernorEnvelope()
	raiseEnv.Resources.Network.UpPct = 10
	body, _ = json.Marshal(raiseEnv)
	w = request(h, http.MethodPut, "/api/governor", string(body))
	if w.Code != http.StatusForbidden {
		t.Fatalf("UI raise envelope = %d %s", w.Code, w.Body)
	}
	if _, envCalls := hook.counts(); envCalls != 2 {
		t.Fatalf("rejected UI updates applied hook; envCalls=%d", envCalls)
	}
	if envp := env.st.GovernorEnvelope(); envp.Resources.Network.UpPct != 5 || envp.SharedMode != true {
		t.Fatalf("rejected UI updates changed persisted envelope: %+v", envp)
	}

	// UI can disable seeding; re-enabling it requires native approval.
	noSeed := env.st.Donation()
	noSeed.Seeding = false
	body, _ = json.Marshal(noSeed)
	if w = request(h, http.MethodPut, "/api/settings", string(body)); w.Code != http.StatusOK {
		t.Fatalf("UI disable seeding = %d %s", w.Code, w.Body)
	}
	reSeed := env.st.Donation()
	reSeed.Seeding = true
	body, _ = json.Marshal(reSeed)
	if w = request(h, http.MethodPut, "/api/settings", string(body)); w.Code != http.StatusForbidden {
		t.Fatalf("UI re-enable seeding = %d %s", w.Code, w.Body)
	}

	// UI can leave Shared mode; re-enabling from either UI endpoint is denied.
	leave := env.st.Donation()
	leave.SharedMode = false
	leave.Seeding = true // stale toggle must be cleared/normalized
	body, _ = json.Marshal(leave)
	if w = request(h, http.MethodPut, "/api/settings", string(body)); w.Code != http.StatusOK {
		t.Fatalf("UI leave Shared = %d %s", w.Code, w.Body)
	}
	if envp := env.st.GovernorEnvelope(); envp.SharedMode || envp.Resources.Network.Enabled {
		t.Fatalf("UI leave Shared kept envelope resources: %+v", envp)
	}
	uiShared := env.st.Donation()
	uiShared.SharedMode = true
	body, _ = json.Marshal(uiShared)
	if w = request(h, http.MethodPut, "/api/settings", string(body)); w.Code != http.StatusForbidden {
		t.Fatalf("UI re-enable Shared settings = %d %s", w.Code, w.Body)
	}
	uiEnv := env.st.GovernorEnvelope()
	uiEnv.SharedMode = true
	uiEnv.Resources.Network.Enabled = true
	body, _ = json.Marshal(uiEnv)
	if w = request(h, http.MethodPut, "/api/governor", string(body)); w.Code != http.StatusForbidden {
		t.Fatalf("UI re-enable Shared envelope = %d %s", w.Code, w.Body)
	}
	if envp := env.st.GovernorEnvelope(); envp.SharedMode {
		t.Fatalf("rejected re-enable persisted Shared: %+v", envp)
	}
}

type fakeGovernorBackend struct {
	mu            sync.Mutex
	env           governor.Envelope
	unavailable   bool
	uiCalls       int
	nativeCalls   int
	lastNativeHdr string
	lastEnv       governor.Envelope
}

func newFakeGovernorBackend() *fakeGovernorBackend {
	return &fakeGovernorBackend{env: governor.DefaultEnvelope()}
}

func (f *fakeGovernorBackend) Envelope() (governor.Envelope, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unavailable {
		return governor.Envelope{}, governor.ErrGovernorUnavailable
	}
	return f.env.Clone(), nil
}

func (f *fakeGovernorBackend) UpdateUI(next governor.Envelope) (governor.Envelope, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unavailable {
		return governor.Envelope{}, governor.ErrGovernorUnavailable
	}
	out, err := governor.ApplyUIUpdate(f.env, next)
	if err != nil {
		return governor.Envelope{}, err
	}
	f.uiCalls++
	f.env = out.Clone()
	f.lastEnv = out.Clone()
	return out, nil
}

func (f *fakeGovernorBackend) UpdateNative(next governor.Envelope, approvalHeader string) (governor.Envelope, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nativeCalls++
	f.lastNativeHdr = approvalHeader
	if approvalHeader != "native-secret" {
		return governor.Envelope{}, governor.ErrNativeApprovalRequired
	}
	out, err := governor.ApplyNativeUpdate(f.env, next)
	if err != nil {
		return governor.Envelope{}, err
	}
	f.env = out.Clone()
	f.lastEnv = out.Clone()
	return out, nil
}

func TestAPIRoutesGovernorThroughBackendAndForwardsNativeHeader(t *testing.T) {
	env := setup(t)
	backend := newFakeGovernorBackend()
	env.srv.governorBackend = backend
	env.srv.nativeToken = "must-not-be-used-by-daemon"
	hook := &fakeEnvelopeHook{}
	env.srv.seeding = hook
	h := env.srv.Handler()

	// UI enable goes to the backend, which rejects it as non-native; the hook
	// is not called and the daemon mirror stays Local.
	enable := store.DefaultDonation()
	enable.SharedMode = true
	enable.Seeding = true
	body, _ := json.Marshal(enable)
	if w := request(h, http.MethodPut, "/api/settings", string(body)); w.Code != http.StatusForbidden {
		t.Fatalf("UI enable via backend = %d %s", w.Code, w.Body)
	}
	if _, envCalls := hook.counts(); envCalls != 0 {
		t.Fatalf("rejected backend UI update applied hook %d time(s)", envCalls)
	}
	if got, err := backend.Envelope(); err != nil || got.SharedMode {
		t.Fatalf("backend changed after rejected UI enable: %+v err=%v", got, err)
	}

	// Native endpoint forwards the header; the backend (watchdog) validates it.
	var nativeEnv governor.Envelope
	nativeEnv = governor.DefaultEnvelope()
	nativeEnv.SharedMode = true
	nativeEnv.Resources.Network.Enabled = true
	nativeBody, _ := json.Marshal(nativeEnv)
	if w := requestHeaders(h, http.MethodPut, "/api/governor/native", string(nativeBody), nil); w.Code != http.StatusForbidden {
		t.Fatalf("native missing header via backend = %d %s", w.Code, w.Body)
	}
	if w := requestHeaders(h, http.MethodPut, "/api/governor/native", string(nativeBody), map[string]string{"X-QM-Native-Approval": "wrong"}); w.Code != http.StatusForbidden {
		t.Fatalf("native wrong header via backend = %d %s", w.Code, w.Body)
	}
	if w := requestHeaders(h, http.MethodPut, "/api/governor/native", string(nativeBody), map[string]string{"X-QM-Native-Approval": "native-secret"}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"sharedMode":true`) {
		t.Fatalf("native valid via backend = %d %s", w.Code, w.Body)
	}
	backend.mu.Lock()
	gotHdr, nativeCalls := backend.lastNativeHdr, backend.nativeCalls
	backend.mu.Unlock()
	if gotHdr != "native-secret" || nativeCalls != 2 {
		t.Fatalf("backend native calls=%d lastHdr=%q", nativeCalls, gotHdr)
	}
	if _, envCalls := hook.counts(); envCalls != 1 {
		t.Fatalf("native accepted hook calls = %d, want 1", envCalls)
	}
	if st := request(h, http.MethodGet, "/api/settings", "").Body.String(); !strings.Contains(st, `"sharedMode":true`) || !strings.Contains(st, `"seeding":true`) {
		t.Fatalf("settings after backend native = %s", st)
	}
	if gov := request(h, http.MethodGet, "/api/governor", "").Body.String(); !strings.Contains(gov, `"sharedMode":true`) {
		t.Fatalf("governor after backend native = %s", gov)
	}
	// The daemon's local state mirror is updated for compatibility tooling.
	reopened, err := store.Open(filepath.Join(env.dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if mirrored := reopened.GovernorEnvelope(); !mirrored.SharedMode || !mirrored.Resources.Network.Enabled {
		t.Fatalf("local mirror after backend native = %+v", mirrored)
	}

	// Lowering through /api/settings updates the backend + mirror; raising is
	// rejected by the backend.
	lower := store.DefaultDonation()
	lower.SharedMode = true
	lower.Seeding = true
	lower.UploadCapPct = 5
	body, _ = json.Marshal(lower)
	if w := request(h, http.MethodPut, "/api/settings", string(body)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"uploadCapPct":5`) {
		t.Fatalf("lower via backend = %d %s", w.Code, w.Body)
	}
	raise := lower
	raise.UploadCapPct = 10
	body, _ = json.Marshal(raise)
	if w := request(h, http.MethodPut, "/api/settings", string(body)); w.Code != http.StatusForbidden {
		t.Fatalf("raise via backend = %d %s", w.Code, w.Body)
	}
	if got, _ := backend.Envelope(); got.Resources.Network.UpPct != 5 {
		t.Fatalf("backend env after lower/raise = %+v", got)
	}

	// Backend unavailable fails closed with 503 on reads and updates.
	backend.mu.Lock()
	backend.unavailable = true
	backend.mu.Unlock()
	if w := request(h, http.MethodGet, "/api/governor", ""); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable GET governor = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodGet, "/api/settings", ""); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable GET settings = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodPut, "/api/governor", string(nativeBody)); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable PUT governor = %d %s", w.Code, w.Body)
	}
}

func TestGovernorEndpointValidationDisabledAndCORS(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()
	if w := request(h, http.MethodGet, "/api/governor", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"sharedMode":false`) {
		t.Fatalf("GET /api/governor = %d %s", w.Code, w.Body)
	}
	// Native endpoint is disabled (404) unless a native token is configured.
	envp := env.st.GovernorEnvelope()
	envp.SharedMode = true
	body, _ := json.Marshal(envp)
	if w := requestHeaders(h, http.MethodPut, "/api/governor/native", string(body), map[string]string{"X-QM-Native-Approval": "anything"}); w.Code != http.StatusNotFound {
		t.Fatalf("disabled native endpoint = %d %s", w.Code, w.Body)
	}
	// Native header is not exposed in CORS preflight allowed headers.
	r := httptest.NewRequest(http.MethodOptions, "/api/governor/native", nil)
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Origin", "tauri://localhost")
	r.Header.Set("Access-Control-Request-Method", "PUT")
	r.Header.Set("Access-Control-Request-Headers", "X-QM-Native-Approval")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent || strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "X-QM-Native-Approval") {
		t.Fatalf("native preflight = %d headers=%v", w.Code, w.Header())
	}
	// Malformed, unknown-field, oversize and invalid envelopes fail closed.
	for _, bad := range []string{
		`{bad`,
		`{"v":0,"unknown":true}`,
		`{"v":0,"sharedMode":false,"resources":{},"guards":{},"leaseMs":0}`,
		`{"v":0,"sharedMode":false,"resources":{"cpu":{"enabled":false,"dutyPct":101,"windowMs":10000,"burstMs":250},"gpu":{"enabled":false,"dutyPct":10,"windowMs":10000,"burstMs":250,"vramBytes":1073741824},"ram":{"enabled":false,"maxBytes":2147483648},"disk":{"enabled":false,"maxBytes":53687091200,"maxFreePct":10},"network":{"enabled":false,"upPct":10,"downPct":10},"uploadBytesMonth":53687091200},"guards":{"idleOnly":true,"idleThresholdSec":300,"pauseOnBattery":true,"pauseOnMetered":true,"foregroundEvict":true},"leaseMs":2000}`,
	} {
		if w := request(h, http.MethodPut, "/api/governor", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("bad envelope %q = %d %s", bad, w.Code, w.Body)
		}
	}
	if envp := env.st.GovernorEnvelope(); envp.SharedMode || envp.Resources.Network.Enabled {
		t.Fatalf("invalid envelopes changed state: %+v", envp)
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
	if !strings.Contains(out, `{"shortened":true}`) || !strings.Contains(out, `{"thinking":true}`) || !strings.Contains(out, `{"delta":"Hello "}`) || !strings.Contains(out, `{"delta":"world"}`) || !strings.HasSuffix(out, "data: [DONE]\n\n") {
		t.Fatalf("SSE body = %q", out)
	}
	if env.ex.calls != 1 || env.ex.path != modelFile || len(env.ex.messages) != 1 {
		t.Fatalf("executor call = %+v", env.ex)
	}

	// The executor shortens long chats, so they are not refused here.
	turns := func(n int) string {
		return `{"messages":[` + strings.TrimSuffix(strings.Repeat(`{"role":"user","content":"hi"},`, n), ",") + `]}`
	}
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", turns(maxChatMessages)); w.Code != http.StatusOK {
		t.Fatalf("long chat = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", turns(maxChatMessages+1)); w.Code != http.StatusBadRequest {
		t.Fatalf("too many messages = %d %s", w.Code, w.Body)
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
	w = request(env2.srv.Handler(), http.MethodPost, "/api/models/qwen3-0.6b-q8/embeddings", `{"input":["hi"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("embeddings bad validation = %d %s", w.Code, w.Body)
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

func TestChatLocalLimitsAndTemperature(t *testing.T) {
	env := setup(t)
	modelFile := filepath.Join(env.dir, "model.gguf")
	if err := writeFile(modelFile, []byte("placeholder")); err != nil {
		t.Fatal(err)
	}
	if err := env.st.MarkDownloaded(store.LocalModel{ID: "qwen3-0.6b-q8", Path: modelFile, Size: 11}); err != nil {
		t.Fatal(err)
	}
	h := env.srv.Handler()
	w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", `{"messages":[{"role":"user","content":"hi"}],"maxTokens":9,"temperature":0.3}`)
	if w.Code != http.StatusOK {
		t.Fatalf("chat limits status = %d body=%s", w.Code, w.Body)
	}
	if env.ex.maxTokens != 9 || env.ex.sampling == nil || env.ex.sampling.Temperature != 0.3 {
		t.Fatalf("executor limits maxTokens=%d sampling=%+v", env.ex.maxTokens, env.ex.sampling)
	}
	if env.ex.sampling.TopK == 0 || env.ex.sampling.TopP == 0 {
		t.Fatalf("temperature override lost advice: %+v", env.ex.sampling)
	}
	for name, body := range map[string]string{
		"bad temperature": `{"messages":[{"role":"user","content":"hi"}],"temperature":3}`,
		"bad maxTokens":   `{"messages":[{"role":"user","content":"hi"}],"maxTokens":2097152}`,
	} {
		if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d body=%s", name, w.Code, w.Body)
		}
	}
	// An executor without the optional limit method refuses only limited requests.
	plain := struct{ Executor }{&fakeExecutor{}}
	env.srv.executor = plain
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", `{"messages":[{"role":"user","content":"hi"}],"maxTokens":2}`); w.Code != http.StatusNotImplemented {
		t.Fatalf("unlimited executor status = %d body=%s", w.Code, w.Body)
	}
}

func TestLocalModelValidationCachedByFileVersion(t *testing.T) {
	env := setup(t)
	modelFile := filepath.Join(env.dir, "model.gguf")
	if err := os.WriteFile(modelFile, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env.st.MarkDownloaded(store.LocalModel{ID: "qwen3-0.6b-q8", Path: modelFile, Size: 3}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	env.srv.validateModel = func(path string) error {
		calls++
		if path != modelFile {
			return errors.New("unexpected path")
		}
		return nil
	}
	h := env.srv.Handler()
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	for i := 0; i < 2; i++ {
		if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", body); w.Code != http.StatusOK {
			t.Fatalf("chat %d status = %d body=%s", i, w.Code, w.Body)
		}
	}
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/embeddings", `{"input":["hi"]}`); w.Code != http.StatusOK {
		t.Fatalf("embeddings status = %d body=%s", w.Code, w.Body)
	}
	if calls != 1 {
		t.Fatalf("validation calls for unchanged file = %d, want 1", calls)
	}

	// A changed file (different size/mtime) is validated again.
	if err := os.WriteFile(modelFile, []byte("longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := request(h, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", body); w.Code != http.StatusOK {
		t.Fatalf("chat after change status = %d body=%s", w.Code, w.Body)
	}
	if calls != 2 {
		t.Fatalf("validation calls after file change = %d, want 2", calls)
	}

	// A failed verdict is also cached until the file changes.
	env2 := setup(t)
	if err := os.WriteFile(modelFile, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env2.st.MarkDownloaded(store.LocalModel{ID: "qwen3-0.6b-q8", Path: modelFile, Size: 3}); err != nil {
		t.Fatal(err)
	}
	badCalls := 0
	env2.srv.validateModel = func(string) error { badCalls++; return errors.New("bad gguf") }
	h2 := env2.srv.Handler()
	for i := 0; i < 2; i++ {
		if w := request(h2, http.MethodPost, "/api/models/qwen3-0.6b-q8/chat", body); w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("bad chat %d status = %d body=%s", i, w.Code, w.Body)
		}
	}
	if badCalls != 1 {
		t.Fatalf("failed validation calls = %d, want 1", badCalls)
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

func TestStatusIncludesSandboxReport(t *testing.T) {
	env := setup(t)
	env.srv.sandbox = json.RawMessage(`{"platform":"linux","mode":"degraded","layers":[{"name":"cgroup","status":"unavailable","reason":"no systemd user session"}]}`)
	w := request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	var body struct {
		Sandbox *struct {
			Platform string `json:"platform"`
			Mode     string `json:"mode"`
			Layers   []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"layers"`
		} `json:"sandbox"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Sandbox == nil || body.Sandbox.Platform != "linux" || body.Sandbox.Mode != "degraded" ||
		len(body.Sandbox.Layers) != 1 || body.Sandbox.Layers[0].Name != "cgroup" {
		t.Fatalf("sandbox status = %+v body=%s", body.Sandbox, w.Body)
	}
}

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

type fakeDownloadMeter uint64

func (f fakeDownloadMeter) DownloadBytes() uint64 { return uint64(f) }

func TestStatusIncludesLiveSystemAndPeerDownloadMeter(t *testing.T) {
	env := setup(t)
	env.srv.systemSample = func() hardware.SystemSample {
		return hardware.SystemSample{
			RAMTotalBytes:     16_000_000_000,
			RAMAvailableBytes: 10_000_000_000,
			DiskTotalBytes:    100_000_000_000,
			DiskFreeBytes:     40_000_000_000,
		}
	}
	env.srv.downloadMeter = fakeDownloadMeter(3_500_000)
	w := request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	var body struct {
		Device struct {
			RAMTotalBytes     uint64 `json:"ramTotalBytes"`
			RAMAvailableBytes uint64 `json:"ramAvailableBytes"`
			DiskTotalBytes    uint64 `json:"diskTotalBytes"`
			DiskFreeBytes     uint64 `json:"diskFreeBytes"`
		} `json:"device"`
		DownloadBytes uint64 `json:"downloadBytes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Device.RAMTotalBytes != 16_000_000_000 || body.Device.RAMAvailableBytes != 10_000_000_000 ||
		body.Device.DiskTotalBytes != 100_000_000_000 || body.Device.DiskFreeBytes != 40_000_000_000 ||
		body.DownloadBytes != 3_500_000 {
		t.Fatalf("live status = %+v body=%s", body, w.Body)
	}
}

func TestActivityEndpointAndStatusActivity(t *testing.T) {
	env := setup(t)
	// No activity log configured: endpoint still returns an empty events array.
	w := request(env.srv.Handler(), http.MethodGet, "/api/activity", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"events":[]`) {
		t.Fatalf("empty activity = %d %s", w.Code, w.Body)
	}
	dir := t.TempDir()
	log, err := activity.Open(filepath.Join(dir, "activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := "man:" + strings.Repeat("ab", 32)
	at := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	if err := log.Add(activity.Event{
		Time: at, Kind: "seed", Outcome: "paused", Reason: "foreground", Manifest: manifest, Tiles: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if err := log.Add(activity.Event{Time: at.Add(time.Minute), Kind: "inference", Outcome: "completed", DurationMs: 12}); err != nil {
		t.Fatal(err)
	}
	env.srv.activity = log

	w = request(env.srv.Handler(), http.MethodGet, "/api/activity?limit=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("activity = %d %s", w.Code, w.Body)
	}
	var body struct {
		Events []activity.Event `json:"events"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Events) != 1 || body.Events[0].Kind != "inference" || body.Events[0].Outcome != "completed" || body.Events[0].DurationMs != 12 {
		t.Fatalf("activity events = %+v", body.Events)
	}
	if w := request(env.srv.Handler(), http.MethodGet, "/api/activity?limit=0", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad activity limit = %d", w.Code)
	}

	w = request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	var status struct {
		Activity []activity.Event `json:"activity"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Activity) != 2 || status.Activity[0].Kind != "inference" || status.Activity[1].Manifest != manifest {
		t.Fatalf("status activity = %+v", status.Activity)
	}
	// The response is metadata-only: fixed tokens/counts and no content field.
	if strings.Contains(w.Body.String(), "prompt") || strings.Contains(w.Body.String(), "answer") {
		t.Fatalf("status activity carried content fields: %s", w.Body)
	}
}

func TestCacheAPIAndStatusStats(t *testing.T) {
	env := setup(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "slice.bin")
	data := []byte("cached-slice-bytes")
	if err := os.WriteFile(src, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	root := filepath.Join(dir, "cache")
	mgr, err := cache.Open(cache.Config{
		Root: root, MaxBytes: 1000, MaxFreePct: 0,
		StatFS: func(string) (cache.DiskStats, error) {
			return cache.DiskStats{TotalBytes: 10000, FreeBytes: 8000}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mgr.AddEntry("slice-1", "man:"+strings.Repeat("ab", 32), []cache.SourceFile{
		{Name: "slice.bin", Path: src, SHA256: hex.EncodeToString(sum[:])},
	}); err != nil {
		t.Fatal(err)
	}
	env.srv.cache = mgr

	w := request(env.srv.Handler(), http.MethodGet, "/api/cache", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET cache = %d %s", w.Code, w.Body)
	}
	var body struct {
		Entries []cache.Entry `json:"entries"`
		Stats   cache.Stats   `json:"stats"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Entries) != 1 || body.Entries[0].ID != "slice-1" || body.Stats.CacheBytes != uint64(len(data)) || body.Stats.Entries != 1 {
		t.Fatalf("cache list = %+v", body)
	}
	w = request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	var status struct {
		Cache cache.Stats `json:"cache"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Cache.CacheBytes != uint64(len(data)) || status.Cache.Entries != 1 {
		t.Fatalf("status cache = %+v", status.Cache)
	}
	w = request(env.srv.Handler(), http.MethodDelete, "/api/cache/slice-1", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"removed":true`) {
		t.Fatalf("delete cache = %d %s", w.Code, w.Body)
	}
	if _, ok := mgr.Lookup("slice-1"); ok {
		t.Fatal("cache entry survived API delete")
	}
	if w := request(env.srv.Handler(), http.MethodDelete, "/api/cache/bad%20id", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid cache delete = %d %s", w.Code, w.Body)
	}
	// Envelope updates push disk limits to the cache manager and evict excess.
	if _, _, err := mgr.AddEntry("slice-2", "", []cache.SourceFile{
		{Name: "slice.bin", Path: src, SHA256: hex.EncodeToString(sum[:])},
	}); err != nil {
		t.Fatal(err)
	}
	envCfg := governor.DefaultEnvelope()
	envCfg.Resources.Disk.MaxBytes = 4
	envCfg.Resources.Disk.MaxFreePct = 20
	env.srv.applyEnvelopeHook(envCfg)
	stats := mgr.Stats()
	if stats.MaxBytes != 4 || stats.MaxFreePct != 20 {
		t.Fatalf("cache limits not synced from envelope: %+v", stats)
	}
	if stats.CacheBytes != 0 || stats.Entries != 0 || len(mgr.List()) != 0 {
		t.Fatalf("cache not evicted after lowered envelope quota: %+v", stats)
	}
}

func TestWildcardLoopbackHostForPipeBridge(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		Catalog:        entries,
		Store:          st,
		Downloads:      newFakeDownloads(),
		Executor:       &fakeExecutor{},
		Token:          "pipe-token",
		AllowedHosts:   []string{"127.0.0.1:*", "localhost:*"},
		AllowedOrigins: []string{"tauri://localhost"},
		Device:         hardware.Profile{OS: "windows", Arch: "amd64", CPUCores: 4},
		ValidateModel:  func(string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	for _, host := range []string{"127.0.0.1:51823", "localhost:51823", "127.0.0.1"} {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		r.Host = host
		r.Header.Set("Authorization", "Bearer pipe-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("wildcard host %q status = %d body=%s", host, w.Code, w.Body)
		}
	}
	for _, host := range []string{"evil.example:51823", "127.0.0.2:51823", "localhost.evil:1234"} {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		r.Host = host
		r.Header.Set("Authorization", "Bearer pipe-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusMisdirectedRequest {
			t.Fatalf("bad host %q status = %d, want 421", host, w.Code)
		}
	}
}

func TestRetiredModelIsListedOnlyWithFiles(t *testing.T) {
	env := setup(t)
	const id = "mistral-small-4-119b-q4km"
	listed := func(id string) bool {
		t.Helper()
		var views []ModelView
		w := request(env.srv.Handler(), http.MethodGet, "/api/catalog", "")
		if err := json.Unmarshal(w.Body.Bytes(), &views); err != nil {
			t.Fatal(err)
		}
		for _, v := range views {
			if v.ID == id {
				return true
			}
		}
		return false
	}
	if listed(id) || listed("gpt-oss-120b-mxfp4") {
		t.Fatal("a retired model without files is listed")
	}
	if !listed("gpt-oss-20b-mxfp4") {
		t.Fatal("a current model is missing")
	}
	env.dl.files[id] = true
	if !listed(id) {
		t.Fatal("a retired model with files is not listed, so it cannot be deleted")
	}
}

type contextExecutor struct {
	*fakeExecutor
	tokens int
}

func (e contextExecutor) MaxChatContext(string, uint64) int { return e.tokens }

// The page shows how much of a chat is read on this PC, not the most the model
// was made for.
func TestCatalogShowsTheChatContextOfThisPC(t *testing.T) {
	for tokens, want := range map[int]string{4096: "4K tokens", 8192: "Up to 8K tokens"} {
		env := setup(t)
		env.srv.executor = contextExecutor{&fakeExecutor{}, tokens}
		var views []ModelView
		if err := json.Unmarshal(request(env.srv.Handler(), http.MethodGet, "/api/catalog", "").Body.Bytes(), &views); err != nil {
			t.Fatal(err)
		}
		for _, v := range views {
			if embedding := v.Class == "embedding"; !embedding && v.Context != want || embedding && v.Context == want {
				t.Errorf("%s (%s): context %q", v.ID, v.Class, v.Context)
			}
		}
	}
}
