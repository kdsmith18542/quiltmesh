package privacy

import "testing"

func TestZeroWipesBuffers(t *testing.T) {
	b := []byte{1, 2, 3, 4, 5}
	Zero(b)
	for _, v := range b {
		if v != 0 {
			t.Fatalf("byte buffer not zeroed: %v", b)
		}
	}
	u := []uint64{9, 8, 7}
	ZeroUint64(u)
	for _, v := range u {
		if v != 0 {
			t.Fatalf("uint64 buffer not zeroed: %v", u)
		}
	}
	Zero(nil)
	ZeroUint64(nil)
}
