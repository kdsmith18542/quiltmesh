//go:build darwin

package hardware

import (
	"testing"
	"time"
)

func TestParseIoregIdle(t *testing.T) {
	if d, ok := parseIoregIdle(`"HIDIdleTime" = 7000000000`); !ok || d != 7*time.Second {
		t.Fatalf("ioreg parse = %v %v", d, ok)
	}
	if _, ok := parseIoregIdle(`nothing`); ok {
		t.Fatal("accepted missing HIDIdleTime")
	}
}
