package stagelink

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
)

// pipe is an in-memory courier direction. With swap set it delivers frames in
// swapped pairs, as parallel posts through a relay can.
type pipe struct {
	ch     chan []byte
	swap   bool
	mu     sync.Mutex
	held   []byte
	mangle func([]byte) []byte
}

func (p *pipe) send(f []byte) {
	f = append([]byte(nil), f...)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mangle != nil {
		f = p.mangle(f)
	}
	if !p.swap {
		p.ch <- f
		return
	}
	if p.held == nil {
		p.held = f
		// A lone frame is released shortly, so nothing is held forever.
		time.AfterFunc(5*time.Millisecond, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.held != nil {
				p.ch <- p.held
				p.held = nil
			}
		})
		return
	}
	p.ch <- f
	p.ch <- p.held
	p.held = nil
}

type end struct {
	out, in *pipe
	sendErr error
}

func (e end) Send(_ context.Context, f []byte) error {
	if e.sendErr != nil {
		return e.sendErr
	}
	e.out.send(f)
	return nil
}

func (e end) Recv(ctx context.Context) ([]byte, error) {
	select {
	case f := <-e.in.ch:
		return f, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func sessions(t *testing.T) (*relaywire.Session, *relaywire.Session) {
	t.Helper()
	const id, ticket = "stagelink-test-1", "stagelink-ticket"
	ak, err := relaywire.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	bk, err := relaywire.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	ai, err := relaywire.NewIntroduce(id, ticket, ak, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	bi, err := relaywire.NewIntroduce(id, ticket, bk, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	path := relaywire.Path{RelayURL: "https://relay.example", RelayTicket: ticket}
	a, err := relaywire.Establish(relaywire.EstablishConfig{Role: relaywire.RoleRequester, OwnKey: ak, OwnIntroduce: ai, PeerIntroduce: bi, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	b, err := relaywire.Establish(relaywire.EstablishConfig{Role: relaywire.RoleDonor, OwnKey: bk, OwnIntroduce: bi, PeerIntroduce: ai, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

type side struct {
	app  net.Conn // the worker's end of the local connection
	link net.Conn // the end the link pumps
	done chan error
}

func start(t *testing.T, c Courier, s *relaywire.Session, o Options) side {
	t.Helper()
	app, link := net.Pipe()
	sd := side{app: app, link: link, done: make(chan error, 1)}
	go func() { sd.done <- Pump(context.Background(), link, c, s, o) }()
	t.Cleanup(func() { app.Close() })
	return sd
}

func wait(t *testing.T, sd side) error {
	t.Helper()
	select {
	case err := <-sd.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Pump did not return")
		return nil
	}
}

func TestPumpCarriesBothDirectionsAndClose(t *testing.T) {
	as, bs := sessions(t)
	ab := &pipe{ch: make(chan []byte, 1024), swap: true}
	ba := &pipe{ch: make(chan []byte, 1024), swap: true}
	var stats Stats
	o := Options{MaxFrame: 1000, Coalesce: time.Millisecond, Stats: &stats}
	a := start(t, end{out: ab, in: ba}, as, o)
	b := start(t, end{out: ba, in: ab}, bs, Options{MaxFrame: 1000})

	there, back := make([]byte, 100_000), make([]byte, 60_000)
	if _, err := rand.Read(there); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(back); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	check := func(from, to net.Conn, data []byte) {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := from.Write(data); err != nil {
				t.Errorf("write: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			got := make([]byte, len(data))
			_ = to.SetReadDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.ReadFull(to, got); err != nil {
				t.Errorf("read: %v", err)
				return
			}
			if !bytes.Equal(got, data) {
				t.Error("bytes differ after the link")
			}
		}()
	}
	check(a.app, b.app, there)
	check(b.app, a.app, back)
	wg.Wait()

	a.app.Close()
	_ = b.app.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := b.app.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("peer read after close = %v, want EOF", err)
	}
	if err := wait(t, a); err != nil {
		t.Errorf("closing side: %v", err)
	}
	if err := wait(t, b); err != nil {
		t.Errorf("peer side: %v", err)
	}
	if stats.BytesOut.Load() != int64(len(there)) || stats.BytesIn.Load() != int64(len(back)) {
		t.Errorf("stats bytes out=%d in=%d", stats.BytesOut.Load(), stats.BytesIn.Load())
	}
	if stats.FramesOut.Load() < 100 || stats.WireOut.Load() <= stats.BytesOut.Load() {
		t.Errorf("stats frames out=%d wire=%d", stats.FramesOut.Load(), stats.WireOut.Load())
	}
}

// The relay must see one size whatever a message below the floor holds.
func TestPumpPadsSmallMessagesToOneSize(t *testing.T) {
	a, b := sessions(t)
	var mu sync.Mutex
	var sizes []int
	ab := &pipe{ch: make(chan []byte, 64), mangle: func(f []byte) []byte {
		mu.Lock()
		defer mu.Unlock()
		sizes = append(sizes, len(f))
		return f
	}}
	ba := &pipe{ch: make(chan []byte, 64)}
	left := start(t, end{out: ab, in: ba}, a, Options{MinFrame: 40 << 10})
	right := start(t, end{out: ba, in: ab}, b, Options{})
	for _, n := range []int{80, 17 << 10, 40 << 10} {
		msg := bytes.Repeat([]byte{7}, n)
		go left.app.Write(msg)
		got := make([]byte, n)
		_ = right.app.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadFull(right.app, got); err != nil || !bytes.Equal(got, msg) {
			t.Fatalf("%d bytes did not arrive: %v", n, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sizes) != 3 || sizes[0] != sizes[1] || sizes[1] != sizes[2] {
		t.Fatalf("frames of %v bytes", sizes)
	}
}

func TestPumpRejectsTamperedFrame(t *testing.T) {
	as, bs := sessions(t)
	ab := &pipe{ch: make(chan []byte, 16), mangle: func(f []byte) []byte { f[len(f)-1] ^= 1; return f }}
	ba := &pipe{ch: make(chan []byte, 16)}
	a := start(t, end{out: ab, in: ba}, as, Options{})
	b := start(t, end{out: ba, in: ab}, bs, Options{})
	go func() { _, _ = a.app.Write([]byte("hello")) }()
	if err := wait(t, b); err == nil {
		t.Fatal("tampered frame accepted")
	}
	_ = b.app.SetReadDeadline(time.Now().Add(time.Second))
	if n, _ := b.app.Read(make([]byte, 8)); n != 0 {
		t.Fatal("tampered bytes reached the worker")
	}
}

func TestPumpReportsSendFailure(t *testing.T) {
	as, _ := sessions(t)
	boom := errors.New("relay refused")
	a := start(t, end{out: &pipe{ch: make(chan []byte, 1)}, in: &pipe{ch: make(chan []byte, 1)}, sendErr: boom}, as, Options{})
	go func() { _, _ = a.app.Write([]byte("hello")) }()
	if err := wait(t, a); !errors.Is(err, boom) {
		t.Fatalf("Pump = %v, want the send error", err)
	}
}

func TestPumpRejectsFrameFarAhead(t *testing.T) {
	as, bs := sessions(t)
	in := &pipe{ch: make(chan []byte, 2*maxPending)}
	// Seal more frames than the window holds and withhold the first.
	for i := 0; i <= maxPending+1; i++ {
		f, err := as.Seal(relaywire.FrameData, []byte("x"))
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			in.ch <- f
		}
	}
	b := start(t, end{out: &pipe{ch: make(chan []byte, 1)}, in: in}, bs, Options{})
	if err := wait(t, b); !errors.Is(err, ErrFrameWindow) {
		t.Fatalf("Pump = %v, want ErrFrameWindow", err)
	}
}

func TestPumpTellsThePeerWhenItsContextEnds(t *testing.T) {
	as, bs := sessions(t)
	ab, ba := &pipe{ch: make(chan []byte, 64)}, &pipe{ch: make(chan []byte, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app, link := net.Pipe()
	defer app.Close()
	done := make(chan error, 1)
	go func() { done <- Pump(ctx, link, end{out: ab, in: ba}, as, Options{}) }()
	b := start(t, end{out: ba, in: ab}, bs, Options{})
	cancel()
	if err := wait(t, side{done: done}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled side: %v", err)
	}
	if err := wait(t, b); err != nil {
		t.Errorf("peer side: %v", err)
	}
}

// stuck is a relay that takes no frame until the call's context ends.
type stuck struct{ end }

func (stuck) Send(ctx context.Context, _ []byte) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestPumpLeavesAStuckRelayAfterTheFarewell(t *testing.T) {
	as, _ := sessions(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app, link := net.Pipe()
	defer app.Close()
	done := make(chan error, 1)
	go func() { done <- Pump(ctx, link, stuck{end{in: &pipe{ch: make(chan []byte, 64)}}}, as, Options{}) }()
	if _, err := app.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	cancel()
	began := time.Now()
	if err := wait(t, side{done: done}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled side: %v", err)
	}
	if took := time.Since(began); took > farewellWait+2*time.Second {
		t.Errorf("ended after %v", took)
	}
}
