package chainplan

import "testing"

func TestDraftFor(t *testing.T) {
	d, err := DraftFor("qwen3-8b-q4km")
	if err != nil || d == nil {
		t.Fatalf("draft = %+v, %v", d, err)
	}
	if d.ID != "qwen3-0.6b-q8" || d.Disk != 639446688 {
		t.Errorf("draft %s takes %d bytes of disk", d.ID, d.Disk)
	}
	// Its tensors, the keys and values of 28 layers at the Shared context
	// length, and the working buffers.
	kv := uint64(28) * 2 * 8 * 128 * 2 * ContextTokens
	if want := d.Disk + kv + 256<<20; d.Memory > want || d.Memory+(10<<20) < want {
		t.Errorf("memory = %d, want about %d", d.Memory, want)
	}
	for _, id := range []string{"qwen4-35b-a3b-q4km", "glm-4.7-flash-q4km", "unknown"} {
		if d, err := DraftFor(id); d != nil || err != nil {
			t.Errorf("%s: draft = %+v, %v", id, d, err)
		}
	}
}
