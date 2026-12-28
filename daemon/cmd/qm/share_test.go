package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/api"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

type shareState struct {
	mu       sync.Mutex
	settings store.DonationSettings
	env      governor.Envelope
	paused   bool
}

func newShareState(t *testing.T, shared bool) *shareState {
	t.Helper()
	settings := store.DefaultDonation()
	settings.SharedMode = shared
	if shared {
		settings.CPU = true
		settings.GPU = true
		settings.SharePct = 25
	}
	env := store.EnvelopeFromDonation(settings, settings.UploadCapBytes)
	return &shareState{settings: store.DonationFromEnvelope(env, false), env: env}
}

func startShareDaemon(t *testing.T, st *shareState, nativeToken string) *qmTestDaemon {
	t.Helper()
	t.Setenv("QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE", "")
	t.Setenv("QUILTMESH_GOVERNOR_STATE_DIR", t.TempDir())
	return startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		st.mu.Lock()
		defer st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/settings":
			_ = json.NewEncoder(w).Encode(st.settings)
		case r.Method == http.MethodGet && r.URL.Path == "/api/governor":
			_ = json.NewEncoder(w).Encode(st.env)
		case r.Method == http.MethodGet && r.URL.Path == "/api/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "9.9", "mode": map[bool]string{true: "shared", false: "local"}[st.settings.SharedMode],
				"device": map[string]any{"ramTotalBytes": 64 << 30, "vramGb": 16.0},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/settings":
			var next store.DonationSettings
			if err := json.Unmarshal(body, &next); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad settings"}`))
				return
			}
			updated, err := store.EnvelopeForDonationUpdate(st.env, next)
			if err != nil {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"change requires governor native approval"}`))
				return
			}
			st.env = updated
			paused := updated.Active() && next.Paused
			st.settings = store.DonationFromEnvelope(updated, paused)
			_ = json.NewEncoder(w).Encode(st.settings)
		case r.Method == http.MethodPut && r.URL.Path == "/api/governor/native":
			if r.Header.Get("X-QM-Native-Approval") != nativeToken {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"native approval required"}`))
				return
			}
			var next governor.Envelope
			if err := json.Unmarshal(body, &next); err != nil || next.Validate() != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad envelope"}`))
				return
			}
			st.env = next.Normalized()
			st.settings = store.DonationFromEnvelope(st.env, false)
			_ = json.NewEncoder(w).Encode(st.env)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/cache/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/cache/")
			if id == "piece1" {
				_, _ = w.Write([]byte(`{"removed":true}`))
			} else {
				_, _ = w.Write([]byte(`{"removed":false}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	})
}

func nativeTokenFile(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "native-approval.token")
	writePrivateFile(t, path, []byte(token+"\n"))
	t.Setenv("QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE", path)
	return path
}

func TestShareOnNeedsInteractiveApprovalAndToken(t *testing.T) {
	st := newShareState(t, false)
	d := startShareDaemon(t, st, "native-secret")

	// Outside a TTY it must refuse with exit 4 and change nothing.
	_, errs, code := d.qm(t, "share", "on", "--share", "10")
	if code != exitApproval || !strings.Contains(errs, "approval required") {
		t.Fatalf("non-tty share on exit=%d err=%q", code, errs)
	}
	for _, req := range d.takeRequests() {
		if req.Method != http.MethodGet {
			t.Fatalf("non-tty share on changed something: %+v", req)
		}
	}
	if st.settings.SharedMode || st.settings.SharePct != 0 {
		t.Fatalf("state changed without approval: %+v", st.settings)
	}

	// Declining the prompt changes nothing.
	_, errs, code = d.qmInput(t, testContext(), "no\n", true, "share", "on", "--share", "10")
	if code != exitApproval || !strings.Contains(errs, "Approve this exact sharing envelope") || !strings.Contains(errs, "not approved") {
		t.Fatalf("declined exit=%d err=%q", code, errs)
	}
	for _, req := range d.takeRequests() {
		if req.Method != http.MethodGet {
			t.Fatalf("declined share on changed something: %+v", req)
		}
	}

	// A yes without a native approval token still fails closed.
	_, errs, code = d.qmInput(t, testContext(), "yes\n", true, "share", "on", "--share", "10")
	if code != exitApproval || !strings.Contains(errs, "native approval token") {
		t.Fatalf("missing token exit=%d err=%q", code, errs)
	}
	for _, req := range d.takeRequests() {
		if req.Method != http.MethodGet {
			t.Fatalf("missing token changed something: %+v", req)
		}
	}

	// With a TTY, yes and a private token file, the exact envelope goes to the native endpoint.
	nativeTokenFile(t, "native-secret")
	out, errs, code := d.qmInput(t, testContext(), "yes\n", true, "share", "on", "--share", "10")
	if code != 0 || !strings.Contains(out, "Shared mode is on.") {
		t.Fatalf("approved share on exit=%d out=%q err=%q", code, out, errs)
	}
	var native *qmRequestRecord
	for _, req := range d.takeRequests() {
		if req.Method == http.MethodPut && req.Path == "/api/governor/native" {
			r := req
			native = &r
		}
	}
	if native == nil {
		t.Fatal("native endpoint was not called")
	}
	if native.Header.Get("X-QM-Native-Approval") != "native-secret" {
		t.Fatalf("native header = %q", native.Header.Get("X-QM-Native-Approval"))
	}
	var env governor.Envelope
	if err := json.Unmarshal(native.Body, &env); err != nil {
		t.Fatal(err)
	}
	if !env.SharedMode || env.SharePct != 10 || !env.Resources.CPU.Enabled || !env.Resources.GPU.Enabled ||
		env.Resources.CPU.DutyPct != 10 || env.Resources.RAM.MaxBytes != uint64(64<<30)*10/100 ||
		env.Resources.GPU.VRAMBytes != 16*(1<<30)*10/100 {
		t.Fatalf("native envelope = %+v", env)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.settings.SharedMode || st.settings.SharePct != 10 {
		t.Fatalf("state after approval = %+v", st.settings)
	}
}

func TestShareOnTokenPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file mode bits are checked through DACLs elsewhere")
	}
	st := newShareState(t, false)
	d := startShareDaemon(t, st, "native-secret")
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("native-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUILTMESH_NATIVE_APPROVAL_TOKEN_FILE", path)
	_, errs, code := d.qmInput(t, testContext(), "yes\n", true, "share", "on", "--share", "10")
	if code != exitApproval || !strings.Contains(errs, "readable by others") {
		t.Fatalf("group-readable token exit=%d err=%q", code, errs)
	}
}

func TestShareOffAndLowerOnlySettings(t *testing.T) {
	st := newShareState(t, true)
	d := startShareDaemon(t, st, "native-secret")

	// Lowering without approval works.
	out, errs, code := d.qm(t, "settings", "set", "--share", "5")
	if code != 0 || errs != "" || !strings.Contains(out, "5%") {
		t.Fatalf("lower share exit=%d out=%q err=%q", code, out, errs)
	}
	st.mu.Lock()
	if st.settings.SharePct != 5 || !st.settings.CPU || st.settings.Paused {
		t.Fatalf("lowered state = %+v", st.settings)
	}
	st.mu.Unlock()
	d.takeRequests()

	// Raising through settings set is refused with exit 4 and changes nothing.
	_, errs, code = d.qm(t, "settings", "set", "--share", "50")
	if code != exitApproval || !strings.Contains(errs, "approval") {
		t.Fatalf("raise exit=%d err=%q", code, errs)
	}
	st.mu.Lock()
	if st.settings.SharePct != 5 {
		t.Fatalf("raise changed state: %+v", st.settings)
	}
	st.mu.Unlock()
	d.takeRequests()

	// Turning Shared mode off needs no approval and stops seeding too.
	st.mu.Lock()
	st.settings.Seeding = true
	st.mu.Unlock()
	out, errs, code = d.qm(t, "share", "off")
	if code != 0 || errs != "" || !strings.Contains(out, "Shared mode is off.") {
		t.Fatalf("share off exit=%d out=%q err=%q", code, out, errs)
	}
	st.mu.Lock()
	if st.settings.SharedMode || st.settings.Seeding || st.settings.Paused {
		t.Fatalf("share off state = %+v", st.settings)
	}
	st.mu.Unlock()
}

func TestShareStatusAndCacheRemove(t *testing.T) {
	st := newShareState(t, true)
	d := startShareDaemon(t, st, "native-secret")
	out, errs, code := d.qm(t, "share", "status")
	if code != 0 || errs != "" || !strings.Contains(out, "Shared mode") || !strings.Contains(out, "25%") {
		t.Fatalf("share status exit=%d out=%q err=%q", code, out, errs)
	}
	out, _, code = d.qm(t, "share", "status", "--json")
	var wrapper struct {
		Command string         `json:"command"`
		Data    map[string]any `json:"data"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &wrapper) != nil || wrapper.Command != "share status" ||
		wrapper.Data["settings"].(map[string]any)["sharePct"].(float64) != 25 {
		t.Fatalf("share status json = %s", out)
	}
	out, errs, code = d.qm(t, "cache", "remove", "piece1")
	if code != 0 || errs != "" || !strings.Contains(out, "Removed piece piece1") {
		t.Fatalf("cache remove exit=%d out=%q err=%q", code, out, errs)
	}
	out, _, code = d.qm(t, "cache", "remove", "missing", "--json")
	if code != 0 || !strings.Contains(out, `"removed": false`) {
		t.Fatalf("cache remove missing = %d %s", code, out)
	}
}

func TestShareOnThroughRealDaemonAPI(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := api.New(api.Config{
		Store: st, Token: "api-token", AllowedHosts: []string{"127.0.0.1:*"},
		NativeApprovalToken: "native-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	raw, _ := json.Marshal(map[string]string{"url": ts.URL, "token": "api-token"})
	writePrivateFile(t, filepath.Join(stateDir, "daemon.json"), raw)
	nativeTokenFile(t, "native-secret")
	d := &qmTestDaemon{dir: stateDir}

	out, errs, code := d.qmInput(t, testContext(), "yes\n", true, "share", "on", "--share", "10")
	if code != 0 || !strings.Contains(out, "Shared mode is on.") || !strings.Contains(out, "10%") {
		t.Fatalf("real daemon share on exit=%d out=%q err=%q", code, out, errs)
	}
	if got := st.Donation(); !got.SharedMode || got.SharePct != 10 {
		t.Fatalf("real daemon settings after approval = %+v", got)
	}
	// Lowering and turning sharing off work through the same real API.
	out, errs, code = d.qm(t, "settings", "set", "--share", "5")
	if code != 0 || errs != "" || !strings.Contains(out, "5%") {
		t.Fatalf("real daemon lower exit=%d out=%q err=%q", code, out, errs)
	}
	out, errs, code = d.qm(t, "share", "off")
	if code != 0 || errs != "" || !strings.Contains(out, "Shared mode is off.") {
		t.Fatalf("real daemon share off exit=%d out=%q err=%q", code, out, errs)
	}
	if got := st.Donation(); got.SharedMode {
		t.Fatalf("real daemon still shared: %+v", got)
	}
}
