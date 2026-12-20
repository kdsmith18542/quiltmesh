package relaywire

import (
	"errors"
	"testing"
	"time"
)

func TestSealPaddedFloorHidesContentSize(t *testing.T) {
	nowTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	rs, ds, _, _ := establishPair(t, func() time.Time { return nowTime }, time.Hour)
	small, err := rs.SealPadded(FrameData, []byte("a"), 600)
	if err != nil {
		t.Fatal(err)
	}
	big, err := rs.Seal(FrameData, make([]byte, 600))
	if err != nil {
		t.Fatal(err)
	}
	if len(small) != len(big) {
		t.Fatalf("floored frame is %d bytes, a 600-byte frame %d", len(small), len(big))
	}
	if _, plain, err := ds.Open(small); err != nil || string(plain) != "a" {
		t.Fatalf("open floored frame = %q, %v", plain, err)
	}
	// A floor never shrinks a frame below its own bucket.
	f, err := rs.SealPadded(FrameData, make([]byte, 600), 1)
	if err != nil || len(f) != len(big) {
		t.Fatalf("floor below content: len %d err %v, want %d", len(f), err, len(big))
	}
	if _, err := rs.SealPadded(FrameControl, []byte("a"), MaxControlPayload+1); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized floor err = %v, want ErrFrameTooLarge", err)
	}
}
