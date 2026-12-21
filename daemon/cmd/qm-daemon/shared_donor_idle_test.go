package main

import (
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
)

func TestSharedDonorIdleSessionTTLWithinIntroduceSkew(t *testing.T) {
	if sharedDonorIdleSessionTTL <= 0 || sharedDonorIdleSessionTTL >= time.Duration(relaywire.MaxClockSkew) {
		t.Fatalf("idle TTL %v must be >0 and under relaywire.MaxClockSkew %v", sharedDonorIdleSessionTTL, relaywire.MaxClockSkew)
	}
}
