// Package stagelink carries one stage worker's TCP byte stream over an
// encrypted relay session, so that each token does not pay a relay round trip
// per frame: several frames are posted and several long-polls stay open at
// once, and the receiver restores order from the frame sequence numbers.
package stagelink

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
)

// Defaults used for zero Options fields.
const (
	DefaultDepth = 4
	// DefaultRecvDepth keeps two long-polls open, enough for a frame in flight
	// while halving idle relay requests per link.
	DefaultRecvDepth = 2
	DefaultCoalesce  = time.Millisecond
)

// farewellWait bounds how long an ended link still posts frames, so that the peer
// learns of the end.
const farewellWait = 2 * time.Second

// maxPending bounds the frames held while waiting for an earlier one.
const maxPending = 256

// ErrFrameWindow reports a replayed frame, or one too far ahead of the next
// expected sequence number.
var ErrFrameWindow = errors.New("stagelink: frame outside the receive window")

// Courier moves opaque frames to and from the peer. *sharednet.Endpoint is one.
// Both calls must return soon after their context ends: Pump waits for them.
type Courier interface {
	Send(ctx context.Context, frame []byte) error
	Recv(ctx context.Context) ([]byte, error)
}

// Stats counts traffic. One Stats may be shared by several links.
type Stats struct {
	FramesOut, FramesIn atomic.Int64
	BytesOut, BytesIn   atomic.Int64
	WireOut             atomic.Int64 // sealed and padded bytes posted
}

// Options tunes a link. The zero value is usable.
type Options struct {
	// Coalesce is how long the sender keeps reading after the first bytes of
	// a write, so that one stage message becomes one frame. Zero means
	// DefaultCoalesce; negative sends each read as it arrives.
	Coalesce time.Duration
	// SendDepth frames may be posted at once; RecvDepth long-polls stay open.
	SendDepth, RecvDepth int
	// MaxFrame caps the payload of one frame.
	MaxFrame int
	// MinFrame is the least payload a frame is padded as, so that messages
	// of different sizes below it look the same to the relay.
	MinFrame int
	// Stats, when set, receives traffic counts.
	Stats *Stats
}

func (o Options) withDefaults() Options {
	if o.Coalesce == 0 {
		o.Coalesce = DefaultCoalesce
	}
	if o.SendDepth <= 0 {
		o.SendDepth = DefaultDepth
	}
	if o.RecvDepth <= 0 {
		o.RecvDepth = DefaultRecvDepth
	}
	if o.MaxFrame <= 0 || o.MaxFrame > relaywire.MaxDataPayload {
		o.MaxFrame = relaywire.MaxDataPayload
	}
	if o.Stats == nil {
		o.Stats = &Stats{}
	}
	return o
}

// Pump copies bytes both ways between c and the peer until either side closes,
// then closes c and sess. It returns nil when a side closed, ctx.Err() when
// ctx ended first, and otherwise the error that broke the link. When ctx ended,
// the peer is told that this side closed.
func Pump(ctx context.Context, c net.Conn, courier Courier, sess *relaywire.Session, o Options) error {
	o = o.withDefaults()
	linkCtx, cancel := context.WithCancel(ctx)
	// Frames being posted when ctx ends still leave: the peer reads in order.
	postCtx, stopPosts := context.WithCancel(context.WithoutCancel(ctx))
	defer stopPosts()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(farewellWait, stopPosts) })()
	var (
		once   sync.Once
		result error
	)
	// done ends the link; the first caller decides the result.
	done := func(err error) {
		once.Do(func() {
			if ctx.Err() != nil {
				err = ctx.Err()
			} else {
				stopPosts() // the peer closed, was told, or cannot be reached
			}
			result = err
			cancel()
			c.Close()
		})
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		send(linkCtx, postCtx, c, courier, sess, o, done)
	}()
	receive(linkCtx, c, courier, sess, o, done)
	done(nil)
	<-sent
	sess.Close()
	return result
}

// send queues what c produces; whenever one of SendDepth senders is free it
// seals everything queued (up to MaxFrame) into one frame and posts it. Bytes
// that arrive while every sender is busy therefore leave together. Sealing
// happens under the queue lock, so sequence numbers follow byte order.
// Once ctx ends it posts only the frame that signals close, if postCtx allows.
func send(ctx, postCtx context.Context, c net.Conn, courier Courier, sess *relaywire.Session, o Options, done func(error)) {
	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		queued  []byte
		eof     bool
		sentEOF bool
	)
	maxQueue := 4 * o.MaxFrame
	stopWake := context.AfterFunc(ctx, func() {
		mu.Lock()
		eof = true
		cond.Broadcast()
		mu.Unlock()
	})
	defer stopWake()
	go func() {
		buf := make([]byte, o.MaxFrame)
		for {
			n, err := c.Read(buf)
			if err == nil && o.Coalesce > 0 {
				n, err = readMore(c, buf, n, o.Coalesce)
			}
			mu.Lock()
			for len(queued) >= maxQueue && !eof {
				cond.Wait()
			}
			queued = append(queued, buf[:n]...)
			o.Stats.BytesOut.Add(int64(n))
			if err != nil {
				eof = true
			}
			cond.Broadcast()
			stop := eof
			mu.Unlock()
			if stop {
				return
			}
		}
	}()
	var senders sync.WaitGroup
	for i := 0; i < o.SendDepth; i++ {
		senders.Add(1)
		go func() {
			defer senders.Done()
			for {
				mu.Lock()
				for len(queued) == 0 && !eof {
					cond.Wait()
				}
				if ctx.Err() != nil {
					queued = nil
				}
				if len(queued) == 0 && sentEOF || postCtx.Err() != nil {
					mu.Unlock()
					return
				}
				var payload []byte
				if len(queued) > 0 {
					n := min(len(queued), o.MaxFrame)
					payload = append([]byte(nil), queued[:n]...)
					queued = queued[n:]
				} else {
					sentEOF = true // an empty data frame signals close
				}
				frame, err := sess.SealPadded(relaywire.FrameData, payload, o.MinFrame)
				cond.Broadcast()
				mu.Unlock()
				if err != nil {
					done(fmt.Errorf("stagelink: seal: %w", err))
					return
				}
				if err := courier.Send(postCtx, frame); err != nil {
					done(fmt.Errorf("stagelink: send: %w", err))
					return
				}
				o.Stats.FramesOut.Add(1)
				o.Stats.WireOut.Add(int64(len(frame)))
			}
		}()
	}
	senders.Wait()
	done(nil)
}

// receive runs RecvDepth long-polls into one reordering loop that writes to c.
func receive(ctx context.Context, c io.Writer, courier Courier, sess *relaywire.Session, o Options, done func(error)) {
	raws := make(chan []byte, 4*o.RecvDepth)
	for i := 0; i < o.RecvDepth; i++ {
		go func() {
			for {
				raw, err := courier.Recv(ctx)
				if err != nil {
					done(fmt.Errorf("stagelink: receive: %w", err))
					return
				}
				select {
				case raws <- raw:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	pending := map[uint64][]byte{}
	var next uint64
	for {
		var raw []byte
		select {
		case raw = <-raws:
		case <-ctx.Done():
			return
		}
		seq, ok := relaywire.FrameSeq(raw)
		if !ok {
			done(relaywire.ErrMalformedFrame)
			return
		}
		if seq < next || seq-next >= maxPending {
			done(fmt.Errorf("%w: frame %d, expected %d", ErrFrameWindow, seq, next))
			return
		}
		pending[seq] = raw
		for f, ok := pending[next]; ok; f, ok = pending[next] {
			delete(pending, next)
			next++
			_, data, err := sess.Open(f)
			if err != nil {
				done(fmt.Errorf("stagelink: open frame: %w", err))
				return
			}
			if len(data) == 0 {
				done(nil) // the peer closed
				return
			}
			o.Stats.FramesIn.Add(1)
			o.Stats.BytesIn.Add(int64(len(data)))
			if _, err := c.Write(data); err != nil {
				done(nil) // the local side closed
				return
			}
		}
	}
}

// readMore keeps reading into buf[n:] until c is quiet for window or buf is
// full. A timeout is not an error.
func readMore(c net.Conn, buf []byte, n int, window time.Duration) (int, error) {
	defer func() { _ = c.SetReadDeadline(time.Time{}) }()
	for n < len(buf) {
		_ = c.SetReadDeadline(time.Now().Add(window))
		m, err := c.Read(buf[n:])
		n += m
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return n, nil
			}
			return n, err
		}
	}
	return n, nil
}
