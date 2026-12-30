package chain

import (
	"context"
	"slices"
	"sync"
	"time"
)

const (
	// Beats are minBeat and each beatStep times the one before, so that the
	// relay learns only roughly how fast a route is.
	minBeat  = 5 * time.Millisecond
	maxBeat  = 10 * time.Second
	beatStep = 1.02
	// noBeat is used if the model ends every made-up text at once. It is slower
	// than most routes need, so that passes still wait for it.
	noBeat = 500 * time.Millisecond

	// A late pass starts at the next of this many steps in a beat, so the relay
	// sees roughly how late it was. Waiting for a whole beat instead would
	// double the time of a pass that is late by a moment.
	lateSteps = 16
)

// Pacer makes the first stage start its passes on an even beat, so that when a
// message leaves does not show how long the pass before it took. The beat comes
// from a rehearsal with made-up tokens and never from a conversation
// (docs/design/chain-pass-spacing.md). It is kept even if passes later take
// longer, as they do in a long conversation: they then start a few steps late.
// Another route gets its own beat.
type Pacer struct {
	mu         sync.Mutex
	beat       time.Duration
	route      string // the beat is for
	rehearsing bool
	took       []time.Duration // by the passes of a rehearsal
	last       time.Time       // when the previous pass was due to start
	sent, late int
	// holds are how long this stage took over its last passes.
	holds    []time.Duration
	nextHold int
	size     int           // of the last pass's message
	slip     time.Duration // how late timers fire
	beats    *Beats        // nil if the pacer has no others beside it
}

// maxBeats bounds the routes whose beat is remembered.
const maxBeats = 32

// Beats holds the beats of routes for the pacers of one loaded stage, so that a
// chat needs no rehearsal on a route that another one has used.
type Beats struct {
	mu     sync.Mutex
	routes map[string]time.Duration
}

// NewPacer returns a pacer that shares its beats.
func (b *Beats) NewPacer() *Pacer { return &Pacer{beats: b} }

func (b *Beats) get(route string) time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.routes[route]
}

func (b *Beats) set(route string, beat time.Duration) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.routes == nil || len(b.routes) >= maxBeats {
		b.routes = map[string]time.Duration{}
	}
	b.routes[route] = beat
}

// PaceStats counts one reply's passes and those that started late.
type PaceStats struct {
	Beat       time.Duration
	Sent, Late int
}

// Rehearse starts timing passes without holding them.
func (p *Pacer) Rehearse() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rehearsing, p.last, p.took = true, time.Time{}, nil
}

// Rehearsed returns how many passes were timed since Rehearse.
func (p *Pacer) Rehearsed() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.took)
}

// NextRun keeps the time between two runs of a rehearsal from counting.
func (p *Pacer) NextRun() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = time.Time{}
}

// Settle ends the rehearsal and chooses the beat for route.
func (p *Pacer) Settle(route string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rehearsing, p.route, p.beat = false, route, noBeat
	if len(p.took) > 0 {
		p.beat = beatFor(p.took)
	}
	p.beats.set(route, p.beat)
	p.sent, p.late, p.last, p.took = 0, 0, time.Time{}, nil
}

// Begin starts a reply over route. It reports false if a rehearsal has to come
// first.
func (p *Pacer) Begin(route string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.beat == 0 || p.route != route {
		known := p.beats.get(route)
		if known == 0 {
			return false
		}
		p.route, p.beat = route, known
	}
	p.last, p.sent, p.late = time.Time{}, 0, 0
	return true
}

// Stats describes the reply since Begin.
func (p *Pacer) Stats() PaceStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return PaceStats{Beat: p.beat, Sent: p.sent, Late: p.late}
}

// wait returns when the next pass may start. The first one starts at once.
func (p *Pacer) wait(ctx context.Context) error {
	at := p.next(time.Now())
	if at.IsZero() {
		return nil
	}
	select {
	case <-time.After(time.Until(at)):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// next returns when a pass that is ready now may start, or zero for at once.
func (p *Pacer) next(now time.Time) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	last := p.last
	p.last = now
	if p.rehearsing {
		if !last.IsZero() {
			p.took = append(p.took, now.Sub(last))
		}
		return time.Time{}
	}
	p.sent++
	if p.beat == 0 || last.IsZero() {
		return time.Time{}
	}
	at := last.Add(p.beat)
	if now.After(at) {
		p.late++
		step := p.beat / lateSteps
		at = at.Add((now.Sub(at) + step - 1) / step * step)
	}
	p.last = at
	return at
}

// beatFor returns the shortest beat that half the passes keep to. Home and
// relay links vary a lot from pass to pass: a longer beat makes every pass wait
// for the slow ones, which costs more than starting those a few steps late.
func beatFor(took []time.Duration) time.Duration {
	sorted := slices.Sorted(slices.Values(took))
	need := sorted[(len(sorted)-1)/2]
	beat := minBeat
	for beat < need && beat < maxBeat {
		beat = time.Duration(float64(beat) * beatStep)
	}
	return min(beat, maxBeat)
}
