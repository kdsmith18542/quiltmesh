package transfer

import "testing"

func TestUploadRateMbit(t *testing.T) {
	if got := uploadRateMbit(10, 20); got != 2 {
		t.Fatalf("10%% of 20 Mbit = %v, want 2", got)
	}
	if got := uploadRateMbit(5, 100); got != 5 {
		t.Fatalf("5%% of 100 Mbit = %v, want 5", got)
	}
	if got := uploadRateMbit(0, 100); got != 0 {
		t.Fatalf("0%% upload cap = %v, want 0", got)
	}
	if got := uploadRateMbit(50, 100); got != 10 {
		t.Fatalf("above 10%% must clamp: %v", got)
	}
}
