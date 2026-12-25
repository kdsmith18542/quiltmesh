package chain

import (
	"context"
	"errors"
	"math"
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

	// A late pass starts at the next of this many steps in a beat, so the relay
	// sees roughly how late it was. Waiting for a whole beat instead would
	// double the time of a pass that is late by a moment.
	lateSteps = 16
)

// ErrNoBeat reports a rehearsal with nothing to choose a beat from.
var ErrNoBeat = errors.New("chain: the rehearsal had no passes")

// Pacer makes the first stage start its passes on an even beat, so that when a
// message leaves does not show how long the pass before it took. The beat comes
// from a rehearsal with made-up tokens and never from a conversation
// (docs/design/chain-pass-spacing.md). It is kept even if passes later take
// longer, as they do in a long conversation: they then start a few steps late.
type Pacer struct {
	mu         sync.Mutex
	beat       time.Duration
	rehearsing bool
	took       []time.Duration // by the passes of a rehearsal
	last       time.Time       // when the previous pass was due to start
	sent, late int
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

// Settle ends the rehearsal and chooses the beat.
func (p *Pacer) Settle() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rehearsing = false
	if len(p.took) == 0 {
		return ErrNoBeat
	}
	p.beat = beatFor(p.took)
	p.sent, p.late, p.last, p.took = 0, 0, time.Time{}, nil
	return nil
}

// Begin starts a reply. It reports false if a rehearsal has to come first.
func (p *Pacer) Begin() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.beat == 0 {
		return false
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
	if need <= minBeat {
		return minBeat
	}
	n := math.Ceil(math.Log(float64(need)/float64(minBeat)) / math.Log(beatStep))
	return min(maxBeat, time.Duration(float64(minBeat)*math.Pow(beatStep, n)))
}
