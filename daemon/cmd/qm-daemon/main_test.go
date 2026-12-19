package main

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor/watchdog"
)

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

func TestGovernorConfigExplicitMissingFailsStartup(t *testing.T) {
	dir := t.TempDir()
	err := run(dir, "127.0.0.1:0", "", "", "", "", "", 20, 4096, false, false, nil, nil, nil, 0, true, "", filepath.Join(dir, "missing-governor.json"))
	if err == nil {
		t.Fatal("explicit missing governor config started daemon")
	}
	_ = os.Remove(filepath.Join(dir, "daemon.json"))
}

func testSharedEnvelope() governor.Envelope {
	env := governor.DefaultEnvelope()
	env.SharedMode = true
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
