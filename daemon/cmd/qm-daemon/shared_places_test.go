package main

import (
	"context"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/skippy"
)

// placesOffer asks for layers 4 to end.
func placesOffer(end uint64) *sharedproto.Message {
	return &sharedproto.Message{Chain: "chain-0001", StageIndex: 1, StageCount: 3, LayerStart: 4, LayerEnd: end,
		ChainSplits: []uint64{4, end}, ContextLen: 64, MaxSteps: 16, Batch: 1}
}

func placesPlan(t *testing.T) (*sharedDonorPlan, *governor.Governor) {
	plan := listedChainPlan()
	plan.Chain.warm = skippy.NewWarmPool(0)
	plan.MaxFirstQuantum, plan.FirstQuantum = 50*time.Millisecond, 2*time.Millisecond
	gov := newTestGovernor(t, chainEnvelope())
	if err := gov.ReportGuards(activeGuards()); err != nil {
		t.Fatal(err)
	}
	return plan, gov
}

func TestChainsShareOneLease(t *testing.T) {
	plan, gov := placesPlan(t)
	c := &plan.Chain.places
	canceled := 0
	join := func(end uint64) (*chainSeat, sharedproto.ErrorCode) {
		return plan.join(placesOffer(end), gov, activeGuards, func() { canceled++ })
	}
	var seats []*chainSeat
	for i := range chainplan.Places {
		seat, code := join(12)
		if seat == nil {
			t.Fatalf("chain %d: %s", i, code)
		}
		if seat.first != (i == 0) || seat.places != chainplan.Places || seat.lease != c.lease {
			t.Fatalf("chain %d: %+v", i, seat)
		}
		if i == 0 {
			if other, code := join(11); other != nil || code != sharedproto.ErrCodeBusy {
				t.Fatalf("other layers while a chat runs: %v, %s", other, code)
			}
		}
		seats = append(seats, seat)
	}
	if seat, code := join(12); seat != nil || code != sharedproto.ErrCodeBusy || !c.blocked() {
		t.Fatalf("one chain too many: %v, %s", seat, code)
	}
	seats[0].leave()
	seats[0].leave()
	if n, start, end := c.chats(); n != chainplan.Places-1 || start != 4 || end != 12 || !c.free() {
		t.Fatalf("%d chats on layers %d to %d", n, start, end)
	}

	// After a failure nobody joins until all have left.
	c.retire()
	if seat, _ := join(12); seat != nil || c.free() {
		t.Fatal("a chain joined a retired stage")
	}
	// Losing the lease ends every chat.
	c.cancelAll()
	if canceled != chainplan.Places-1 {
		t.Fatalf("%d chats were ended", canceled)
	}
	waited := make(chan struct{})
	go func() { c.wait(context.Background()); close(waited) }()
	for _, s := range seats[1:] {
		select {
		case <-waited:
			t.Fatal("a chain could be served too early")
		default:
		}
		s.leave()
	}
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for a place")
	}
	seat, code := join(11)
	if seat == nil || !seat.first {
		t.Fatalf("a new stage: %v, %s", seat, code)
	}
	seat.leave()
}

func TestPlacesFitTheMemory(t *testing.T) {
	req := governor.AdmissionRequest{KV: governor.KVConfig{KVHeads: 8}}
	for limit, want := range map[uint64]int{8: 1, 15: 1, 16: 2, 31: 3, 32: 4, 99: 4} {
		if got := morePlaces(4, req, func(r governor.AdmissionRequest) bool { return r.KV.KVHeads <= limit }); got != want {
			t.Errorf("room for %d heads: %d places, want %d", limit, got, want)
		}
	}
}

func TestMaintainerNodesServeOneChat(t *testing.T) {
	plan, _ := placesPlan(t)
	env := chainEnvelope()
	env.Operator = true
	env.Resources.CPU.DutyPct = governor.MaxOperatorCPUDutyPct
	gov := newTestGovernor(t, env)
	if err := gov.ReportGuards(activeGuards()); err != nil {
		t.Fatal(err)
	}
	seat, code := plan.join(placesOffer(12), gov, activeGuards, func() {})
	if seat == nil || seat.places != 1 {
		t.Fatalf("seat %+v, %s", seat, code)
	}
	seat.leave()
}

// A stage that does not load is tried with room for fewer chats before the PC is
// blamed.
func TestFewerPlacesAfterAFailedLoad(t *testing.T) {
	plan, gov := placesPlan(t)
	reports := 0
	plan.Chain.loaded = func(error) { reports++ }
	for _, want := range []int{4, 2, 1} {
		seat, code := plan.join(placesOffer(12), gov, activeGuards, func() {})
		if seat == nil || seat.places != want {
			t.Fatalf("seat %+v, %s, want %d places", seat, code, want)
		}
		if reports != 0 {
			t.Fatal("blamed too early")
		}
		plan.Chain.loadReport(&sharedproto.Message{ContextLen: 4096}, seat.places)(context.DeadlineExceeded)
		seat.leave()
	}
	if reports != 1 {
		t.Fatalf("%d reports", reports)
	}
}

func TestDonorWithAFreePlaceIsListedWhileItServes(t *testing.T) {
	plan := listedChainPlan()
	plan.Chain.warm = skippy.NewWarmPool(0)
	plan.Chain.places.most = 2
	l := startChainLoop(t, plan)
	first := l.listed("")
	if _, answer := l.join(first, 11); answer.Type != sharedproto.TypeStageAccept {
		t.Fatalf("answer = %+v", answer)
	}
	second := l.listed(first.SessionID)
	if second.QueuePosition != 1 || second.LayerStart != 4 || second.LayerEnd != 11 || second.RelayTicket == first.RelayTicket {
		t.Fatalf("listed with %+v", second)
	}
	if _, answer := l.join(second, 11); answer.Type != sharedproto.TypeStageAccept {
		t.Fatalf("answer = %+v", answer)
	}
	waitTrackerRoutes(t, l.rt.cli, l.plan.Manifest, "", 0) // full
}
