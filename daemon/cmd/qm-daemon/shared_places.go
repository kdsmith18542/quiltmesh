package main

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// chainPlaces is the use that a donor's chains make of its one loaded stage. The
// first chain gets a governor lease for as many chats as the memory allows, and
// chains that ask for the same stage join it until the places run out. The lease
// ends with the last of them.
type chainPlaces struct {
	mu      sync.Mutex
	lease   *chainLease // nil while there is no chain
	offer   *sharedproto.Message
	draft   string // the guessing model the stage may use
	most    int    // chats at once, 0 for chainplan.Places
	places  int
	seats   map[*chainSeat]context.CancelFunc
	retired bool // no chain may join any more
	// changed gets a value when a chain joined or left.
	changed chan struct{}
}

// chainSeat is one chain's place.
type chainSeat struct {
	from   *chainPlaces
	lease  *chainLease
	draft  string
	places int  // of the whole stage
	first  bool // the lease was made for this chain
}

// notify returns the channel that says when a chain joined or left.
func (p *chainPlaces) notify() chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.notifyLocked()
}

func (p *chainPlaces) notifyLocked() chan struct{} {
	if p.changed == nil {
		p.changed = make(chan struct{}, 1)
	}
	return p.changed
}

func (p *chainPlaces) tellLocked() {
	select {
	case p.notifyLocked() <- struct{}{}:
	default:
	}
}

// tell says that something changed which decides whether to list the donor.
func (p *chainPlaces) tell() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tellLocked()
}

// free reports whether another chain could join those there are.
func (p *chainPlaces) free() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.seats) < p.places && !p.retired
}

// chats returns how many chains there are, and the layers they use.
func (p *chainPlaces) chats() (n int, start, end uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n = len(p.seats); n > 0 {
		start, end = p.offer.LayerStart, p.offer.LayerEnd
	}
	return n, start, end
}

// blocked reports whether there are chains, but no other can join them.
func (p *chainPlaces) blocked() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.seats) > 0 && (p.retired || len(p.seats) >= p.places)
}

// wait returns once a chain could be served.
func (p *chainPlaces) wait(ctx context.Context) {
	for p.blocked() {
		select {
		case <-ctx.Done():
			return
		case <-p.notify():
		}
	}
}

// fewer halves the number of chats to load the next stage for, after one for so
// many did not load.
func (p *chainPlaces) fewer(places int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.most = max(1, places/2)
}

// retire keeps chains from joining until all have left.
func (p *chainPlaces) retire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.retired = len(p.seats) > 0
}

// sameStage reports whether two offers can use the same loaded stage.
func sameStage(a, b *sharedproto.Message) bool {
	return stageRunID(a) == stageRunID(b) && a.StageIndex == b.StageIndex && a.Keep == b.Keep &&
		a.LayerStart == b.LayerStart && a.LayerEnd == b.LayerEnd && slices.Equal(a.ChainSplits, b.ChainSplits)
}

// join finds a place for the chain that offer asks for. cancel is called if the
// lease is lost.
func (p *sharedDonorPlan) join(offer *sharedproto.Message, gov governor.Controller, guards func() governor.GuardState,
	cancel context.CancelFunc) (*chainSeat, sharedproto.ErrorCode) {
	c := &p.Chain.places
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.seats) > 0 {
		req, code := p.chainRequest(c.lease.id, offer)
		switch {
		case code != "":
			return nil, code
		case c.retired || len(c.seats) >= c.places || !sameStage(c.offer, offer):
			return nil, sharedproto.ErrCodeBusy
		}
		if ok, _ := gov.CanStartQuantum(c.lease.id, req.Resource, guards(), time.Now(), req.FirstQuantum); !ok {
			return nil, sharedproto.ErrCodeBusy
		}
		return c.seatLocked(cancel, false), ""
	}
	granted, err := gov.GrantLease(time.Now())
	if err != nil || granted.ID == "" {
		return nil, sharedproto.ErrCodeBusy
	}
	req, code := p.chainRequest(granted.ID, offer)
	if code == "" {
		limits := p.specFor(granted.ID, 1).Limits
		admit := func(r governor.AdmissionRequest) bool {
			return gov.Admit(r, limits, guards(), time.Now()).Admitted
		}
		var ok bool
		if c.draft, ok = p.Chain.admitWithDraft(offer, req, admit); !ok {
			code = sharedproto.ErrCodeCap
		} else if ok, _ := gov.CanStartQuantum(granted.ID, req.Resource, guards(), time.Now(), req.FirstQuantum); !ok {
			code = sharedproto.ErrCodeBusy
		} else {
			if c.draft != "" {
				req.WeightsBytes += p.Chain.draftMemory()
			}
			c.places = 1
			// Without a pool, each chain loads its own stage.
			if p.Chain.warm != nil && !gov.Envelope().Operator {
				c.places = morePlaces(cmp.Or(c.most, chainplan.Places), req, admit)
			}
		}
	}
	if code != "" {
		gov.RevokeLease(granted.ID)
		return nil, code
	}
	c.offer, c.retired = offer, false
	c.lease = &chainLease{gov: gov, guards: guards, cancel: c.cancelAll}
	c.lease.hold(granted.ID, req.Resource)
	return c.seatLocked(cancel, true), ""
}

// morePlaces returns for how many chats, at most the given number, there is
// memory, given that there is for the one of req.
func morePlaces(most int, req governor.AdmissionRequest, admit func(governor.AdmissionRequest) bool) int {
	for n := most; n > 1; n-- {
		more := req
		more.KV.KVHeads *= uint64(n) // each chat has its own keys and values
		if admit(more) {
			return n
		}
	}
	return 1
}

func (p *chainPlaces) seatLocked(cancel context.CancelFunc, first bool) *chainSeat {
	s := &chainSeat{from: p, lease: p.lease, draft: p.draft, places: p.places, first: first}
	if p.seats == nil {
		p.seats = map[*chainSeat]context.CancelFunc{}
	}
	p.seats[s] = cancel
	p.tellLocked()
	return s
}

func (p *chainPlaces) cancelAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, cancel := range p.seats {
		cancel()
	}
}

// leave gives the place back.
func (s *chainSeat) leave() {
	if s == nil {
		return
	}
	p := s.from
	p.mu.Lock()
	delete(p.seats, s)
	var last *chainLease
	if len(p.seats) == 0 {
		last, p.lease, p.offer, p.retired, p.places = p.lease, nil, nil, false, 0
	}
	p.tellLocked()
	p.mu.Unlock()
	if last != nil {
		last.release() // waits for a renewal, which may call cancelAll
	}
}
