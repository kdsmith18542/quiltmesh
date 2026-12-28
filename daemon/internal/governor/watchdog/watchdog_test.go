package watchdog

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
)

func sharedEnvelope() governor.Envelope {
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.SharePct = 10
	env.Resources.Network.Enabled = true
	env.Resources.Network.UpPct = 10
	return env
}

func validGuards() governor.GuardState {
	return governor.GuardState{
		IdleKnown:  true,
		IdleFor:    10 * time.Minute,
		PowerKnown: true, MeteredKnown: true,
		OnBattery:  false,
		Metered:    false,
		Foreground: false,
	}
}

func doJSON(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func TestEnvelopeStorePersistenceAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gov")
	store, err := OpenEnvelopeStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	env, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if env.SharedMode || env.Resources.Network.Enabled {
		t.Fatalf("fresh envelope not Local default: %+v", env)
	}
	next := sharedEnvelope()
	if err := store.Save(next); err != nil {
		t.Fatal(err)
	}
	assertPrivateFile(t, store.Path(), "envelope file")
	if runtime.GOOS != "windows" {
		if di, err := os.Stat(dir); err != nil || di.Mode().Perm() != 0o700 {
			t.Fatalf("governor state dir mode = %v err=%v", di, err)
		}
	}
	// A fresh opener reloads the persisted Shared envelope.
	reopened, err := OpenEnvelopeStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := reopened.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.SharedMode || !loaded.Resources.Network.Enabled || loaded.Resources.Network.UpPct != 10 {
		t.Fatalf("reloaded envelope = %+v", loaded)
	}
	// Insecure permissions fail closed.
	if err := os.Chmod(store.Path(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Load(); err == nil && runtime.GOOS != "windows" {
		t.Fatal("loaded group/world-readable envelope")
	}
	if err := os.Chmod(store.Path(), 0o600); err != nil {
		t.Fatal(err)
	}
	// Invalid/unknown-field JSON fails closed.
	if err := os.WriteFile(store.Path(), []byte(`{"v":0,"sharedMode":false,"unknown":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Load(); err == nil {
		t.Fatal("loaded envelope with unknown fields")
	}
	if err := os.WriteFile(store.Path(), []byte(`{not-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Load(); err == nil {
		t.Fatal("loaded malformed envelope")
	}
}

func newTestGovernorServer(t *testing.T, guardTTL time.Duration) (*Server, *httptest.Server, *EnvelopeStore) {
	t.Helper()
	return newTestGovernorServerWith(t, guardTTL, nil)
}

// newTestGovernorServerWith starts the server from initial, so duty buckets
// begin full at its share instead of refilling from a zero share.
func newTestGovernorServerWith(t *testing.T, guardTTL time.Duration, initial *governor.Envelope) (*Server, *httptest.Server, *EnvelopeStore) {
	t.Helper()
	store, err := OpenEnvelopeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if initial != nil {
		if err := store.Save(*initial); err != nil {
			t.Fatal(err)
		}
	}
	srv, err := NewServer(ServerConfig{
		Store:       store,
		APIToken:    "api-secret",
		NativeToken: "native-secret",
		GuardTTL:    guardTTL,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, store
}

func TestServerUIvsNativeAndPersistence(t *testing.T) {
	_, ts, store := newTestGovernorServer(t, time.Second)
	auth := map[string]string{"Authorization": "Bearer api-secret"}
	native := map[string]string{"Authorization": "Bearer api-secret", "X-QM-Native-Approval": "native-secret"}

	resp, raw := doJSON(t, http.MethodGet, ts.URL+"/v1/envelope", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET status = %d body=%s", resp.StatusCode, raw)
	}
	resp, raw = doJSON(t, http.MethodGet, ts.URL+"/v1/envelope", nil, auth)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"sharedMode":false`) {
		t.Fatalf("GET envelope = %d %s", resp.StatusCode, raw)
	}

	// Web/UI path cannot enable Shared mode and persists nothing.
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/v1/envelope", sharedEnvelope(), auth)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "native") {
		t.Fatalf("UI enable status = %d body=%s", resp.StatusCode, raw)
	}
	if _, err := os.Stat(store.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected UI enable persisted envelope file: err=%v", err)
	}

	// Native approval requires the separate token header.
	for _, hdr := range []map[string]string{
		auth,
		{"Authorization": "Bearer api-secret", "X-QM-Native-Approval": "wrong"},
	} {
		resp, raw = doJSON(t, http.MethodPut, ts.URL+"/v1/envelope/native", sharedEnvelope(), hdr)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("native without token status = %d body=%s", resp.StatusCode, raw)
		}
	}
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/v1/envelope/native", sharedEnvelope(), native)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("native enable status = %d body=%s", resp.StatusCode, raw)
	}
	if _, err := os.Stat(store.Path()); err != nil {
		t.Fatalf("native enable did not persist envelope: %v", err)
	}

	// UI may lower, not raise.
	lower := sharedEnvelope()
	lower.Resources.Network.UpPct = 5
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/v1/envelope", lower, auth)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"upPct":5`) {
		t.Fatalf("UI lower status = %d body=%s", resp.StatusCode, raw)
	}
	raise := lower
	raise.Resources.Network.UpPct = 10
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/v1/envelope", raise, auth)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("UI raise status = %d body=%s", resp.StatusCode, raw)
	}
	// Restart reuses governor-owned envelope persistence.
	reopened, err := NewServer(ServerConfig{Store: store, APIToken: "api2", NativeToken: "native-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if env := reopened.Envelope(); !env.SharedMode || env.Resources.Network.UpPct != 5 {
		t.Fatalf("reopened envelope = %+v", env)
	}
}

func TestServerLeaseGuardsExpiryAndRevoke(t *testing.T) {
	srv, ts, _ := newTestGovernorServer(t, time.Second)
	auth := map[string]string{"Authorization": "Bearer api-secret"}
	env := sharedEnvelope()
	if _, err := srv.applyEnvelope(env, true); err != nil {
		t.Fatal(err)
	}

	// No guard report -> fail closed.
	resp, raw := doJSON(t, http.MethodPost, ts.URL+"/v1/leases", struct{}{}, auth)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "guards_stale") {
		t.Fatalf("grant without guards = %d %s", resp.StatusCode, raw)
	}

	// Foreground guard reports deny and revoke leases.
	fg := validGuards()
	fg.Foreground = true
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/v1/guards", fg, auth)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"allowed":false`) {
		t.Fatalf("foreground guard status = %d %s", resp.StatusCode, raw)
	}
	resp, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/leases", struct{}{}, auth)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("grant with foreground = %d", resp.StatusCode)
	}

	// Valid guards allow lease grant and renewal.
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/v1/guards", validGuards(), auth)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"allowed":true`) {
		t.Fatalf("valid guard status = %d %s", resp.StatusCode, raw)
	}
	resp, raw = doJSON(t, http.MethodPost, ts.URL+"/v1/leases", struct{}{}, auth)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("grant status = %d body=%s", resp.StatusCode, raw)
	}
	var lease governor.Lease
	if err := json.Unmarshal(raw, &lease); err != nil || lease.ID == "" || !lease.ExpiresAt.After(lease.GrantedAt) {
		t.Fatalf("lease = %+v err=%v raw=%s", lease, err, raw)
	}
	resp, raw = doJSON(t, http.MethodPost, ts.URL+"/v1/leases/"+lease.ID+"/renew", struct{}{}, auth)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("renew status = %d body=%s", resp.StatusCode, raw)
	}
	if env := srv.Envelope(); !env.SharedMode {
		t.Fatalf("envelope changed unexpectedly: %+v", env)
	}

	// Stale guard reports fail closed and revoke leases.
	time.Sleep(1200 * time.Millisecond)
	resp, raw = doJSON(t, http.MethodPost, ts.URL+"/v1/leases/"+lease.ID+"/renew", struct{}{}, auth)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "guards_stale") {
		t.Fatalf("stale renew = %d %s", resp.StatusCode, raw)
	}
	if snap := srv.Snapshot(); snap.ActiveLeases != 0 {
		t.Fatalf("stale guards left active leases: %+v", snap)
	}

	// Re-report valid guards; foreground update revokes active leases.
	doJSON(t, http.MethodPut, ts.URL+"/v1/guards", validGuards(), auth)
	resp, raw = doJSON(t, http.MethodPost, ts.URL+"/v1/leases", struct{}{}, auth)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("second grant = %d %s", resp.StatusCode, raw)
	}
	lease = governor.Lease{}
	_ = json.Unmarshal(raw, &lease)
	oldID := lease.ID
	fg = validGuards()
	fg.Foreground = true
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/v1/guards", fg, auth)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"allowed":false`) {
		t.Fatalf("foreground update = %d %s", resp.StatusCode, raw)
	}
	if snap := srv.Snapshot(); snap.ActiveLeases != 0 {
		t.Fatalf("foreground left active leases: %+v", snap)
	}
	resp, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/leases/"+oldID+"/renew", struct{}{}, auth)
	if resp.StatusCode == http.StatusOK {
		t.Fatal("foreground-revoked lease renewed")
	}
	// Leaving Shared mode via lower-only UI revokes leases and denies grants.
	doJSON(t, http.MethodPut, ts.URL+"/v1/guards", validGuards(), auth)
	doJSON(t, http.MethodPost, ts.URL+"/v1/leases", struct{}{}, auth)
	left := sharedEnvelope()
	left.SharedMode = false
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/v1/envelope", left, auth)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("leave Shared = %d %s", resp.StatusCode, raw)
	}
	if snap := srv.Snapshot(); snap.ActiveLeases != 0 || snap.Envelope.SharedMode {
		t.Fatalf("after leaving Shared = %+v", snap)
	}
	resp, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/leases", struct{}{}, auth)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("grant after leaving Shared = %d", resp.StatusCode)
	}
}

func TestClientRoundTripAndFailClosed(t *testing.T) {
	_, ts, _ := newTestGovernorServer(t, time.Second)
	client, err := NewClient(ClientConfig{URL: ts.URL, Token: "api-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if env := client.Envelope(); env.SharedMode {
		t.Fatalf("client initial envelope = %+v", env)
	}
	if _, err := client.UpdateUI(sharedEnvelope()); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("client UI enable err = %v", err)
	}
	if _, err := client.UpdateNative(sharedEnvelope(), ""); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("client native without header err = %v", err)
	}
	updated, err := client.UpdateNative(sharedEnvelope(), "native-secret")
	if err != nil || !updated.SharedMode || !client.Envelope().SharedMode {
		t.Fatalf("client native enable = %+v err=%v local=%+v", updated, err, client.Envelope())
	}
	if err := client.ReportGuards(validGuards()); err != nil {
		t.Fatal(err)
	}
	lease, err := client.GrantLease(time.Now())
	if err != nil || lease.ID == "" {
		t.Fatalf("client grant = %+v err=%v", lease, err)
	}
	if ok, reason := client.NetworkWorkAllowed(lease.ID, validGuards(), time.Now()); !ok {
		t.Fatalf("mirror NetworkWorkAllowed = false (%s)", reason)
	}
	if renewed, err := client.RenewLease(lease.ID, time.Now()); err != nil || renewed.ID != lease.ID {
		t.Fatalf("client renew = %+v err=%v", renewed, err)
	}

	// Watchdog death/unreachability fails closed immediately on renew and
	// clears the local mirror lease.
	ts.Close()
	if _, err := client.RenewLease(lease.ID, time.Now()); !errors.Is(err, governor.ErrGovernorUnavailable) {
		t.Fatalf("renew after watchdog exit err = %v", err)
	}
	if snap := client.Snapshot(time.Now()); snap.ActiveLeases != 0 {
		t.Fatalf("mirror kept lease after watchdog failure: %+v", snap)
	}
	if _, err := client.FetchEnvelope(); !errors.Is(err, governor.ErrGovernorUnavailable) {
		t.Fatalf("fetch after watchdog exit err = %v", err)
	}
	if _, err := client.GrantLease(time.Now()); !errors.Is(err, governor.ErrGovernorUnavailable) {
		t.Fatalf("grant after watchdog exit err = %v", err)
	}
}

func TestClientWaitsForAnUpdateToBeApplied(t *testing.T) {
	srv, ts, _ := newTestGovernorServer(t, time.Second)
	srv.SetEnvelopeObserver(func(governor.Envelope) { time.Sleep(500 * time.Millisecond) })
	client, err := NewClient(ClientConfig{URL: ts.URL, Token: "api-secret",
		HTTPClient: &http.Client{Timeout: 200 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	env, err := client.UpdateNative(sharedEnvelope(), "native-secret")
	if err != nil || !env.SharedMode || !client.Envelope().SharedMode {
		t.Fatalf("native update = %+v, %v", env, err)
	}
	if env, err = client.UpdateUI(governor.DefaultEnvelope()); err != nil || env.SharedMode {
		t.Fatalf("UI update = %+v, %v", env, err)
	}
}

func TestConfigFilePermissionsAndContent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gov")
	path, err := WriteConfigFile(dir, "http://127.0.0.1:12345", "api-secret", "test")
	if err != nil {
		t.Fatal(err)
	}
	assertPrivateFile(t, path, "config file")
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "native-secret") {
		t.Fatal("governor config leaked native token")
	}
	cfg, err := ReadConfigFile(path)
	if err != nil || cfg.URL != "http://127.0.0.1:12345" || cfg.Token != "api-secret" {
		t.Fatalf("config = %+v err=%v", cfg, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfigFile(path); err == nil && runtime.GOOS != "windows" {
		t.Fatal("read group/world-readable governor config")
	}
}

func TestClientAdmissionDutyAndQuantumThroughWatchdog(t *testing.T) {
	env := sharedEnvelope()
	env.Resources.CPU.Enabled = true
	env.Resources.RAM.Enabled = true
	_, ts, _ := newTestGovernorServerWith(t, time.Second, &env)
	client, err := NewClient(ClientConfig{URL: ts.URL, Token: "api-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	guards := validGuards()
	if err := client.ReportGuards(guards); err != nil {
		t.Fatal(err)
	}
	lease, err := client.GrantLease(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req := governor.AdmissionRequest{
		Resource:             governor.ResourceCPU,
		LeaseID:              lease.ID,
		WeightsBytes:         1 << 20,
		KV:                   governor.KVConfig{Layers: 1, KVHeads: 1, HeadDim: 1, Dtype: "f16"},
		ContextTokens:        512,
		BatchTokens:          128,
		MaxOutputTokens:      100,
		ActivationPeakBytes:  1 << 20,
		RuntimeOverheadBytes: 1 << 20,
		FirstQuantum:         50 * time.Millisecond,
		WaitDeadline:         0,
	}
	limits := governor.AdmissionLimits{
		MaxContextTokens: 4096,
		MaxBatchTokens:   512,
		MaxOutputTokens:  1024,
		MaxFirstQuantum:  100 * time.Millisecond,
	}
	decision := client.Admit(req, limits, guards, time.Now())
	if !decision.Admitted {
		t.Fatalf("admit decision = %+v", decision)
	}
	// The watchdog is authoritative: memory oversize is denied there.
	big := req
	big.WeightsBytes = env.Resources.RAM.MaxBytes
	if d := client.Admit(big, limits, guards, time.Now()); d.Admitted || d.Reason != governor.DenyMemoryExceeded {
		t.Fatalf("oversize memory decision = %+v", d)
	}
	// Unknown lease is denied by the watchdog.
	badLease := req
	badLease.LeaseID = "lease-does-not-exist"
	if d := client.Admit(badLease, limits, guards, time.Now()); d.Admitted || d.Reason != governor.DenyLeaseUnknown {
		t.Fatalf("unknown lease decision = %+v", d)
	}
	if ok, reason := client.CanStartQuantum(lease.ID, governor.ResourceCPU, guards, time.Now(), 50*time.Millisecond); !ok {
		t.Fatalf("CanStartQuantum = false (%s)", reason)
	}
	if ok, reason := client.CanStartQuantum(lease.ID, governor.ResourceCPU, guards, time.Now(), 10*time.Second); ok || reason != governor.DenyDutyBudget {
		t.Fatalf("oversize quantum = %v (%s)", ok, reason)
	}
	result, err := client.Debit(governor.ResourceCPU, time.Now(), 120*time.Millisecond)
	if err != nil || result.WindowSpent < 120*time.Millisecond {
		t.Fatalf("debit = %+v err=%v", result, err)
	}
	snap := client.Snapshot(time.Now())
	if snap.Envelope.Resources.CPU.DutyPct != 10 || snap.CPU.WindowSpent < 120*time.Millisecond {
		t.Fatalf("snapshot after debit = %+v", snap)
	}
	// A per-quantum foreground check updates the watchdog's guard state,
	// denies preemption and revokes active leases immediately.
	fg := guards
	fg.Foreground = true
	if ok, reason := client.NextQuantumAllowed(lease.ID, governor.ResourceCPU, fg, time.Now()); ok || reason != governor.DenyForeground {
		t.Fatalf("foreground preempt = %v (%s)", ok, reason)
	}
	if snap := client.Snapshot(time.Now()); snap.ActiveLeases != 0 {
		t.Fatalf("foreground check left active leases: %+v", snap)
	}

	// UI disable reaches the watchdog and denies future admission there.
	disabled := env.Clone()
	disabled.Resources.CPU.Enabled = false
	if _, err := client.UpdateUI(disabled); err != nil {
		t.Fatal(err)
	}
	if d := client.Admit(req, limits, guards, time.Now()); d.Admitted || d.Reason != governor.DenyResourceDisabled {
		t.Fatalf("disabled CPU decision = %+v", d)
	}
	// Watchdog death fails every admission/duty/quantum gate closed.
	ts.Close()
	if d := client.Admit(req, limits, guards, time.Now()); d.Admitted || d.Reason != governor.DenyGovernorUnavailable {
		t.Fatalf("offline admit = %+v", d)
	}
	if ok, reason := client.CanStartQuantum(lease.ID, governor.ResourceCPU, guards, time.Now(), 50*time.Millisecond); ok || reason != governor.DenyGovernorUnavailable {
		t.Fatalf("offline quantum = %v (%s)", ok, reason)
	}
	if ok, reason := client.NextQuantumAllowed(lease.ID, governor.ResourceCPU, guards, time.Now()); ok || reason != governor.DenyGovernorUnavailable {
		t.Fatalf("offline preempt = %v (%s)", ok, reason)
	}
	if _, err := client.Debit(governor.ResourceCPU, time.Now(), time.Millisecond); !errors.Is(err, governor.ErrGovernorUnavailable) {
		t.Fatalf("offline debit err = %v", err)
	}
}

func TestHostMeteredEndpointAndClientCache(t *testing.T) {
	store, err := OpenEnvelopeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	state := hardware.MeteredNo
	now := time.Unix(1_800_000_000, 0)
	srv, err := NewServer(ServerConfig{
		Store:       store,
		APIToken:    "api-secret",
		NativeToken: "native-secret",
		GuardTTL:    time.Second,
		HostMetered: func() hardware.MeteredState { calls++; return state },
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	cli, err := NewClient(ClientConfig{
		URL:   ts.URL,
		Token: "api-secret",
		Now:   func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := cli.HostMetered(); got != hardware.MeteredNo || calls != 1 {
		t.Fatalf("first HostMetered = %s calls=%d", got, calls)
	}
	now = now.Add(29 * time.Second)
	if got := cli.HostMetered(); got != hardware.MeteredNo || calls != 1 {
		t.Fatalf("cached HostMetered = %s calls=%d", got, calls)
	}
	state = hardware.MeteredYes
	now = now.Add(2 * time.Second)
	if got := cli.HostMetered(); got != hardware.MeteredYes || calls != 2 {
		t.Fatalf("refreshed HostMetered = %s calls=%d", got, calls)
	}
	// A server with no host meter returns the explicit unknown state.
	plain, err := NewServer(ServerConfig{Store: store, APIToken: "api-secret", NativeToken: "native-secret"})
	if err != nil {
		t.Fatal(err)
	}
	pts := httptest.NewServer(plain.Handler())
	defer pts.Close()
	cli2, err := NewClient(ClientConfig{URL: pts.URL, Token: "api-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if got := cli2.HostMetered(); got != hardware.MeteredUnknown {
		t.Fatalf("default HostMetered = %s, want unknown", got)
	}
}
