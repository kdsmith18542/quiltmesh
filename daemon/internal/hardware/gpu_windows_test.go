//go:build windows

package hardware

import (
	"context"
	"testing"
)

func TestWindowsGPUSamplerReadsCounters(t *testing.T) {
	adapters, err := windowsDisplayAdapters()
	if err != nil || !hasRealAdapter(adapters) {
		t.Skipf("no real display adapter to sample: adapters=%+v err=%v", adapters, err)
	}
	t.Logf("adapters=%+v", adapters)
	s := &WindowsGPUSampler{}
	sample, err := s.Sample(context.Background())
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	// A second sample checks the steady-state path after the query baseline.
	sample, err = s.Sample(context.Background())
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	t.Logf("windows GPU sample: %+v", sample)
	if !sample.Available || sample.Source != "windows-gpu-counters" {
		t.Fatalf("sample metadata = %+v", sample)
	}
	if sample.BusyPct < 0 || sample.BusyPct > 100 || sample.VRAMTotalBytes == 0 {
		t.Fatalf("sample counters = %+v", sample)
	}
	if !sample.ProcessesKnown {
		t.Fatalf("process attribution unknown: %+v", sample)
	}
}
