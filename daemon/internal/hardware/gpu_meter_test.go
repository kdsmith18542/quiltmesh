package hardware

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestParseNVIDIAGPUOutput(t *testing.T) {
	raw := "12, 1024, 8192\n37 %, 512.5, 16384\n"
	util, used, total, err := ParseNVIDIAGPUOutput(raw)
	if err != nil {
		t.Fatal(err)
	}
	if util != 37 {
		t.Fatalf("util = %v, want max 37", util)
	}
	wantUsed := uint64((1024 + 512.5) * 1024 * 1024)
	wantTotal := uint64((8192 + 16384) * 1024 * 1024)
	if used != wantUsed || total != wantTotal {
		t.Fatalf("memory = used %d total %d, want %d/%d", used, total, wantUsed, wantTotal)
	}
	for _, bad := range []string{
		"",
		"12, 1024",
		"12, 1024, 8192, extra",
		"101, 1, 2",
		"-1, 1, 2",
		"NaN, 1, 2",
		"12, [N/A], 2",
		"12, 1, -2",
	} {
		if _, _, _, err := ParseNVIDIAGPUOutput(bad); err == nil {
			t.Fatalf("accepted malformed GPU output %q", bad)
		}
	}
}

func TestParseNVIDIAProcessOutput(t *testing.T) {
	procs, known := ParseNVIDIAProcessOutput("1234, 1024\n4321, 256\n1234, 512\n")
	if !known || len(procs) != 2 {
		t.Fatalf("processes = %+v known=%v", procs, known)
	}
	if procs[0].PID != 1234 || procs[0].VRAMBytes != uint64(1536*1024*1024) {
		t.Fatalf("aggregated process = %+v", procs[0])
	}
	if procs[1].PID != 4321 || procs[1].VRAMBytes != uint64(256*1024*1024) {
		t.Fatalf("second process = %+v", procs[1])
	}
	for _, empty := range []string{"", "No running processes found\n"} {
		procs, known := ParseNVIDIAProcessOutput(empty)
		if !known || len(procs) != 0 {
			t.Fatalf("empty process output %q -> %+v known=%v", empty, procs, known)
		}
	}
	for _, bad := range []string{
		"not-a-pid, 10",
		"0, 10",
		"123, -5",
		"123",
	} {
		if _, known := ParseNVIDIAProcessOutput(bad); known {
			t.Fatalf("accepted malformed process output %q as known", bad)
		}
	}
}

func TestNVIDIASamplerWithInjectedRunner(t *testing.T) {
	fixed := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	var calls []string
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+args[0])
		if name != "nvidia-smi" {
			t.Fatalf("command = %q", name)
		}
		if len(calls) == 1 {
			return []byte("15, 2048, 8192\n"), nil
		}
		return []byte("4242, 1536\n5555, 512\n"), nil
	}
	s := &NVIDIASampler{Run: runner, Now: func() time.Time { return fixed }}
	sample, err := s.Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !sample.At.Equal(fixed) || sample.Source != "nvidia-smi" || !sample.Available || !sample.Approximate {
		t.Fatalf("sample metadata = %+v", sample)
	}
	if sample.BusyPct != 15 || sample.VRAMUsedBytes != 2048<<20 || sample.VRAMTotalBytes != 8192<<20 {
		t.Fatalf("sample counters = %+v", sample)
	}
	if !sample.ProcessesKnown || len(sample.Processes) != 2 ||
		sample.Processes[0].PID != 4242 || sample.Processes[0].VRAMBytes != 1536<<20 ||
		sample.Processes[1].PID != 5555 || sample.Processes[1].VRAMBytes != 512<<20 {
		t.Fatalf("sample processes = %+v known=%v", sample.Processes, sample.ProcessesKnown)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %v", calls)
	}

	// Process query failure keeps the GPU counters but marks attribution
	// unknown so the monitor fails closed instead of assuming zero.
	failProcs := &NVIDIASampler{Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "--query-compute-apps=pid,used_memory" {
			return nil, errors.New("no permission")
		}
		return []byte("10, 1024, 8192\n"), nil
	}}
	sample, err = failProcs.Sample(context.Background())
	if err != nil || !sample.Available || sample.ProcessesKnown {
		t.Fatalf("process query failure sample = %+v err=%v", sample, err)
	}

	// Unavailable nvidia-smi or malformed output reports a sentinel error and
	// never claims availability.
	for name, runner := range map[string]CommandRunner{
		"missing": func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("exec: nvidia-smi not found")
		},
		"malformed": func(context.Context, string, ...string) ([]byte, error) {
			return []byte("bad output"), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			sample, err := (&NVIDIASampler{Run: runner}).Sample(context.Background())
			if !errors.Is(err, ErrGPUMeteringUnavailable) {
				t.Fatalf("error = %v, want ErrGPUMeteringUnavailable", err)
			}
			if sample.Available {
				t.Fatalf("unavailable sample claimed available: %+v", sample)
			}
		})
	}
	if DefaultGPUSampler() == nil {
		t.Fatal("DefaultGPUSampler returned nil")
	}
}

func TestParseNVIDIAProcessOutputKeepsNAMemory(t *testing.T) {
	// Some drivers report [N/A] for used_memory; the process is still a
	// GPU compute app and must not fail the whole attribution.
	procs, known := ParseNVIDIAProcessOutput("1234, [N/A]\n5678, 256\n")
	if !known {
		t.Fatal("N/A memory failed attribution")
	}
	if len(procs) != 2 || procs[0].PID != 1234 || procs[0].VRAMBytes != 0 ||
		procs[1].PID != 5678 || procs[1].VRAMBytes != 256*1024*1024 {
		t.Fatalf("procs = %+v", procs)
	}
}
