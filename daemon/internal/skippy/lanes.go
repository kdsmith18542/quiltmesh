package skippy

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
)

// A loaded stage can serve several chats at once. Skippy opens its connections
// to the next stage without saying for which chat, but every message names the
// session it belongs to. The bridge reads that, gives each connection to the
// chain whose session it is and closes one that turns to another chain's, so
// that nothing of one chat can reach the donors of another.

const (
	// sessionHeader is the HTTP header with which the daemon names the session
	// of a completion. Skippy only honours it when told to by sessionEnv.
	sessionHeader = "x-quiltmesh-session"
	sessionEnv    = "SKIPPY_AGENT_SESSION_HEADER=" + sessionHeader

	// maxLanes bounds the connections of a stage that wait for a first message.
	maxLanes = 64
	// maxSessions bounds the sessions of one chain: its reply, the rehearsals
	// and what an older first stage adds.
	maxSessions = 64
	// maxHead bounds what precedes a message's tokens.
	maxHead = 64 << 10
	// maxBody bounds the rest of a message, which Skippy limits too.
	maxBody = 1 << 30

	kindStateImport        = 7
	kindStateExport        = 13
	kindReturnOpen         = 20
	kindReadout            = 24
	kindReceipts           = 25
	sessionAt              = 72 // of the session's number in a message
	maxAfterStop           = 64 << 10
	stageReady      uint32 = 0x53524459 // what a stage says first
	// laneMarker comes before the first message on a connection that may stay idle.
	laneMarker = "SPLN"
)

var (
	errLane    = errors.New("skippy: unexpected stage message")
	errSession = errors.New("skippy: a stage message for another chat")
)

// wireSession is the number that Skippy gives the session named id.
func wireSession(id string) uint64 {
	h := sha256.New()
	for _, part := range []string{"openai-agent-session", id} {
		_ = binary.Write(h, binary.LittleEndian, uint64(len(part)))
		_, _ = io.WriteString(h, part)
	}
	return max(1, binary.LittleEndian.Uint64(h.Sum(nil)))
}

// messageSize returns the size of the message for the next stage that b starts
// with. ok is false while b holds too little of it to tell.
func messageSize(b []byte) (size uint64, ok bool, err error) {
	if len(b) < stageHeader {
		return 0, false, nil
	}
	field := func(i int) uint64 { return uint64(binary.LittleEndian.Uint32(b[4*i:])) }
	kind, tokens, positions, flags, activation := field(0), field(3), field(4), field(8), field(15)
	switch {
	case field(5) != stageVersion, kind == kindStateImport, kind == kindStateExport, kind == kindReadout, kind == kindReceipts:
		return 0, false, errLane
	case tokens > maxBody || positions > maxBody || activation > maxBody:
		return 0, false, errLane
	}
	at, ok := stageHeader, true
	if flags&flagSampling != 0 {
		at, ok = skipSampling(b, at)
	}
	if ok && flags&flagChatMetadata != 0 {
		at, ok = skipCounted(b, at, 1)
	}
	if !ok {
		return 0, false, nil
	}
	if flags&flagTrace != 0 {
		at += traceContext
	}
	if kind == kindStop {
		return uint64(at), true, nil
	}
	return uint64(at) + 4*(tokens+positions) + activation, true, nil
}

// walker follows a stream of stage messages.
type walker struct {
	head       []byte // of the current message, until its size is known
	seen, size uint64 // size is 0 until known
	kind       uint32
	session    uint64
	named      bool // kind and session are those of the current message
	raw        bool // what follows are no messages any more
	opened     bool // the connection's first word was seen
}

// feed takes what comes next and calls session for each message once it is
// known whose it is, and ended after its last byte was seen.
func (w *walker) feed(b []byte, session func(id uint64) error, ended func(kind uint32)) error {
	for len(b) > 0 && !w.raw {
		if !w.opened {
			n := min(len(b), len(laneMarker)-len(w.head))
			w.head, b = append(w.head, b[:n]...), b[n:]
			if len(w.head) < len(laneMarker) {
				return nil
			}
			w.opened = true
			if string(w.head) == laneMarker {
				w.head = w.head[:0]
			}
			continue
		}
		var n int
		if w.size == 0 {
			had := len(w.head)
			w.head = append(w.head, b[:min(len(b), maxHead-had)]...)
			if len(w.head) >= stageHeader && !w.named {
				w.kind, w.session, w.named = binary.LittleEndian.Uint32(w.head), binary.LittleEndian.Uint64(w.head[sessionAt:]), true
				if err := session(w.session); err != nil {
					return err
				}
			}
			size, ok, err := messageSize(w.head)
			switch {
			case err != nil:
				return err
			case !ok && len(w.head) >= maxHead:
				return errLane
			case !ok:
				w.seen = uint64(len(w.head))
				return nil
			}
			w.size = size
			n = int(min(size-uint64(had), uint64(len(b))))
			w.seen = uint64(had + n)
		} else {
			n = int(min(w.size-w.seen, uint64(len(b))))
			w.seen += uint64(n)
		}
		b = b[n:]
		if w.seen == w.size {
			if ended != nil {
				ended(w.kind)
			}
			*w = walker{head: w.head[:0], raw: w.kind == kindReturnOpen, opened: true}
		}
	}
	return nil
}

// lanes hands the connections a stage opens to the chains it serves.
type lanes struct {
	first bool // the stage is a chain's first
	addr  net.Addr

	mu     sync.Mutex
	owners map[uint64]*bridgeSink // by session
	idle   map[net.Conn]bool      // no message yet
	sinks  map[*bridgeSink]bool
	closed bool
}

func newLanes(addr net.Addr, first bool) *lanes {
	return &lanes{first: first, addr: addr, owners: map[uint64]*bridgeSink{}, idle: map[net.Conn]bool{}, sinks: map[*bridgeSink]bool{}}
}

// bridgeSink is the listener of one chain. It accepts the connections that carry
// the chain's sessions.
type bridgeSink struct {
	l        *lanes
	ch       chan net.Conn
	done     chan struct{}
	sessions int
}

func (s *bridgeSink) Accept() (net.Conn, error) {
	select {
	case c := <-s.ch:
		return c, nil
	case <-s.done:
		return nil, net.ErrClosed
	}
}

func (s *bridgeSink) Addr() net.Addr { return s.l.addr }

// Close forgets the chain's sessions.
func (s *bridgeSink) Close() error {
	s.l.mu.Lock()
	defer s.l.mu.Unlock()
	s.l.closeLocked(s)
	return nil
}

func (l *lanes) closeLocked(s *bridgeSink) {
	if !l.sinks[s] {
		return
	}
	delete(l.sinks, s)
	for id, owner := range l.owners {
		if owner == s {
			delete(l.owners, id)
		}
	}
	close(s.done)
	for {
		select {
		case c := <-s.ch:
			c.Close()
		default:
			return
		}
	}
}

// open returns the listener of a new chain.
func (l *lanes) open() *bridgeSink {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := &bridgeSink{l: l, ch: make(chan net.Conn, 8), done: make(chan struct{})}
	if l.closed {
		close(s.done)
	} else {
		l.sinks[s] = true
	}
	return s
}

// claim makes session the chain's. It fails if it is another's.
func (l *lanes) claim(s *bridgeSink, session uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch owner := l.owners[session]; {
	case owner == s:
		return nil
	case owner != nil || !l.sinks[s] || s.sessions >= maxSessions:
		return errSession
	}
	s.sessions++
	l.owners[session] = s
	return nil
}

func (l *lanes) owner(session uint64) *bridgeSink {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.owners[session]
}

func (l *lanes) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for s := range l.sinks {
		l.closeLocked(s)
	}
	for c := range l.idle {
		c.Close()
	}
}

// serve gives conn, which the stage opened, to the chain that its first message
// is for. The stage waits for the next one's greeting before it sends that.
func (l *lanes) serve(conn net.Conn) {
	l.mu.Lock()
	if l.closed || len(l.idle) >= maxLanes {
		l.mu.Unlock()
		conn.Close()
		return
	}
	l.idle[conn] = true
	l.mu.Unlock()
	head := make([]byte, stageHeader)
	_, err := conn.Write(binary.LittleEndian.AppendUint32(nil, stageReady))
	if err == nil {
		_, err = io.ReadFull(conn, head)
	}
	at := 0
	if err == nil && string(head[:len(laneMarker)]) == laneMarker {
		at = len(laneMarker)
		head = append(head, make([]byte, at)...)
		_, err = io.ReadFull(conn, head[stageHeader:])
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.idle, conn)
	if err != nil {
		conn.Close()
		return
	}
	s := l.owners[binary.LittleEndian.Uint64(head[at+sessionAt:])]
	if s == nil {
		conn.Close()
		return
	}
	select {
	case s.ch <- &sendConn{Conn: conn, s: s, head: head, greeting: 4, once: l.first}:
	default:
		conn.Close()
	}
}

// sendConn is a connection from the stage to the next one.
type sendConn struct {
	net.Conn
	s    *bridgeSink
	once bool // it carries one session

	head []byte // read already
	in   walker

	mu       sync.Mutex
	greeting int  // bytes of the next stage's greeting to leave out
	stopped  bool // the last message ended its session
	after    int  // bytes written since
	tail     []byte
}

func (c *sendConn) mine(session uint64) error {
	if c.s.l.owner(session) != c.s {
		return errSession
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped, c.after, c.tail = false, 0, nil
	return nil
}

func (c *sendConn) ended(kind uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = kind == kindStop
}

func (c *sendConn) Read(b []byte) (n int, err error) {
	if len(c.head) > 0 {
		n = copy(b, c.head)
		c.head = c.head[n:]
	} else {
		n, err = c.Conn.Read(b)
	}
	if bad := c.in.feed(b[:n], c.mine, c.ended); bad != nil {
		c.Conn.Close()
		return 0, bad
	}
	return n, err
}

// Write passes on what the next stage says. The first stage keeps connections
// for later requests, which may be another chat's, so its connection is closed
// after the answer to the message that ends a session.
func (c *sendConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	skip := min(c.greeting, len(b))
	c.greeting -= skip
	stopped := c.stopped
	c.mu.Unlock()
	if skip == len(b) {
		return len(b), nil
	}
	n, err := c.Conn.Write(b[skip:])
	if err == nil && c.once && stopped && c.answered(b[skip:]) {
		c.Conn.Close()
	}
	return skip + n, err
}

// answered notes b, written after the end of a session, and reports whether the
// answer to that was in it.
func (c *sendConn) answered(b []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.after += len(b)
	c.tail = append(c.tail, b[max(0, len(b)-replyFixed):]...)
	c.tail = bytes.Clone(c.tail[max(0, len(c.tail)-replyFixed):])
	return len(c.tail) == replyFixed && binary.LittleEndian.Uint32(c.tail) == replyAck || c.after > maxAfterStop
}

func (c *sendConn) CloseWrite() error { return closeWrite(c.Conn) }

// receiveConn is a connection over which the stage before this one sends. The
// sessions that come in are the chain's from then on. A first stage starts them
// all itself.
type receiveConn struct {
	net.Conn
	s  *bridgeSink
	in walker
}

func (c *receiveConn) Write(b []byte) (int, error) {
	err := c.in.feed(b, func(session uint64) error {
		if c.s.l.first && c.s.l.owner(session) != c.s {
			return errSession
		}
		return c.s.l.claim(c.s, session)
	}, nil)
	if err != nil {
		return 0, err
	}
	return c.Conn.Write(b)
}

func (c *receiveConn) CloseWrite() error { return closeWrite(c.Conn) }

func closeWrite(c net.Conn) error {
	if half, ok := c.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return c.Close()
}
