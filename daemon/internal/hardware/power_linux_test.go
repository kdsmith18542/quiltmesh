//go:build linux

package hardware

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOnBatteryIn(t *testing.T) {
	root := t.TempDir()
	if onBatteryIn(root) {
		t.Fatal("empty power_supply reported battery")
	}
	bat := filepath.Join(root, "BAT0")
	if err := os.Mkdir(bat, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(bat, "type"), []byte("Battery\n"), 0o644)
	os.WriteFile(filepath.Join(bat, "status"), []byte("Charging\n"), 0o644)
	if onBatteryIn(root) {
		t.Fatal("charging battery reported discharging")
	}
	os.WriteFile(filepath.Join(bat, "status"), []byte("Unknown\n"), 0o644)
	if b, known := powerIn(root); b || known {
		t.Fatalf("unknown battery status: got (%v,%v), want unknown", b, known)
	}
	os.WriteFile(filepath.Join(bat, "status"), []byte("Discharging\n"), 0o644)
	if !onBatteryIn(root) {
		t.Fatal("discharging battery not detected")
	}
	ac := filepath.Join(root, "AC")
	os.Mkdir(ac, 0o755)
	os.WriteFile(filepath.Join(ac, "type"), []byte("Mains\n"), 0o644)
	os.WriteFile(filepath.Join(bat, "status"), []byte("Full\n"), 0o644)
	if onBatteryIn(root) {
		t.Fatal("full battery reported discharging")
	}
}

func TestPowerInKnown(t *testing.T) {
	if b, known := powerIn(filepath.Join(t.TempDir(), "missing")); b || !known {
		t.Fatalf("no power_supply directory (desktop): got (%v,%v)", b, known)
	}
	// A battery whose status cannot be read must fail closed (unknown),
	// not be mistaken for mains power.
	unknown := t.TempDir()
	bat := filepath.Join(unknown, "BAT0")
	if err := os.Mkdir(bat, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bat, "type"), []byte("Battery\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, known := powerIn(unknown); b || known {
		t.Fatalf("battery without readable status: got (%v,%v), want unknown", b, known)
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(root, 0o755)
	if _, known := powerIn(root); known {
		t.Fatal("unreadable power_supply directory must be unknown")
	}
}
