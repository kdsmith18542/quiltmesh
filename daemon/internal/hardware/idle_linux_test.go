//go:build linux

package hardware

import (
	"testing"
	"time"
)

func TestParseIdleOutputs(t *testing.T) {
	if d, ok := parseXprintidle("12345\n"); !ok || d != 12345*time.Millisecond {
		t.Fatalf("xprintidle parse = %v %v", d, ok)
	}
	if _, ok := parseXprintidle("bad"); ok {
		t.Fatal("accepted bad xprintidle output")
	}
	if d, ok := parseGdbusIdle("(uint64 60000,)\n"); !ok || d != time.Minute {
		t.Fatalf("gdbus idle parse = %v %v", d, ok)
	}
	if _, ok := parseGdbusIdle("()"); ok {
		t.Fatal("accepted bad gdbus output")
	}
}
