package chain

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagelink"
)

// ErrNotLoopback reports a worker address that other hosts could reach.
var ErrNotLoopback = errors.New("chain: worker addresses must be loopback")

var errRecord = errors.New("chain: malformed link record")

// A link carries any number of worker connections, one after another or at
// once, as records of [type][connection id][length][data].
const (
	recordOpen byte = iota + 1
	recordData
	recordClose // the sender of this record has no more data
	recordFill  // a pass without content, for no connection
	recordPad   // makes a frame as large as others; its data is dropped
)

const (
	recordHeader = 9
	recordMax    = 64 << 10

	// quiet is how long a worker must pause before what it wrote counts as
	// one message, when its end is not known otherwise.
	quiet = time.Millisecond
	// maxGather bounds how much is held for that, so that it and its record
	// headers fit one frame.
	maxGather = relaywire.MaxDataPayload - (relaywire.MaxDataPayload/recordMax+1)*recordHeader
)

// Digest is a running SHA-256 and byte count of what a link carried from the
// connecting worker to the listening one.
type Digest struct {
	mu sync.Mutex
	h  hash.Hash
	n  uint64
}

func (d *Digest) add(b []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.h == nil {
		d.h = sha256.New()
	}
	d.h.Write(b)
	d.n += uint64(len(b))
}

// Sum returns "sha256:<hex>" and the byte count so far.
func (d *Digest) Sum() (string, uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.h == nil {
		d.h = sha256.New()
	}
	return "sha256:" + hex.EncodeToString(d.h.Sum(nil)), d.n
}

// ServeSend accepts the local worker's connections on ln and carries each over
// the link, until ctx ends or the link breaks. It closes ln, and returns nil
// when the peer closed the link. Every frame it sends is padded as at least
// minFrame bytes. whole, which may be nil, reports whether what a worker wrote
// so far is certainly a complete message. fill, which may be nil, says when each
// message that whole recognises may leave, and hides when the reply ends.
func ServeSend(ctx context.Context, ln net.Listener, c stagelink.Courier, s *relaywire.Session, d *Digest, minFrame int, whole func([]byte) bool, fill *Filler) error {
	if !loopback(ln.Addr().String()) {
		return ErrNotLoopback
	}
	m := startMux(ctx, c, s, minFrame)
	defer m.stop()
	fill.bind(m.writeFill)
	defer context.AfterFunc(m.ctx, func() { ln.Close() })()
	go func() {
		for id := uint32(1); ; id++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mc := m.add(id, conn)
			if mc == nil || m.write(recordOpen, id, nil) != nil {
				conn.Close()
				return
			}
			go m.copyOut(mc, d, whole, fill)
		}
	}()
	return m.result(ctx, m.demux(func(kind byte, id uint32, data []byte) error {
		if kind == recordData {
			data = fill.drop(data)
		}
		return m.deliver(kind, id, data, nil)
	}))
}

// ServeReceive connects to the local worker at addr for each connection the
// peer opens. ready bounds how long each connect waits for the worker to
// listen, which covers its model load. fill is the one given to ServeSend. wrap,
// which may be nil, returns what to use in place of a connection to the worker.
func ServeReceive(ctx context.Context, addr string, ready time.Duration, c stagelink.Courier, s *relaywire.Session, d *Digest, fill *Filler, wrap func(net.Conn) net.Conn) error {
	if !loopback(addr) {
		return ErrNotLoopback
	}
	m := startMux(ctx, c, s, 0)
	defer m.stop()
	return m.result(ctx, m.demux(func(kind byte, id uint32, data []byte) error {
		switch kind {
		case recordOpen:
		case recordPad:
			return nil
		case recordFill:
			return fill.pass(m.ctx)
		case recordData:
			fill.came()
			fallthrough
		default:
			return m.deliver(kind, id, data, d)
		}
		conn, err := dialWorker(m.ctx, addr, ready)
		if err != nil {
			return err
		}
		if wrap != nil {
			conn = wrap(conn)
		}
		mc := m.add(id, conn)
		if mc == nil {
			conn.Close()
			return errRecord
		}
		go m.copyOut(mc, nil, nil, fill)
		return nil
	}))
}

func loopback(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	return err == nil && ap.Addr().IsLoopback()
}

func dialWorker(ctx context.Context, addr string, ready time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, ready)
	defer cancel()
	var d net.Dialer
	for {
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("chain: worker did not listen: %w", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type muxConn struct {
	id                    uint32
	conn                  net.Conn
	localDone, remoteDone bool
}

// mux multiplexes worker connections over one stagelink.Pump, which it feeds
// through an in-memory pipe.
type mux struct {
	ctx    context.Context
	cancel context.CancelFunc
	app    net.Conn
	pumped chan error
	ended  chan struct{} // closed when the link has said goodbye

	wmu sync.Mutex // one record at a time

	mu     sync.Mutex
	conns  map[uint32]*muxConn
	closed bool
}

func startMux(ctx context.Context, c stagelink.Courier, s *relaywire.Session, minFrame int) *mux {
	m := &mux{pumped: make(chan error, 1), ended: make(chan struct{}), conns: map[uint32]*muxConn{}}
	m.ctx, m.cancel = context.WithCancel(ctx)
	app, link := net.Pipe()
	m.app = app
	go func() {
		defer close(m.ended)
		m.pumped <- stagelink.Pump(m.ctx, link, c, s, stagelink.Options{MinFrame: minFrame, Coalesce: -1})
	}()
	context.AfterFunc(m.ctx, func() { app.Close() })
	return m
}

// stop closes every worker connection and the link.
func (m *mux) stop() {
	m.mu.Lock()
	m.closed = true
	for _, mc := range m.conns {
		mc.conn.Close()
	}
	m.mu.Unlock()
	m.cancel()
	m.app.Close()
	<-m.ended
}

// result prefers the caller's cancellation, then the demux error, then how the
// pump ended.
func (m *mux) result(ctx context.Context, demuxErr error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if demuxErr != nil {
		return demuxErr
	}
	m.app.Close()
	err := <-m.pumped
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// demux hands each record from the peer to handle. It returns nil when the
// link ended.
func (m *mux) demux(handle func(kind byte, id uint32, data []byte) error) error {
	header := make([]byte, recordHeader)
	buf := make([]byte, recordMax)
	for {
		if _, err := io.ReadFull(m.app, header); err != nil {
			return nil
		}
		n := binary.BigEndian.Uint32(header[5:])
		if n > recordMax {
			return errRecord
		}
		if _, err := io.ReadFull(m.app, buf[:n]); err != nil {
			return nil
		}
		if err := handle(header[0], binary.BigEndian.Uint32(header[1:]), buf[:n]); err != nil {
			return err
		}
	}
}

// deliver applies a data or close record to its connection. Records for a
// connection already gone are dropped.
func (m *mux) deliver(kind byte, id uint32, data []byte, d *Digest) error {
	if kind != recordData && kind != recordClose {
		return errRecord
	}
	m.mu.Lock()
	mc := m.conns[id]
	m.mu.Unlock()
	if mc == nil {
		return nil
	}
	if kind == recordClose {
		if half, ok := mc.conn.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		}
		m.finish(mc, false)
		return nil
	}
	if d != nil {
		d.add(data)
	}
	if _, err := mc.conn.Write(data); err != nil {
		mc.conn.Close() // copyOut then reports the close
	}
	return nil
}

func (m *mux) add(id uint32, conn net.Conn) *muxConn {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.conns[id] != nil {
		return nil
	}
	mc := &muxConn{id: id, conn: conn}
	m.conns[id] = mc
	return mc
}

// copyOut sends what the local worker writes until it closes. Each message
// leaves in one frame, so that the relay sees neither how it was written nor
// how much of it there is: whole says that one is complete, and without that a
// pause ends it.
func (m *mux) copyOut(mc *muxConn, d *Digest, whole func([]byte) bool, fill *Filler) {
	buf := make([]byte, maxGather)
	for {
		n, err := gather(mc.conn, buf, whole)
		if n > 0 {
			if whole != nil && whole(buf[:n]) {
				if fill.leaves(m.ctx, n) != nil {
					return
				}
			} else if whole != nil {
				if answer := fill.ends(buf[:n]); answer != nil {
					_, _ = mc.conn.Write(answer)
				}
			}
			if fill.clear(m.ctx) != nil {
				return
			}
			if d != nil {
				d.add(buf[:n])
			}
			if m.write(recordData, mc.id, buf[:n]) != nil {
				return
			}
		}
		if err != nil {
			if fill.clear(m.ctx) != nil {
				return
			}
			_ = m.write(recordClose, mc.id, nil)
			m.finish(mc, true)
			return
		}
	}
}

// finish records that one direction ended and drops the connection after both.
func (m *mux) finish(mc *muxConn, local bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if local {
		mc.localDone = true
	} else {
		mc.remoteDone = true
	}
	if mc.localDone && mc.remoteDone {
		mc.conn.Close()
		delete(m.conns, mc.id)
	}
}

// gather reads into buf until it holds a message.
func gather(conn net.Conn, buf []byte, whole func([]byte) bool) (int, error) {
	n, err := conn.Read(buf)
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	for err == nil && n < len(buf) && (whole == nil || !whole(buf[:n])) {
		_ = conn.SetReadDeadline(time.Now().Add(quiet))
		var more int
		more, err = conn.Read(buf[n:])
		n += more
		if ne := net.Error(nil); errors.As(err, &ne) && ne.Timeout() {
			return n, nil
		}
	}
	return n, err
}

// write sends data as records of at most recordMax bytes, all at once.
func (m *mux) write(kind byte, id uint32, data []byte) error {
	return m.writeAll(records(nil, kind, id, data))
}

// writeFill sends a pass without content that takes as much room as a message
// of size bytes.
func (m *mux) writeFill(size int) error {
	return m.writeAll(records(records(nil, recordFill, 0, nil), recordPad, 0, make([]byte, max(0, size-recordHeader))))
}

func (m *mux) writeAll(b []byte) error {
	m.wmu.Lock()
	defer m.wmu.Unlock()
	_, err := m.app.Write(b)
	return err
}

func records(records []byte, kind byte, id uint32, data []byte) []byte {
	records = slices.Grow(records, len(data)+(len(data)/recordMax+1)*recordHeader)
	for {
		part := data[:min(len(data), recordMax)]
		data = data[len(part):]
		records = append(records, kind)
		records = binary.BigEndian.AppendUint32(records, id)
		records = binary.BigEndian.AppendUint32(records, uint32(len(part)))
		records = append(records, part...)
		if len(data) == 0 {
			return records
		}
	}
}
