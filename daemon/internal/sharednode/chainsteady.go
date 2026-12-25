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
)

// chainSlot encodes at most slotTokens tokens, or none, as a tensor of one
// size: how many there are, the tokens, then zeros.
func chainSlot(tokens []uint64) (sharedproto.TensorSpec, []byte) {
	row := make([]uint64, 1+slotTokens)
	row[0] = uint64(copy(row[1:], tokens))
	spec, data := ChainTokens(row)
	spec.Name = slotName
	return spec, data
}

// ReplyFromChain decodes part of a reply: a slot, which may hold no tokens, or a
// tensor made by ChainTokens.
func ReplyFromChain(spec sharedproto.TensorSpec, data []byte) ([]uint64, error) {
	if spec.Name != slotName {
		return TokensFromChain(spec, data)
	}
	spec.Name = "tokens"
	row, err := TokensFromChain(spec, data)
	if err != nil {
		return nil, err
	}
	if len(row) != 1+slotTokens || row[0] > slotTokens {
		return nil, fmt.Errorf("%w: bad reply slot", ErrProtocol)
	}
	for _, t := range row[1+row[0]:] {
		if t != 0 {
			return nil, fmt.Errorf("%w: bad reply slot", ErrProtocol)
		}
	}
	return row[1 : 1+row[0]], nil
}

// rehearse gives the worker's pacer a beat, unless it has one.
func rehearse(ctx context.Context, w ChainWorker) error {
	pace := w.Pace()
	if pace == nil || pace.Begin() {
		return nil
	}
	pace.Rehearse()
	for round := 0; round < rehearsalRuns && pace.Rehearsed() < rehearsalPasses; round++ {
		if err := w.Rehearse(ctx, round, rehearsalPasses+2-pace.Rehearsed()); err != nil {
			return err
		}
		pace.NextRun()
	}
	if err := pace.Settle(); err != nil {
		return err
	}
	pace.Begin()
	return nil
}

// steadyReply sends what run emits as one slot per beat, from the first token to
// the last. A slot is sent empty when no token is waiting.
func steadyReply(ctx context.Context, beat time.Duration, run func(context.Context, func([]uint64) error) error,
	send func([]uint64) error) error {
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
		waiting []uint64
		tick    <-chan time.Time
		ended   bool
	)
	slot := func() error {
		n := min(len(waiting), slotTokens)
		err := send(waiting[:n])
		waiting = waiting[n:]
		return err
	}
	stop := func(err error) error {
		cancel()
		if !ended {
			<-done
		}
		return err
	}
	for !ended || len(waiting) > 0 {
		select {
		case t := <-tokens:
			waiting = append(waiting, t...)
			if tick == nil {
				ticker := time.NewTicker(beat)
				defer ticker.Stop()
				tick = ticker.C
				if err := slot(); err != nil {
					return stop(err)
				}
			}
		case <-tick:
			if err := slot(); err != nil {
				return stop(err)
			}
		case err := <-done:
			ended = true
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return stop(ctx.Err())
		}
	}
	return nil
}
