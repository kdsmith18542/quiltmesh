// Package chaintest provides a stand-in Skippy stage for chain tests.
package chaintest

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chain"
)

// Worker passes 8-byte token records along a chain: a later stage forwards
// what it receives, and stage 0 sends the prompt and reads it back from the
// return link.
type Worker struct {
	// Stall keeps stage 0 from finishing its reply.
	Stall bool
	// Crash stops the worker when the first record reaches it.
	Crash bool
	// Drop closes the connection a record arrives on, and Freeze keeps the
	// record. Neither stops the worker.
	Drop, Freeze atomic.Bool
	// Pacer, when set, spaces what stage 0 sends. Like Skippy, stage 0 then
	// ends a reply with a message that the next stage has to answer.
	Pacer *chain.Pacer

	first      bool
	send, recv net.Listener
	back       chan []byte
	exited     chan struct{}
	exitOnce   sync.Once
	closed     atomic.Bool
	ran        atomic.Bool
	conns      sync.Map
	mu         sync.Mutex
	out        net.Conn
}

// farewell ends a reply, and is also the answer to that.
var farewell = bytes.Repeat([]byte{0xff}, 8)

// New returns a listening worker that is closed with the test.
func New(t testing.TB, first bool) *Worker {
	t.Helper()
	listen := func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	w := &Worker{first: first, send: listen(), recv: listen(), back: make(chan []byte, 16), exited: make(chan struct{})}
	go func() {
		for {
			conn, err := w.recv.Accept()
			if err != nil {
				return
			}
			w.conns.Store(conn, true)
			go w.take(conn)
		}
	}()
	t.Cleanup(w.Close)
	return w
}

func (w *Worker) take(conn net.Conn) {
	buf := make([]byte, 8)
	for {
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		if w.Crash {
			w.exit()
			return
		}
		if w.Drop.Load() {
			w.mu.Lock()
			if w.out != nil {
				w.out.Close()
			}
			w.mu.Unlock()
			conn.Close()
			return
		}
		if w.Freeze.Load() {
			continue
		}
		if w.first {
			w.back <- slices.Clone(buf)
			continue
		}
		if bytes.Equal(buf, farewell) {
			conn.Write(farewell)
			continue
		}
		out, err := w.forward()
		if err != nil {
			return
		}
		out.Write(buf)
	}
}

func (w *Worker) forward() (net.Conn, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.out == nil {
		conn, err := net.Dial("tcp", w.send.Addr().String())
		if err != nil {
			return nil, err
		}
		w.conns.Store(conn, true)
		w.out = conn
	}
	return w.out, nil
}

func (w *Worker) SendListener(string) net.Listener { return w.send }

// SendFloor asks for no padding.
func (w *Worker) SendFloor() int { return 0 }
func (w *Worker) SendWhole(b []byte) bool {
	return w.Pacer != nil && len(b) == 8 && !bytes.Equal(b, farewell)
}

// Farewell answers the message that ends a reply.
func (w *Worker) Farewell(b []byte) []byte {
	if !bytes.Equal(b, farewell) {
		return nil
	}
	return farewell
}

func (w *Worker) Pace() *chain.Pacer          { return w.Pacer }
func (w *Worker) ReceiveAddr(string) string   { return w.recv.Addr().String() }
func (w *Worker) Ready(context.Context) error { return nil }

// Exited is closed once the worker has stopped.
func (w *Worker) Exited() <-chan struct{} { return w.exited }

// Rehearse sends count made-up tokens around the chain.
func (w *Worker) Rehearse(ctx context.Context, round, count int) error {
	tokens := make([]uint64, count)
	for i := range tokens {
		tokens[i] = uint64(round*count + i)
	}
	return w.echo(ctx, tokens, func([]uint64) error { return nil })
}

// Run echoes the prompt around the chain, one token at a time. Like Skippy, it
// fails when the next stage closes the connection.
func (w *Worker) Run(ctx context.Context, tokens []uint64, emit func([]uint64) error) error {
	w.ran.Store(true)
	if err := w.echo(ctx, tokens, emit); err != nil {
		return err
	}
	if w.Stall {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (w *Worker) echo(ctx context.Context, tokens []uint64, emit func([]uint64) error) error {
	out, err := w.forward()
	if err != nil {
		return err
	}
	lost := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(out, make([]byte, len(farewell)))
		lost <- err
	}()
	for _, tok := range tokens {
		if _, err := out.Write(binary.LittleEndian.AppendUint64(nil, tok)); err != nil {
			return err
		}
		select {
		case back := <-w.back:
			if err := emit([]uint64{binary.LittleEndian.Uint64(back)}); err != nil {
				return err
			}
		case err := <-lost:
			return fmt.Errorf("the next stage closed: %w", err)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if w.Pacer == nil {
		return nil
	}
	if _, err := out.Write(farewell); err != nil {
		return err
	}
	return <-lost
}

func (w *Worker) Close() {
	w.closed.Store(true)
	w.exit()
}

func (w *Worker) exit() {
	w.exitOnce.Do(func() { close(w.exited) })
	w.send.Close()
	w.recv.Close()
	w.conns.Range(func(k, _ any) bool { k.(net.Conn).Close(); return true })
}

// Closed reports whether the donor closed the worker.
func (w *Worker) Closed() bool { return w.closed.Load() }

// Ran reports whether the worker was given a prompt.
func (w *Worker) Ran() bool { return w.ran.Load() }
