package skippy

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// laneMessage is a stage message of a session with so many tokens.
func laneMessage(kind uint32, session uint64, tokens int) []byte {
	b := make([]byte, stageHeader+4*tokens)
	binary.LittleEndian.PutUint32(b, kind)
	binary.LittleEndian.PutUint32(b[12:], uint32(tokens))
	binary.LittleEndian.PutUint32(b[20:], stageVersion)
	binary.LittleEndian.PutUint64(b[sessionAt:], session)
	return b
}

type laneTest struct {
	*lanes
	t  *testing.T
	ln net.Listener
}

func newLaneTest(t *testing.T, first bool) laneTest {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := laneTest{lanes: newLanes(ln.Addr(), first), t: t, ln: ln}
	t.Cleanup(func() { ln.Close(); l.close() })
	return l
}

// dial connects as the stage does and sends b.
func (l laneTest) dial(b []byte) net.Conn {
	l.t.Helper()
	stage, err := net.Dial("tcp", l.ln.Addr().String())
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { stage.Close() })
	stage.SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := l.ln.Accept()
	if err != nil {
		l.t.Fatal(err)
	}
	go l.serve(conn)
	greeting := make([]byte, 4)
	if _, err := io.ReadFull(stage, greeting); err != nil || binary.LittleEndian.Uint32(greeting) != stageReady {
		l.t.Fatalf("greeting %x: %v", greeting, err)
	}
	if _, err := stage.Write(b); err != nil {
		l.t.Fatal(err)
	}
	return stage
}

func (l laneTest) sink(sessions ...uint64) *bridgeSink {
	l.t.Helper()
	s := l.open()
	for _, id := range sessions {
		if err := l.claim(s, id); err != nil {
			l.t.Fatal(err)
		}
	}
	return s
}

func accept(t *testing.T, s *bridgeSink) net.Conn {
	t.Helper()
	select {
	case c := <-s.ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no connection for the chain")
		return nil
	}
}

func TestLanesGiveEachChainItsConnections(t *testing.T) {
	l := newLaneTest(t, true)
	a, b := l.sink(1), l.sink(2)
	for _, marker := range []string{"", laneMarker} {
		for _, c := range []struct {
			sink    *bridgeSink
			session uint64
		}{{b, 2}, {a, 1}} {
			sent := append([]byte(marker), laneMessage(1, c.session, 3)...)
			l.dial(sent)
			got := make([]byte, len(sent))
			if _, err := io.ReadFull(accept(t, c.sink), got); err != nil || !bytes.Equal(got, sent) {
				t.Fatalf("session %d, marker %q: got %x, %v", c.session, marker, got, err)
			}
		}
	}
	if len(a.ch)+len(b.ch) != 0 {
		t.Fatal("a chain got another connection")
	}
}

func TestLanesCloseConnectionsOfUnknownSessions(t *testing.T) {
	l := newLaneTest(t, false)
	s := l.sink(1)
	if _, err := l.dial(laneMessage(1, 9, 0)).Read(make([]byte, 1)); err == nil {
		t.Fatal("a connection for no chain stayed open")
	}
	s.Close()
	if _, err := l.dial(laneMessage(1, 1, 0)).Read(make([]byte, 1)); err == nil {
		t.Fatal("a connection for a chain that ended stayed open")
	}
}

// However the bytes are split, nothing of the second message may get through.
func TestLaneIsCutWhenAnotherChatTurnsUp(t *testing.T) {
	mine, other := laneMessage(1, 1, 5), laneMessage(1, 2, 5)
	for _, size := range []int{1, 7, stageHeader, 4096} {
		l := newLaneTest(t, false)
		a := l.sink(1)
		l.sink(2)
		l.dial(append(bytes.Clone(mine), other...))
		conn := accept(t, a)
		var got []byte
		var err error
		for b := make([]byte, size); err == nil; {
			var n int
			n, err = conn.Read(b)
			got = append(got, b[:n]...)
		}
		// Only the part of a header before its session can precede the refusal.
		if !errors.Is(err, errSession) || len(got) >= len(mine)+stageHeader {
			t.Errorf("reads of %d: %d bytes, then %v", size, len(got), err)
		}
	}
}

func TestLaneLeavesOutTheGreetingAndEndsWithTheChat(t *testing.T) {
	for _, first := range []bool{true, false} {
		l := newLaneTest(t, first)
		s := l.sink(1)
		stage := l.dial(laneMessage(kindStop, 1, 0))
		conn := accept(t, s)
		if _, err := io.ReadFull(conn, make([]byte, stageHeader)); err != nil {
			t.Fatal(err)
		}
		ack := make([]byte, replyFixed)
		binary.LittleEndian.PutUint32(ack, replyAck)
		for _, part := range [][]byte{{1, 2}, append([]byte{3, 4}, ack...)} {
			if n, err := conn.Write(part); n != len(part) || err != nil {
				t.Fatalf("wrote %d of %d: %v", n, len(part), err)
			}
		}
		got := make([]byte, replyFixed)
		if _, err := io.ReadFull(stage, got); err != nil || !bytes.Equal(got, ack) {
			t.Fatalf("the stage got %x, %v", got, err)
		}
		stage.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		_, err := stage.Read(got)
		if ended := errors.Is(err, io.EOF); ended != first {
			t.Errorf("first stage %v: after the chat: %v", first, err)
		}
	}
}

func TestReceivedSessionsBelongToTheirChain(t *testing.T) {
	for _, first := range []bool{true, false} {
		l := newLanes(nil, first)
		a, b := l.open(), l.open()
		if err := l.claim(a, 1); err != nil {
			t.Fatal(err)
		}
		write := func(s *bridgeSink, session uint64) error {
			near, far := net.Pipe()
			defer near.Close()
			go io.Copy(io.Discard, far)
			_, err := (&receiveConn{Conn: near, s: s}).Write(laneMessage(1, session, 2))
			return err
		}
		if err := write(b, 1); err == nil {
			t.Error("a chain got into another's session")
		}
		if err := write(a, 1); err != nil {
			t.Error(err)
		}
		// Only a later stage learns of new sessions this way.
		if err := write(b, 2); (err != nil) != first {
			t.Errorf("first stage %v: new session: %v", first, err)
		}
	}
}

func TestLanesRefuseStateMessages(t *testing.T) {
	for _, kind := range []uint32{kindStateImport, kindStateExport, kindReadout, kindReceipts} {
		w := walker{}
		if err := w.feed(laneMessage(kind, 1, 0), func(uint64) error { return nil }, nil); err == nil {
			t.Errorf("kind %d passed", kind)
		}
	}
}
