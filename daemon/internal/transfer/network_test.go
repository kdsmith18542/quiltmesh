package transfer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
)

func TestEffectiveRateMbit(t *testing.T) {
	if got := effectiveRateMbit(10, nil, 20); got != 2 {
		t.Fatalf("10%% of 20 = %v, want 2", got)
	}
	if got := effectiveRateMbit(50, nil, 100); got != 10 {
		t.Fatalf("above ceiling = %v, want 10", got)
	}
	if got := effectiveRateMbit(0, nil, 20); got != 0 {
		t.Fatalf("zero pct = %v, want 0", got)
	}
	override := int64(500)
	if got := effectiveRateMbit(10, &override, 100); got != 0.5 {
		t.Fatalf("500 kbit/s override = %v, want 0.5 Mbit/s", got)
	}
}

func TestSidecarReceivesSeparateUploadAndDownloadCaps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake sidecar test is Unix-only")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "rates.log")
	scriptPath := filepath.Join(dir, "fake-rate-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"cmd":"set_rate"'*) printf '%s\n' "$line" >> "` + logPath + `" ;;
  esac
  printf '{"ev":"ack","id":%s}\n' "$id"
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{
		Store:        st,
		SidecarPath:  scriptPath,
		UplinkMbps:   20,
		DownlinkMbps: 100,
		Logf:         func(string, ...any) {},
	})
	defer svc.Close()

	settings := st.Donation()
	settings.SharedMode = true
	settings.Seeding = true
	settings.UploadCapPct = 5
	settings.DownCapPct = 4
	svc.ApplySettings(settings)
	lastRate := func() map[string]any {
		t.Helper()
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) == 0 || lines[len(lines)-1] == "" {
			t.Fatalf("no set_rate commands logged: %q", raw)
		}
		var cmd map[string]any
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &cmd); err != nil {
			t.Fatalf("set_rate line %q: %v", lines[len(lines)-1], err)
		}
		return cmd
	}
	cmd := lastRate()
	if cmd["cmd"] != "set_rate" || cmd["up_mbit"] != 1.0 || cmd["down_mbit"] != 4.0 {
		t.Fatalf("initial rates = %v, want up=1 down=4", cmd)
	}

	// Separate toggles: lowering only the download cap changes only down_mbit.
	settings.DownCapPct = 2
	svc.ApplySettings(settings)
	cmd = lastRate()
	if cmd["up_mbit"] != 1.0 || cmd["down_mbit"] != 2.0 {
		t.Fatalf("lowered download rates = %v, want up=1 down=2", cmd)
	}

	// Envelope Kbit/s overrides take precedence over percentages per direction.
	env := svc.gov.Envelope()
	upKbps := int64(250)
	downKbps := int64(500)
	env.Resources.Network.UpKbpsOverride = &upKbps
	env.Resources.Network.DownKbpsOverride = &downKbps
	svc.ApplyGovernorEnvelope(env, settings)
	cmd = lastRate()
	if cmd["up_mbit"] != 0.25 || cmd["down_mbit"] != 0.5 {
		t.Fatalf("override rates = %v, want up=0.25 down=0.5", cmd)
	}
}
