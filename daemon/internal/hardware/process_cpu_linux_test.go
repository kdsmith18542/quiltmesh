//go:build linux

package hardware

import (
	"testing"
	"time"
)

func TestParseProcStatCPUTime(t *testing.T) {
	// comm containing spaces and parentheses, followed by the standard
	// post-comm columns through stime (fields 3..15).
	raw := "1234 (llama server (test)) S 1 2 3 4 5 6 7 8 9 10 1234 77 0 0"
	got, ok := parseProcStatCPUTime(raw)
	if !ok {
		t.Fatal("parseProcStatCPUTime failed")
	}
	if want := time.Duration(1234+77) * (time.Second / linuxUserHZ); got != want {
		t.Fatalf("cpu time = %v, want %v", got, want)
	}
	if _, ok := parseProcStatCPUTime("short"); ok {
		t.Fatal("accepted malformed stat line")
	}
}
