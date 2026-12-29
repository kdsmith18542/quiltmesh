package sharednode

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

func TestReplySlotsHaveOneSize(t *testing.T) {
	size := -1
	for _, want := range [][]uint64{nil, {0}, {5, 6}, {7, 8, 9}} {
		spec, data := chainSlot(want, false)
		if size >= 0 && len(data) != size {
			t.Errorf("%v takes %d bytes, not %d", want, len(data), size)
		}
		size = len(data)
		if got, _, err := ReplyFromChain(spec, data); err != nil || !slices.Equal(got, want) {
			t.Errorf("%v came back as %v, %v", want, got, err)
		}
	}
	spec, data := ChainTokens([]uint64{1, 2, 3, 4, 5})
	if got, _, err := ReplyFromChain(spec, data); err != nil || len(got) != 5 {
		t.Errorf("plain tokens: %v, %v", got, err)
	}
	for _, bad := range [][]uint64{{4, 1, 2, 3}, {1, 2, 3, 0}, {1, 2}, {0, 0, 0, 0, 0}, {endMark + 4, 0, 0, 0}, {endMark + 1, 1, 1, 0}, {2 * endMark, 0, 0, 0}} {
		spec, data := ChainTokens(bad)
		spec.Name = slotName
		if _, _, err := ReplyFromChain(spec, data); !errors.Is(err, ErrProtocol) {
			t.Errorf("slot %v: %v", bad, err)
		}
	}
}

// The relay sees the padded size of a message, whatever its slot holds and
// however far the reply is.
func TestReplySlotsSealToOneSize(t *testing.T) {
	sizes := map[uint64]bool{}
	for _, tokens := range [][]uint64{nil, {1}, {1 << 20, 1 << 20, 1 << 20}} {
		for _, step := range []uint64{0, 24, 256, 1 << 16} {
			spec, data := chainSlot(tokens, step == 24)
			raw, err := sharedproto.Encode(&sharedproto.Message{
				Type: sharedproto.TypeStageOutput, Lease: "lease-" + strings.Repeat("a", 32), Step: step,
				Tensor: spec, Data: data, SHA256: sharedproto.HashBytes(data),
			})
			if err != nil {
				t.Fatal(err)
			}
			padded, err := sharedflow.PadWireBytes(uint64(4 + len(raw)))
			if err != nil {
				t.Fatal(err)
			}
			sizes[padded] = true
		}
	}
	if len(sizes) != 1 {
		t.Errorf("sizes %v", sizes)
	}
}

func TestSteadyReplyHidesUnevenTokens(t *testing.T) {
	// 100 ms keeps ordinary Windows timer/scheduler jitter well inside half a
	// beat while still checking that slots follow the fixed cadence.
	const beat = 100 * time.Millisecond
	var (
		at    []time.Time
		sizes []int
		got   []uint64
		ends  []bool
	)
	send := func(s []uint64, end bool) error {
		ends = append(ends, end)
		at, sizes, got = append(at, time.Now()), append(sizes, len(s)), append(got, s...)
		return nil
	}
	err := steadyReply(context.Background(), beat, func(_ context.Context, emit func([]uint64) error) error {
		time.Sleep(3 * beat) // the prompt
		_ = emit([]uint64{1})
		_ = emit([]uint64{2, 3})
		_ = emit([]uint64{4, 5, 6})
		time.Sleep(4*beat + beat/2)
		_ = emit([]uint64{7})
		time.Sleep(beat)
		return nil
	}, send, func(slots int) (int, <-chan error) {
		if slots != 7 {
			t.Errorf("%d slots needed", slots)
		}
		done := make(chan error, 1)
		time.AfterFunc(beat, func() { done <- nil })
		return 9, done
	}, nil)
	if err != nil || !slices.Equal(got, []uint64{1, 2, 3, 4, 5, 6, 7}) {
		t.Fatalf("%v %v", got, err)
	}
	if !slices.Equal(sizes, []int{1, 3, 2, 0, 0, 1, 0, 0, 0}) {
		t.Errorf("slots held %v", sizes)
	}
	if !slices.Equal(ends, []bool{false, false, false, false, false, false, true, true, true}) {
		t.Errorf("ended %v", ends)
	}
	for i := range at {
		if off := at[i].Sub(at[0]) - time.Duration(i)*beat; off < -beat/2 || off > beat/2 {
			t.Errorf("slot %d is %v off the beat", i, off)
		}
	}
}

func TestSteadyReplyEnds(t *testing.T) {
	boom := errors.New("boom")
	one := func(ctx context.Context, emit func([]uint64) error) error {
		if err := emit([]uint64{1}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	if err := steadyReply(context.Background(), time.Millisecond, one, func([]uint64, bool) error { return boom }, nil, nil); !errors.Is(err, boom) {
		t.Errorf("send failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := steadyReply(ctx, time.Millisecond, one, func([]uint64, bool) error { return nil }, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled: %v", err)
	}
	if err := steadyReply(context.Background(), time.Millisecond, func(context.Context, func([]uint64) error) error { return boom }, nil, nil, nil); !errors.Is(err, boom) {
		t.Errorf("run failed: %v", err)
	}
}

func TestSteadyReplyCutShort(t *testing.T) {
	cut, slots := make(chan struct{}), 0
	var fillStopped error
	err := steadyReply(context.Background(), time.Millisecond, func(context.Context, func([]uint64) error) error { return nil },
		func(tokens []uint64, ended bool) error {
			if slots++; slots == 1 && (!ended || len(tokens) > 0) {
				t.Errorf("an empty reply starts with %v, %v", tokens, ended)
			}
			if slots == 5 {
				close(cut)
			}
			return nil
		}, func(int) (int, <-chan error) {
			done := make(chan error, 1)
			go func() { <-cut; done <- fillStopped }()
			return 1 << 20, done
		}, cut)
	if err != nil || slots < 5 || slots > 100 {
		t.Errorf("%d slots, %v", slots, err)
	}
}

func TestFillTotal(t *testing.T) {
	for _, c := range []struct {
		n       int
		longest uint64
		want    int
	}{{1, 1024, 32}, {32, 1024, 32}, {33, 1024, 64}, {600, 1024, 1024}, {600, 700, 700}, {3, 8, 8}, {9, 8, 9}} {
		if got := fillTotal(c.n, c.longest); got != c.want {
			t.Errorf("%d of %d: %d", c.n, c.longest, got)
		}
	}
}
