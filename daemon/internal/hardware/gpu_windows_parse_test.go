package hardware

import "testing"

func TestParseWindowsProcessMemory(t *testing.T) {
	procs, ok := parseWindowsProcessMemory([]gpuCounterItem{
		{Name: "pid_123_luid_0x0_0x1_phys_0", Value: 1024, Valid: true},
		{Name: "pid_123_luid_0x0_0x2_phys_0", Value: 2048, Valid: true},
		{Name: "pid_456_luid_0x0_0x1_phys_0", Value: 4096, Valid: true},
	})
	if !ok || len(procs) != 2 {
		t.Fatalf("processes = %+v known=%v", procs, ok)
	}
	byPID := map[int]uint64{}
	for _, p := range procs {
		byPID[p.PID] = p.VRAMBytes
	}
	if byPID[123] != 3072 || byPID[456] != 4096 {
		t.Fatalf("byPID = %v", byPID)
	}
	if _, ok := parseWindowsProcessMemory(nil); ok {
		t.Fatal("took an empty list for no use of the card")
	}
	if _, ok := parseWindowsProcessMemory([]gpuCounterItem{{Name: "bad", Valid: true}}); ok {
		t.Fatal("accepted malformed instance")
	}
	if _, ok := parseWindowsProcessMemory([]gpuCounterItem{{Name: "pid_123_x", Value: -1, Valid: true}}); ok {
		t.Fatal("accepted negative value")
	}
}

func TestParseWindowsEngineUtilization(t *testing.T) {
	items := []gpuCounterItem{
		{Name: "pid_1_luid_0_0x1_phys_0_eng_1_engtype_3D", Value: 30, Valid: true},
		{Name: "pid_2_luid_0_0x1_phys_0_eng_1_engtype_3D", Value: 20, Valid: true},
		{Name: "pid_1_luid_0_0x1_phys_0_eng_2_engtype_Copy", Value: 10, Valid: true},
		{Name: "pid_3_luid_0_0x1_phys_0_eng_3_engtype_Compute", Value: 150, Valid: true},
	}
	got, ok := parseWindowsEngineUtilization(items)
	if !ok || got != 100 {
		t.Fatalf("utilization = %v known=%v, want capped 100", got, ok)
	}
	items = items[:3]
	got, ok = parseWindowsEngineUtilization(items)
	if !ok || got != 50 {
		t.Fatalf("utilization = %v known=%v, want 50", got, ok)
	}
	if _, ok := parseWindowsEngineUtilization([]gpuCounterItem{{Name: "pid_1_bad", Value: 1, Valid: true}}); ok {
		t.Fatal("accepted malformed engine instance")
	}
}

func TestSumWindowsAdapterMemory(t *testing.T) {
	if got, ok := sumWindowsAdapterMemory([]gpuCounterItem{{Value: 100, Valid: true}, {Value: 250, Valid: true}}); !ok || got != 350 {
		t.Fatalf("sum = %d ok=%v", got, ok)
	}
	if _, ok := sumWindowsAdapterMemory([]gpuCounterItem{{Value: 1, Valid: false}}); ok {
		t.Fatal("accepted invalid counter status")
	}
}
