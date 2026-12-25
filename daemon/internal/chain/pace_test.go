package chain

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBeatFor(t *testing.T) {
	ms := func(v ...int) (out []time.Duration) {
		for _, x := range v {
			out = append(out, time.Duration(x)*time.Millisecond)
		}
		return
	}
	for _, c := range []struct {
		gaps     []time.Duration
		min, max time.Duration
	}{
		{ms(1), minBeat, minBeat},
		{ms(360, 370, 365), 365 * time.Millisecond, 373 * time.Millisecond},
		// Slow passes set the beat only when they are most of them.
		{ms(100, 900, 100, 900), 100 * time.Millisecond, 102 * time.Millisecond},
		{ms(100, 900, 900), 900 * time.Millisecond, 919 * time.Millisecond},
		{ms(60000), maxBeat, maxBeat},
	} {
		if got := beatFor(c.gaps); got < c.min || got > c.max {
			t.Errorf("beatFor(%v) = %v, want %v to %v", c.gaps, got, c.min, c.max)
		}
	}
	// Routes of nearly the same speed share a beat.
	if a, b := beatFor(ms(361)), beatFor(ms(362)); a != b {
		t.Errorf("%v and %v", a, b)
	}
}

func TestPacerHoldsPassesToTheBeat(t *testing.T) {
	ctx := context.Background()
	p := &Pacer{}
	if p.Begin("a") {
		t.Fatal("began without a beat")
	}
	p.Rehearse()
	p.Settle("a")
	if beat := p.Stats().Beat; beat != noBeat {
		t.Fatalf("empty rehearsal gave %v", beat)
	}
	if p.Begin("b") {
		t.Fatal("used the beat of another route")
	}
	p.Rehearse()
	for range 2 {
		for range 3 {
			_ = p.wait(ctx)
			time.Sleep(20 * time.Millisecond)
		}
		p.NextRun()
		time.Sleep(100 * time.Millisecond) // not a pass
	}
	if n := p.Rehearsed(); n != 4 {
		t.Fatalf("%d passes timed", n)
	}
	p.Settle("b")
	beat := p.Stats().Beat
	if beat < 20*time.Millisecond || beat > 80*time.Millisecond {
		t.Fatalf("beat %v", beat)
	}
	if !p.Begin("b") {
		t.Fatal("no beat after a rehearsal")
	}
	// A quick pass waits for the beat, and a late one for the next step.
	at := time.Now()
	if due := p.next(at); !due.IsZero() {
		t.Fatalf("the first pass waits until %v", due)
	}
	step := beat / lateSteps
	for i, c := range []struct{ took, want time.Duration }{
		{0, beat}, {beat / 2, beat}, {beat, beat},
		{beat + 1, beat + step}, {beat + 3*step - 1, beat + 3*step}, {3 * beat, 3 * beat}, {0, beat},
	} {
		due := p.next(at.Add(c.took))
		if got := due.Sub(at); got < c.want || got > c.want+step {
			t.Errorf("pass %d started %v after the last, want %v", i, got, c.want)
		}
		at = due
	}
	if s := p.Stats(); s.Sent != 8 || s.Late != 3 {
		t.Errorf("%+v", s)
	}
	began := time.Now()
	p.last = began
	if err := p.wait(ctx); err != nil || time.Since(began) < beat {
		t.Errorf("waited %v, %v", time.Since(began), err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.wait(ended); !errors.Is(err, context.Canceled) {
		t.Errorf("after the end: %v", err)
	}
}
