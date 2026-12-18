package hardware

import "testing"

func TestMeteredEnvOverride(t *testing.T) {
	t.Setenv("QUILTMESH_METERED", "1")
	if !IsMetered() {
		t.Fatal("QUILTMESH_METERED=1 not honored")
	}
	t.Setenv("QUILTMESH_METERED", "0")
	if IsMetered() {
		t.Fatal("QUILTMESH_METERED=0 not honored")
	}
}
