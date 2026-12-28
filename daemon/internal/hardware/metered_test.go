package hardware

import "testing"

func TestMeteredEnvOverride(t *testing.T) {
	cases := map[string]MeteredState{
		"1":       MeteredYes,
		"true":    MeteredYes,
		"yes":     MeteredYes,
		"0":       MeteredNo,
		"false":   MeteredNo,
		"no":      MeteredNo,
		"unknown": MeteredUnknown,
		"?":       MeteredUnknown,
		"bogus":   MeteredUnknown,
	}
	for value, want := range cases {
		t.Setenv("QUILTMESH_METERED", value)
		if got := DetectMetered(); got != want {
			t.Errorf("QUILTMESH_METERED=%q DetectMetered() = %s, want %s", value, got, want)
		}
	}
}
