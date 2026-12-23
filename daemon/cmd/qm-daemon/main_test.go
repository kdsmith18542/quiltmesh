package main

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/activity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
)

func TestDefaultRequestsURLUsesProductionAndEnvOverride(t *testing.T) {
	t.Setenv("QUILTMESH_REQUESTS_URL", "")
	if got := defaultRequestsURL(); got != "https://requests.quiltmesh.com" {
		t.Fatalf("default requests URL = %q", got)
	}
	t.Setenv("QUILTMESH_REQUESTS_URL", "https://requests.example.test")
	if got := defaultRequestsURL(); got != "https://requests.example.test" {
		t.Fatalf("overridden requests URL = %q", got)
	}
}

func TestLocalOnlyGovernorBackendFailsClosed(t *testing.T) {
	b, err := newLocalOnlyGovernorBackend()
	if err != nil {
		t.Fatal(err)
	}
	env, err := b.Envelope()
	if err != nil {
		t.Fatal(err)
	}
	if env.SharedMode || env.Resources.Network.Enabled {
		t.Fatalf("local-only backend envelope = %+v", env)
	}
	enable := env
	enable.SharedMode = true
	enable.Resources.Network.Enabled = true
	if _, err := b.UpdateUI(enable); err == nil {
		t.Fatal("local-only backend allowed enabling Shared mode without watchdog")
	}
	if _, err := b.UpdateNative(enable, "anything"); err == nil {
		t.Fatal("local-only backend allowed native Shared approval without watchdog")
	}
	// Lowering caps/disabling resources/leaving Shared mode remains possible.
	lower := env
	lower.Resources.Network.UpPct = 5
	if out, err := b.UpdateUI(lower); err != nil || out.Resources.Network.UpPct != 5 {
		t.Fatalf("lowering update = %+v err=%v", out, err)
	}
}

func TestHTTPSRateBytesPerSecResolution(t *testing.T) {
	env := governor.DefaultEnvelope()
	if got := httpsRateBytesPerSec(env, 20); got != 0 {
		t.Fatalf("local mode rate = %d, want 0", got)
	}
	env.SharedMode = true
	if got := httpsRateBytesPerSec(env, 20); got != 0 {
		t.Fatalf("network-disabled rate = %d, want 0", got)
	}
	env.Resources.Network.Enabled = true
	env.Resources.Network.DownPct = 10
	if got := httpsRateBytesPerSec(env, 20); got != 250_000 {
		t.Fatalf("10%% of 20 Mbit/s = %d, want 250000 B/s", got)
	}
	override := int64(500)
	env.Resources.Network.DownKbpsOverride = &override
	if got := httpsRateBytesPerSec(env, 100); got != 62_500 {
		t.Fatalf("500 kbit/s override = %d, want 62500 B/s", got)
	}
	env.Resources.Network.DownKbpsOverride = nil
	env.Resources.Network.DownPct = 50
	if got := httpsRateBytesPerSec(env, 100); got != 1_250_000 {
		t.Fatalf("clamped 50%% = %d, want 1250000 B/s", got)
	}
	env.Resources.Network.DownPct = 0
	if got := httpsRateBytesPerSec(env, 100); got != 0 {
		t.Fatalf("zero pct rate = %d, want 0", got)
	}
	// Operator profile can use its explicit 100% cap and override.
	op := governor.DefaultEnvelope()
	op.Operator = true
	op.SharedMode = true
	op.Resources.Network.Enabled = true
	op.Resources.Network.DownPct = 100
	if got := httpsRateBytesPerSec(op, 100); got != 12_500_000 {
		t.Fatalf("operator 100%% of 100 Mbit/s = %d, want 12500000 B/s", got)
	}
}

func TestMergedActivityReaderCombinesAndFallsBack(t *testing.T) {
	dir := t.TempDir()
	local, err := activity.Open(filepath.Join(dir, "local-activity.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	if err := local.Add(activity.Event{Time: base.Add(time.Minute), Kind: "seed", Outcome: "started"}); err != nil {
		t.Fatal(err)
	}
	remote := []activity.Event{
		{Time: base.Add(2 * time.Minute), Kind: "governor", Outcome: "updated", Reason: "native"},
		{Time: base, Kind: "guard", Outcome: "paused", Reason: "foreground"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/envelope", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(governor.DefaultEnvelope())
	})
	mux.HandleFunc("/v1/activity", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"events": remote})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	client, err := watchdog.NewClient(watchdog.ClientConfig{URL: ts.URL, Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	reader := mergedActivityReader{local: local, client: client}
	got := reader.List(2)
	if len(got) != 2 || got[0].Kind != "governor" || got[1].Kind != "seed" {
		t.Fatalf("merged limit 2 = %+v", got)
	}
	got = reader.List(10)
	if len(got) != 3 || got[0].Time != base.Add(2*time.Minute) || got[1].Kind != "seed" || got[2].Kind != "guard" {
		t.Fatalf("merged all = %+v", got)
	}
	// Watchdog unavailability degrades to local events without failing status.
	ts.Close()
	got = reader.List(10)
	if len(got) != 1 || got[0].Kind != "seed" {
		t.Fatalf("merged fallback = %+v", got)
	}
}

func TestGovernorConfigExplicitMissingFailsStartup(t *testing.T) {
	dir := t.TempDir()
	err := run(dir, "127.0.0.1:0", "", "", "", "", "", 20, 20, 4096, false, false, nil, nil, nil, 0, true, "", filepath.Join(dir, "missing-governor.json"), "", "", "", nil, "", "", "", "", "", 0, "", "", "", "", "", false, false, "", "", chainFlags{}, autoFlags{})
	if err == nil {
		t.Fatal("explicit missing governor config started daemon")
	}
	_ = os.Remove(filepath.Join(dir, "daemon.json"))
}

func testSharedEnvelope() governor.Envelope {
	env := governor.DefaultEnvelope()
	env.SharedMode = true
	env.SharePct = 10
	env.Resources.Network.Enabled = true
	return env
}

func startTestWatchdogForBackend(t *testing.T, dir string, env governor.Envelope) (*watchdog.Server, *httptest.Server) {
	t.Helper()
	store, err := watchdog.OpenEnvelopeStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(env); err != nil {
		t.Fatal(err)
	}
	srv, err := watchdog.NewServer(watchdog.ServerConfig{
		Store:       store,
		APIToken:    "api-secret",
		NativeToken: "native-secret",
		GuardTTL:    time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func TestOfflineLowerOnlyKillSwitchQueuesPendingAndReconciles(t *testing.T) {
	stateDir := t.TempDir()
	_, ts1 := startTestWatchdogForBackend(t, filepath.Join(t.TempDir(), "gov1"), testSharedEnvelope())
	client1, err := watchdog.NewClient(watchdog.ClientConfig{URL: ts1.URL, Token: "api-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer client1.Close()
	backend := watchdogGovernorBackend{client: client1, stateDir: stateDir}
	ts1.Close()

	// Reads use the cached mirror while the watchdog is down; native raises
	// still fail closed.
	env, err := backend.Envelope()
	if err != nil || !env.SharedMode || !env.Resources.Network.Enabled {
		t.Fatalf("offline cached envelope = %+v err=%v", env, err)
	}
	if _, err := backend.UpdateNative(env, "native-secret"); !errors.Is(err, governor.ErrGovernorUnavailable) {
		t.Fatalf("offline native update err = %v", err)
	}

	// Leaving Shared mode works offline (lower-only), persists a 0600 pending
	// update, and syncs the controller mirror immediately.
	leave := env.Clone()
	leave.SharedMode = false
	updated, err := backend.UpdateUI(leave)
	if err != nil || updated.SharedMode || updated.Resources.Network.Enabled {
		t.Fatalf("offline leave Shared = %+v err=%v", updated, err)
	}
	if got := client1.Envelope(); got.SharedMode {
		t.Fatalf("offline controller mirror still Shared: %+v", got)
	}
	pendingInfo, err := os.Stat(pendingGovernorPath(stateDir))
	if err != nil || pendingInfo.Mode().Perm() != 0o600 {
		t.Fatalf("pending file mode/err = %v/%v", pendingInfo, err)
	}
	pending, exists, err := readPendingGovernorEnvelope(stateDir)
	if err != nil || !exists || pending.SharedMode {
		t.Fatalf("pending envelope = %+v exists=%v err=%v", pending, exists, err)
	}

	// Re-enabling Shared mode offline is rejected and leaves the pending
	// leave-Shared update untouched.
	enable := testSharedEnvelope()
	if _, err := backend.UpdateUI(enable); !errors.Is(err, governor.ErrNativeApprovalRequired) {
		t.Fatalf("offline enable err = %v", err)
	}
	if pending, exists, err := readPendingGovernorEnvelope(stateDir); err != nil || !exists || pending.SharedMode {
		t.Fatalf("pending after rejected enable = %+v exists=%v err=%v", pending, exists, err)
	}

	// A restarted watchdog reconciles the pending lower-only update through
	// its normal UI validation and clears the pending file.
	_, ts2 := startTestWatchdogForBackend(t, filepath.Join(t.TempDir(), "gov2"), testSharedEnvelope())
	client2, err := watchdog.NewClient(watchdog.ClientConfig{URL: ts2.URL, Token: "api-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer client2.Close()
	if err := applyPendingGovernorEnvelope(stateDir, client2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pendingGovernorPath(stateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending file not cleared: %v", err)
	}
	reconciled, err := client2.FetchEnvelope()
	if err != nil || reconciled.SharedMode || reconciled.Resources.Network.Enabled {
		t.Fatalf("reconciled watchdog envelope = %+v err=%v", reconciled, err)
	}
}

func TestPendingReconcileFailsClosedWhenRemoteChanged(t *testing.T) {
	stateDir := t.TempDir()
	pending := testSharedEnvelope()
	pending.SharedMode = false
	pending.Resources.Network.Enabled = false
	pending.Resources.Network.UpPct = 10
	if err := writePendingGovernorEnvelope(stateDir, pending); err != nil {
		t.Fatal(err)
	}
	remote := testSharedEnvelope()
	remote.Resources.Network.UpPct = 5
	_, ts := startTestWatchdogForBackend(t, filepath.Join(t.TempDir(), "gov"), remote)
	client, err := watchdog.NewClient(watchdog.ClientConfig{URL: ts.URL, Token: "api-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	// The queued envelope would raise upPct 5 -> 10, so the watchdog rejects
	// it; reconciliation fails closed by leaving Shared mode while preserving
	// the remote lower cap.
	if err := applyPendingGovernorEnvelope(stateDir, client); err != nil {
		t.Fatal(err)
	}
	got, err := client.FetchEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	if got.SharedMode || got.Resources.Network.UpPct != 5 || got.Resources.Network.Enabled {
		t.Fatalf("fail-closed reconciled envelope = %+v", got)
	}
	if _, err := os.Stat(pendingGovernorPath(stateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending file not cleared: %v", err)
	}
}

func TestPendingEnvelopePermissionsFailClosed(t *testing.T) {
	stateDir := t.TempDir()
	path := pendingGovernorPath(stateDir)
	if err := os.WriteFile(path, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readPendingGovernorEnvelope(stateDir); err == nil {
		t.Fatal("accepted group/world-readable pending envelope")
	}
}

func TestOpenDenyStoreReconcilesPersistedLeases(t *testing.T) {
	dir := t.TempDir()
	_, auditorPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	auditorID := identity.NodeID(auditorPriv.Public().(ed25519.PublicKey))
	_, donorPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorID := identity.NodeID(donorPriv.Public().(ed25519.PublicKey))
	localPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(dir, "reciprocity.json"), identity.NodeID(localPub), reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	keysPath := filepath.Join(dir, "auditors.json")
	writeTestJSON := func(path string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTestJSON(keysPath, map[string]any{"schema": audit.KeysSchemaVersion, "auditor_keys": []string{auditorID}})
	// Pre-create a denylist store with one persisted record, as from a prior run.
	storePath := filepath.Join(dir, "denylist.json")
	seedStore, err := audit.OpenDenyStore(audit.DenyStoreConfig{Path: storePath, TrustedAuditors: []string{auditorID}})
	if err != nil {
		t.Fatal(err)
	}
	rec := audit.DenyRecord{
		V: audit.RecordVersion, Donor: donorID, Lease: "lease-persisted-01",
		Reason: audit.ReasonWrongModel, EvidenceHash: "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		TimeMs: time.Now().UTC().UnixMilli(),
	}
	signed, err := audit.SignDenyRecord(rec, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seedStore.Add(signed); err != nil {
		t.Fatal(err)
	}
	// Default state path is used when keys are provided without -denylist-state.
	if err := os.Rename(storePath, filepath.Join(dir, "denylist.json")); err != nil {
		t.Fatal(err)
	}
	store, err := openDenyStore(dir, "", keysPath, ledger)
	if err != nil || store == nil || len(store.Entries()) != 1 {
		t.Fatalf("openDenyStore = %+v err=%v", store, err)
	}
	if !ledger.LeaseVoided(rec.Lease) {
		t.Fatal("startup denylist reconciliation did not void persisted lease")
	}
	// New records void leases through the OnRevoke hook.
	rec2 := rec
	rec2.Lease = "lease-live-void-01"
	signed2, err := audit.SignDenyRecord(rec2, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(signed2); err != nil || !ledger.LeaseVoided(rec2.Lease) {
		t.Fatalf("live denylist void failed: err=%v voided=%v", err, ledger.LeaseVoided(rec2.Lease))
	}
	// Invalid flag combinations and key files fail closed.
	if _, err := openDenyStore(dir, storePath, "", ledger); err == nil {
		t.Fatal("denylist-state without auditor-keys succeeded")
	}
	if _, err := openDenyStore(dir, storePath, filepath.Join(dir, "missing.json"), ledger); err == nil {
		t.Fatal("missing auditor keys succeeded")
	}
	if store, err := openDenyStore(dir, "", "", ledger); err != nil || store != nil {
		t.Fatalf("disabled denylist = %+v err=%v", store, err)
	}
}
