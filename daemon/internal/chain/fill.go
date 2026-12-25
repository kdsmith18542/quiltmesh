package chain

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"
)

// farewellWait bounds the wait for the next stage's answer to a farewell.
const farewellWait = 10 * time.Second

var errFarewell = errors.New("chain: the next stage did not confirm the end of the reply")

// Filler hides when a reply over a chain ended. After the last pass the first
// stage keeps sending passes that hold nothing, on the same beat and padded like
// real ones, and each later stage passes them on after as long as its own passes
// took. No stage computes anything for them. One Filler serves both links of a
// stage for one reply (docs/design/chain-pass-spacing.md).
type Filler struct {
	pace     *Pacer
	first    bool
	farewell func([]byte) []byte

	mu        sync.Mutex
	send      func(size int) error
	arrived   time.Time // when the last pass came in
	started   bool      // a pass has left
	passing   bool      // a later stage holds a filler pass
	replying  bool
	swallow   int  // bytes of the real answer still to come
	said      bool // the worker ended the reply
	back      chan struct{}
	over      chan struct{} // closed when the worker ended the reply
	free      chan struct{} // closed when the worker's messages may leave again
	freeOnce  sync.Once
	confirmed chan struct{} // closed when the next stage answered the farewell
}

// NewFiller returns the filler of a stage that keeps its pass times in pace.
// farewell is for the first stage: it returns nil, or, for the message with
// which its worker ends a reply, what the next stage will answer. The worker
// gets that answer at once and the message leaves after the filler.
func NewFiller(pace *Pacer, first bool, farewell func([]byte) []byte) *Filler {
	return &Filler{pace: pace, first: first, farewell: farewell, back: make(chan struct{}, 1),
		over: make(chan struct{}), free: make(chan struct{}), confirmed: make(chan struct{})}
}

// Begin says that what the worker sends from now on belongs to the reply and no
// longer to a rehearsal.
func (f *Filler) Begin() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replying, f.started = true, false
}

// Fill sends passes without content until the reply has total of them, done is
// closed or ctx ends, and then lets the worker's farewell go. It returns once the
// next stage has answered that.
func (f *Filler) Fill(ctx context.Context, total int, done <-chan struct{}) error {
	defer f.release()
	for f.pace.Stats().Sent < total {
		select {
		case <-done:
			return f.finish(ctx)
		default:
		}
		f.mu.Lock()
		arrived, send := f.arrived, f.send
		f.mu.Unlock()
		if err := f.pace.hold(ctx, arrived); err != nil {
			return err
		}
		if err := f.pace.wait(ctx); err != nil {
			return err
		}
		if err := send(f.pace.passSize()); err != nil {
			return err
		}
		select {
		case <-f.back:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.finish(ctx)
}

func (f *Filler) release() { f.freeOnce.Do(func() { close(f.free) }) }

func (f *Filler) finish(ctx context.Context) error {
	f.release()
	f.mu.Lock()
	said := f.said
	f.mu.Unlock()
	if !said {
		return nil
	}
	select {
	case <-f.confirmed:
		return nil
	case <-time.After(farewellWait):
		return errFarewell
	case <-ctx.Done():
		return ctx.Err()
	}
}

// bind gives the filler the way to send a pass without content.
func (f *Filler) bind(send func(size int) error) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.send = send
}

// came notes that a message for the worker came in.
func (f *Filler) came() {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.arrived = time.Now()
}

// leaves is called when the worker finished a pass's message, of size bytes. It
// returns when that may be sent.
func (f *Filler) leaves(ctx context.Context, size int) error {
	if f == nil || f.pace == nil {
		return nil
	}
	f.mu.Lock()
	// The first pass follows the prompt, which takes longer.
	if f.started {
		f.pace.held(time.Since(f.arrived), size)
	}
	f.started = true
	f.mu.Unlock()
	if !f.first {
		return nil
	}
	return f.pace.wait(ctx)
}

// ends returns the answer to a message with which the worker ends the reply, and
// nil for any other.
func (f *Filler) ends(sent []byte) []byte {
	if f == nil || !f.first || f.farewell == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.replying || f.said {
		return nil
	}
	answer := f.farewell(sent)
	if len(answer) > 0 {
		f.said, f.swallow = true, len(answer)
		close(f.over)
	}
	return answer
}

// clear waits until what the worker sends cannot show that the reply is over.
func (f *Filler) clear(ctx context.Context) error {
	if f == nil {
		return nil
	}
	select {
	case <-f.over:
	default:
		return nil
	}
	select {
	case <-f.free:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// drop removes from data what answers the farewell: the worker has that answer.
func (f *Filler) drop(data []byte) []byte {
	if f == nil {
		return data
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.swallow == 0 || len(data) == 0 {
		return data
	}
	n := min(f.swallow, len(data))
	if f.swallow -= n; f.swallow == 0 {
		close(f.confirmed)
	}
	return data[n:]
}

// pass handles a pass without content that came in.
func (f *Filler) pass(ctx context.Context) error {
	if f == nil || f.pace == nil {
		return errRecord
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.arrived = time.Now()
	if f.first {
		select {
		case f.back <- struct{}{}:
			return nil
		default:
			return errRecord
		}
	}
	if f.passing || f.send == nil {
		return errRecord
	}
	f.passing = true
	send, arrived := f.send, f.arrived
	go func() {
		if f.pace.hold(ctx, arrived) != nil {
			return
		}
		f.mu.Lock()
		f.passing = false
		f.mu.Unlock()
		_ = send(f.pace.passSize()) // a broken link ends the chain by itself
	}()
	return nil
}

// recentHolds is how many of a stage's last passes say how long filler is held.
// It is small so that filler resembles the end of the reply and not earlier text.
const recentHolds = 8

// maxSlip is the most by which a timer is expected to be late.
const maxSlip = 5 * time.Millisecond

// held records how long the stage took over a pass and the size of its message.
func (p *Pacer) held(took time.Duration, size int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.size = size
	if len(p.holds) < recentHolds {
		p.holds = append(p.holds, took)
		return
	}
	p.holds[p.nextHold] = took
	p.nextHold = (p.nextHold + 1) % recentHolds
}

// passSize is how large the message of the last pass was.
func (p *Pacer) passSize() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.size
}

// hold waits as long after arrived as one of the recent passes took.
func (p *Pacer) hold(ctx context.Context, arrived time.Time) error {
	p.mu.Lock()
	var took time.Duration
	if len(p.holds) > 0 {
		took = p.holds[rand.IntN(len(p.holds))]
	}
	due := arrived.Add(took)
	early := p.slip
	p.mu.Unlock()
	select {
	case <-time.After(time.Until(due) - early):
	case <-ctx.Done():
		return ctx.Err()
	}
	// Timers fire a little late, which would make filler slower than passes.
	late := time.Since(due) + early
	p.mu.Lock()
	defer p.mu.Unlock()
	if late < maxSlip {
		p.slip += (late - p.slip) / 4
	}
	return nil
}
