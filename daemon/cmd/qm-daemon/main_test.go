package main

import (
	"os"
	"path/filepath"
	"testing"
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
	err := run(dir, "127.0.0.1:0", "", "", "", "", 20, 4096, false, false, nil, nil, nil, 0, true, "", filepath.Join(dir, "missing-governor.json"))
	if err == nil {
		t.Fatal("explicit missing governor config started daemon")
	}
	_ = os.Remove(filepath.Join(dir, "daemon.json"))
}
