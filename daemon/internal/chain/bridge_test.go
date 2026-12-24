package chain

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// worker stands for a stage's listener: it greets each connection, as Skippy
// does, and reports everything it read once the connection closes.
func worker(t *testing.T, ln net.Listener) <-chan string {
	t.Helper()
	got := make(chan string, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = c.Write([]byte("rdy!"))
				b, _ := io.ReadAll(c)
				got <- string(b)
			}()
		}
	}()
	return got
}

func listen(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

type bridge struct {
	addr            string // where the sending worker connects
	sent, received  Digest
	sendErr, rcvErr chan error
	cancel          context.CancelFunc
}

func startBridge(t *testing.T, session, target string, ready time.Duration) *bridge {
	t.Helper()
	cfg := testRelay(t)
	ak, bk := key(t), key(t)
	a, b := openBoth(t, cfg, session, ak, bk, bk.PublicKey(), ak.PublicKey())
	if a.err != nil || b.err != nil {
		t.Fatalf("open: %v / %v", a.err, b.err)
	}
	ln := listen(t, "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	br := &bridge{addr: ln.Addr().String(), sendErr: make(chan error, 1), rcvErr: make(chan error, 1), cancel: cancel}
	go func() { br.sendErr <- ServeSend(ctx, ln, a.ep, a.sess, &br.sent, 0) }()
	go func() { br.rcvErr <- ServeReceive(ctx, target, ready, b.ep, b.sess, &br.received) }()
	return br
}

// connect dials the bridge and waits for the far worker's greeting.
func (b *bridge) connect(t *testing.T) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", b.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	hello := make([]byte, 4)
	if _, err := io.ReadFull(c, hello); err != nil || string(hello) != "rdy!" {
		t.Fatalf("greeting %q, %v", hello, err)
	}
	return c
}

func next(t *testing.T, got <-chan string) string {
	t.Helper()
	select {
	case s := <-got:
		return s
	case <-time.After(10 * time.Second):
		t.Fatal("the worker saw no complete connection")
		return ""
	}
}

func TestBridgeCarriesSuccessiveConnections(t *testing.T) {
	ln := listen(t, "127.0.0.1:0")
	got := worker(t, ln)
	br := startBridge(t, "chain-succ-1", ln.Addr().String(), 10*time.Second)
	for _, want := range []string{"first request", "second request"} {
		c := br.connect(t)
		if _, err := c.Write([]byte(want)); err != nil {
			t.Fatal(err)
		}
		c.Close()
		if s := next(t, got); s != want {
			t.Fatalf("worker read %q, want %q", s, want)
		}
	}
	sent, n := br.sent.Sum()
	rcvd, m := br.received.Sum()
	if sent != rcvd || n != m || n != uint64(len("first requestsecond request")) {
		t.Errorf("digests: sent %s (%d), received %s (%d)", sent, n, rcvd, m)
	}
}

func TestBridgeKeepsOverlappingConnectionsApart(t *testing.T) {
	ln := listen(t, "127.0.0.1:0")
	got := worker(t, ln)
	br := startBridge(t, "chain-over-1", ln.Addr().String(), 10*time.Second)
	a, b := br.connect(t), br.connect(t)
	_, _ = a.Write([]byte("aaa"))
	_, _ = b.Write([]byte("bbb"))
	_, _ = a.Write([]byte("AAA"))
	a.Close()
	if s := next(t, got); s != "aaaAAA" {
		t.Fatalf("first closed connection carried %q", s)
	}
	b.Close()
	if s := next(t, got); s != "bbb" {
		t.Fatalf("second connection carried %q", s)
	}
}

func TestBridgeWaitsForTheWorkerToListen(t *testing.T) {
	probe := listen(t, "127.0.0.1:0")
	addr := probe.Addr().String()
	probe.Close()
	br := startBridge(t, "chain-late-1", addr, 10*time.Second)
	go func() {
		time.Sleep(300 * time.Millisecond)
		if ln, err := net.Listen("tcp", addr); err == nil {
			t.Cleanup(func() { ln.Close() })
			worker(t, ln)
		}
	}()
	br.connect(t)
}

func TestBridgeGivesUpOnAWorkerThatNeverListens(t *testing.T) {
	probe := listen(t, "127.0.0.1:0")
	addr := probe.Addr().String()
	probe.Close()
	br := startBridge(t, "chain-never-1", addr, 300*time.Millisecond)
	c, err := net.Dial("tcp", br.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case err := <-br.rcvErr:
		if err == nil {
			t.Fatal("no error for a worker that never listened")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ServeReceive did not give up")
	}
}

func TestBridgeCancelClosesWorkerConnections(t *testing.T) {
	ln := listen(t, "127.0.0.1:0")
	got := worker(t, ln)
	br := startBridge(t, "chain-stop-1", ln.Addr().String(), 10*time.Second)
	c := br.connect(t)
	br.cancel()
	next(t, got) // the receiving worker's connection ended
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the sending worker's connection is still open")
	}
	for _, ch := range []chan error{br.sendErr, br.rcvErr} {
		select {
		case err := <-ch:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("bridge did not stop")
		}
	}
}

func TestBridgeRefusesNonLoopbackAddresses(t *testing.T) {
	ctx := context.Background()
	if err := ServeReceive(ctx, "192.0.2.1:9700", time.Second, nil, nil, &Digest{}); !errors.Is(err, ErrNotLoopback) {
		t.Errorf("receive: %v", err)
	}
	ln := listen(t, "0.0.0.0:0")
	if err := ServeSend(ctx, ln, nil, nil, &Digest{}, 0); !errors.Is(err, ErrNotLoopback) {
		t.Errorf("send: %v", err)
	}
}
