package sharednode

import (
	"context"
	"fmt"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	// slotTokens is how many tokens one slot of a reply holds: as many as one
	// pass can add.
	slotTokens = 3
	slotName   = "slot"

	// A rehearsal times rehearsalPasses passes. A made-up text can end early,
	// so it may take several runs.
	rehearsalPasses = 12
	rehearsalRuns   = 4

	// endMark, added to a slot's count, says that the reply has no more tokens.
	// The slots after it are filler.
	endMark = 1 << 8
	// minFill is the least number of passes a reply appears to take, so that a
	// one-word reply looks like one of a few sentences.
	minFill = 32
	// fillMargin is how long before the end of a chain's time its filler stops.
	fillMargin = 30 * time.Second
)

// fillTotal returns how many passes and slots a reply that needs n appears to
// take: the next power of two, but no more than the longest reply can need.
func fillTotal(n int, longest uint64) int {
	total := minFill
	for total < n {
		total *= 2
	}
	if longest < uint64(total) {
		total = int(longest)
	}
	return max(total, n)
}

// chainSlot encodes at most slotTokens tokens, or none, as a tensor of one
// size: how many there are, the tokens, then zeros. ended says that the reply has
// no more.
func chainSlot(tokens []uint64, ended bool) (sharedproto.TensorSpec, []byte) {
	row := make([]uint64, 1+slotTokens)
	row[0] = uint64(copy(row[1:], tokens))
	if ended {
		row[0] += endMark
	}
	spec, data := ChainTokens(row)
	spec.Name = slotName
	return spec, data
}

// ReplyFromChain decodes part of a reply: a slot, which may hold no tokens, or a
// tensor made by ChainTokens. ended reports that the reply has no more tokens.
func ReplyFromChain(spec sharedproto.TensorSpec, data []byte) (tokens []uint64, ended bool, err error) {
	if spec.Name != slotName {
		tokens, err = TokensFromChain(spec, data)
		return tokens, false, err
	}
	spec.Name = "tokens"
	row, err := TokensFromChain(spec, data)
	if err != nil {
		return nil, false, err
	}
	if len(row) != 1+slotTokens {
		return nil, false, fmt.Errorf("%w: bad reply slot", ErrProtocol)
	}
	n := row[0]
	if ended = n >= endMark; ended {
		n -= endMark
	}
	if n > slotTokens {
		return nil, false, fmt.Errorf("%w: bad reply slot", ErrProtocol)
	}
	for _, t := range row[1+n:] {
		if t != 0 {
			return nil, false, fmt.Errorf("%w: bad reply slot", ErrProtocol)
		}
	}
	return row[1 : 1+n], ended, nil
}

// rehearse gives the worker's pacer a beat for route, unless it has one.
func rehearse(ctx context.Context, w ChainWorker, route string) error {
	pace := w.Pace()
	if pace == nil || pace.Begin(route) {
		return nil
	}
	pace.Rehearse()
	for round := 0; round < rehearsalRuns && pace.Rehearsed() < rehearsalPasses; round++ {
		if err := w.Rehearse(ctx, round, rehearsalPasses+2-pace.Rehearsed()); err != nil {
			return err
		}
		pace.NextRun()
	}
	pace.Settle(route)
	return nil
}

// steadyReply sends what run emits as one slot per beat, starting with the first
// token. A slot is sent empty when no token is waiting. When run is done,
// startFill is told how many slots the tokens need. It returns how many to send,
// which may be more, and a channel that says how the filler on the donors' links
// ended. Closing cut stops the filler.
func steadyReply(ctx context.Context, beat time.Duration, run func(context.Context, func([]uint64) error) error,
	send func(tokens []uint64, ended bool) error, startFill func(slots int) (int, <-chan error), cut <-chan struct{}) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tokens, done := make(chan []uint64), make(chan error, 1)
	go func() {
		done <- run(ctx, func(t []uint64) error {
			select {
			case tokens <- append([]uint64(nil), t...):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	var (
		waiting      []uint64
		tick         <-chan time.Time
		ended        bool
		marked       bool // the end was sent
		short        bool // the filler was cut
		count, total int
		filled       <-chan error
	)
	slot := func() error {
		n := min(len(waiting), slotTokens)
		part := waiting[:n]
		waiting = waiting[n:]
		marked = ended && len(waiting) == 0
		count++
		return send(part, marked)
	}
	start := func() error {
		ticker := time.NewTicker(beat)
		context.AfterFunc(ctx, ticker.Stop)
		tick = ticker.C
		return slot()
	}
	stop := func(err error) error {
		cancel()
		if !ended {
			<-done
		}
		return err
	}
	for !ended || !marked || count < total || filled != nil {
		select {
		case t := <-tokens:
			waiting = append(waiting, t...)
			if tick == nil {
				if err := start(); err != nil {
					return stop(err)
				}
			}
		case <-cut:
			cut, short, total = nil, true, 0
		case err := <-filled:
			if filled = nil; err != nil {
				return stop(err)
			}
		case <-tick:
			if ended && marked && count >= total {
				continue // the links are not done yet
			}
			if err := slot(); err != nil {
				return stop(err)
			}
		case err := <-done:
			ended = true
			if err != nil {
				return err
			}
			total, filled = startFill(count + max(1, (len(waiting)+slotTokens-1)/slotTokens))
			if short {
				total = 0
			}
			if tick == nil { // the reply is empty
				if err := start(); err != nil {
					return stop(err)
				}
			}
		case <-ctx.Done():
			return stop(ctx.Err())
		}
	}
	return nil
}
