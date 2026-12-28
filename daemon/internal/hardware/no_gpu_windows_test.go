//go:build windows

package hardware

import "testing"

func TestNoGPUWindowsUsesDisplayAdapters(t *testing.T) {
	t.Setenv(EnvHostGPU, "")
	t.Setenv(EnvHostVRAMMiB, "")
	adapters, err := windowsDisplayAdapters()
	if err != nil {
		t.Skipf("display adapter registry unreadable: %v", err)
	}
	want := !hasRealAdapter(adapters)
	got := NoGPU()
	if got != want {
		t.Fatalf("NoGPU() = %v, want %v (adapters=%+v)", got, want, adapters)
	}
	t.Logf("adapters=%+v NoGPU=%v", adapters, got)
}
