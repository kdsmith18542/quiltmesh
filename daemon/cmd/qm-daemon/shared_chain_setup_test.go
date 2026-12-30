package main

import (
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

type timedStage struct {
	sharednode.ChainWorker
	fresh bool
}

func (s timedStage) LoadTimes() (load, planning time.Duration, fresh bool) {
	return 7 * time.Second, 900 * time.Millisecond, s.fresh
}

func TestSetupLine(t *testing.T) {
	offer := &sharedproto.Message{Chain: "chain-secret", Req: "request-secret", LayerStart: 12, LayerEnd: 36}
	took := sharednode.ChainSetup{Start: 500 * time.Millisecond, Links: 300 * time.Millisecond, Load: 7 * time.Second}
	slow := took
	slow.Load, slow.Rehearsal = 300*time.Millisecond, 4*time.Second
	for _, c := range []struct {
		name  string
		took  sharednode.ChainSetup
		stage sharednode.ChainWorker
		want  string
	}{
		{"loaded for this chain", took, timedStage{fresh: true},
			"shared chain donor: layers 12 to 36 ready after 7500 ms: start 500, links 300, load 7000 (planning 900), trial passes 0"},
		{"loaded before, new route", slow, timedStage{},
			"shared chain donor: layers 12 to 36 ready after 4800 ms: start 500, links 300, loaded before, trial passes 4000"},
		{"nothing to wait for", took, timedStage{}, ""},
		{"a stage without times", took, nil, ""},
	} {
		if got := setupLine(offer, c.took, c.stage); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
