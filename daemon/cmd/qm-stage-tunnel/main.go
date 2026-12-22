//go:build experimental

// qm-stage-tunnel is an experimental spike tool (T1-S1 step 3). It carries a
// stage worker's TCP byte stream over the Shared relay with the same framing
// the Shared protocol uses: a fresh X25519 introduce per connection,
// AES-256-GCM frames with sequence numbers, bucket padding, and one HTTPS
// POST per frame with long-poll receive.
//
// "listen" accepts TCP connections on a loopback address (the upstream stage
// dials it as if it were the next worker) and opens one relay session per
// connection as the requester. "dial" waits for those sessions as the donor
// and connects each to the real worker. Session IDs are <prefix>-<n>, taken
// in order on both sides.
//
// Build with: go build -tags experimental ./cmd/qm-stage-tunnel
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
)

// Leave room for the 4-byte length prefix inside a data frame.
const chunk = relaywire.MaxDataPayload

var (
	framesOut, framesIn atomic.Int64
	bytesOut, bytesIn   atomic.Int64
	padOut              atomic.Int64
	// coalesce is how long the sender keeps reading after the first bytes
	// of a write, so one stage message becomes one frame. Each extra frame
	// costs a relay round trip, because sends are acknowledged in order.
	coalesce time.Duration
	// sendDepth frames may be posted at once; recvDepth long-polls stay open.
	sendDepth, recvDepth int
	// maxFrame caps the payload of one frame (testing: forces splits).
	maxFrame int
)

func main() {
	if len(os.Args) < 2 || (os.Args[1] != "listen" && os.Args[1] != "dial") {
		fmt.Fprintln(os.Stderr, "usage: qm-stage-tunnel listen|dial [flags]")
		os.Exit(2)
	}
	mode := os.Args[1]
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	relayURL := fs.String("relay", "", "relay base URL (https)")
	caFile := fs.String("ca", "", "PEM file trusted for the relay certificate")
	ticket := fs.String("ticket", "", "relay ticket shared by both sides")
	prefix := fs.String("session-prefix", "", "session ID prefix shared by both sides")
	local := fs.String("local", "", "listen: loopback address to accept on; dial: worker address to connect to")
	wait := fs.Duration("wait", 500*time.Millisecond, "long-poll wait per receive request")
	fs.IntVar(&maxFrame, "max-frame", chunk, "largest payload per frame in bytes (lower it to test split messages)")
	fs.IntVar(&sendDepth, "send-depth", 4, "frames posted to the relay at once")
	fs.IntVar(&recvDepth, "recv-depth", 4, "long-poll receives kept open at once")
	relayClock := fs.Bool("relay-clock", false, "take the handshake time from the relay's Date header instead of the local clock")
	fs.DurationVar(&coalesce, "coalesce", time.Millisecond, "keep reading this long after the first bytes before sending a frame; 0 sends each read")
	_ = fs.Parse(os.Args[2:])
	if maxFrame < 1 || maxFrame > chunk {
		log.Fatalf("-max-frame must be 1..%d", chunk)
	}
	if sendDepth < 1 || recvDepth < 1 {
		log.Fatal("-send-depth and -recv-depth must be at least 1")
	}
	if *relayURL == "" || *ticket == "" || *prefix == "" || *local == "" {
		log.Fatal("-relay, -ticket, -session-prefix and -local are required")
	}
	client, err := httpClient(*caFile)
	if err != nil {
		log.Fatal(err)
	}
	t := &tunnel{relay: *relayURL, ticket: *ticket, prefix: *prefix, http: client, wait: *wait}
	if *relayClock {
		off, err := relayOffset(client, *relayURL)
		if err != nil {
			log.Fatalf("relay clock: %v", err)
		}
		t.offset = off
		log.Printf("relay clock: local clock is %s behind the relay", off)
	}
	go t.report()
	if mode == "listen" {
		err = t.listen(*local)
	} else {
		err = t.dial(*local)
	}
	log.Fatal(err)
}

func httpClient(caFile string) (*http.Client, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("no certificates in -ca file")
		}
		cfg.RootCAs = pool
	}
	tr := &http.Transport{TLSClientConfig: cfg, MaxIdleConnsPerHost: 16}
	return &http.Client{Timeout: 15 * time.Second, Transport: tr}, nil
}

type tunnel struct {
	relay, ticket, prefix string
	http                  *http.Client
	wait                  time.Duration
	offset                time.Duration // added to the local clock (see -relay-clock)
}

func (t *tunnel) now() time.Time { return time.Now().Add(t.offset).UTC() }

// relayOffset returns how far the relay's clock (its HTTP Date header) is
// ahead of the local one. Introduces are rejected beyond relaywire's
// MaxClockSkew, so a host with a wrong clock cannot open sessions otherwise.
func relayOffset(client *http.Client, relay string) (time.Duration, error) {
	start := time.Now()
	resp, err := client.Head(relay)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	at, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return 0, err
	}
	mid := start.Add(time.Since(start) / 2)
	return at.Sub(mid).Round(time.Second), nil
}

func (t *tunnel) report() {
	for range time.Tick(10 * time.Second) {
		log.Printf("frames out=%d in=%d payload bytes out=%d in=%d wire bytes out=%d",
			framesOut.Load(), framesIn.Load(), bytesOut.Load(), bytesIn.Load(), padOut.Load())
	}
}

// open performs the introduce handshake for one session and returns the
// relay endpoint and the encrypted session.
func (t *tunnel) open(ctx context.Context, id string, role relaywire.Role) (*sharednet.Endpoint, *relaywire.Session, error) {
	ep, err := sharednet.NewEndpoint(sharednet.EndpointConfig{
		RelayURL: t.relay, RelayTicket: t.ticket, SessionID: id, Role: role, HTTP: t.http, Wait: t.wait,
	})
	if err != nil {
		return nil, nil, err
	}
	kp, err := relaywire.GenerateKey()
	if err != nil {
		return nil, nil, err
	}
	intro, err := relaywire.NewIntroduce(id, t.ticket, kp, t.now())
	if err != nil {
		return nil, nil, err
	}
	raw, err := relaywire.EncodeIntroduce(intro)
	if err != nil {
		return nil, nil, err
	}
	if err := ep.Send(ctx, raw); err != nil {
		return nil, nil, err
	}
	var peerRaw []byte
	for peerRaw == nil {
		peerRaw, err = ep.Recv(ctx)
		if err != nil {
			return nil, nil, err
		}
	}
	peer, err := relaywire.DecodeIntroduce(peerRaw)
	if err != nil || peer.SessionID != id || peer.RelayTicket != t.ticket {
		return nil, nil, errors.New("peer introduce rejected")
	}
	sess, err := relaywire.Establish(relaywire.EstablishConfig{
		Role: role, OwnKey: kp, OwnIntroduce: intro, PeerIntroduce: peer,
		Path: relaywire.Path{RelayURL: t.relay, RelayTicket: t.ticket},
		Now:  t.now,
	})
	return ep, sess, err
}

func (t *tunnel) listen(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	log.Printf("listen: accepting on %s, relay %s", ln.Addr(), t.relay)
	for n := 1; ; n++ {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		id := fmt.Sprintf("%s-%d", t.prefix, n)
		go func() {
			start := time.Now()
			ep, sess, err := t.open(context.Background(), id, relaywire.RoleRequester)
			if err != nil {
				log.Printf("%s: open: %v", id, err)
				c.Close()
				return
			}
			log.Printf("%s: session open in %s", id, time.Since(start).Round(time.Millisecond))
			pump(id, c, ep, sess)
		}()
	}
}

func (t *tunnel) dial(addr string) error {
	log.Printf("dial: forwarding sessions to %s, relay %s", addr, t.relay)
	for n := 1; ; n++ {
		id := fmt.Sprintf("%s-%d", t.prefix, n)
		ep, sess, err := t.open(context.Background(), id, relaywire.RoleDonor)
		for tries := 1; err != nil; tries++ {
			if tries == 30 {
				return fmt.Errorf("%s: open: %w", id, err)
			}
			time.Sleep(time.Second)
			ep, sess, err = t.open(context.Background(), id, relaywire.RoleDonor)
		}
		c, err := net.Dial("tcp", addr)
		if err != nil {
			log.Printf("%s: worker dial: %v", id, err)
			continue
		}
		log.Printf("%s: session open, connected to worker", id)
		go pump(id, c, ep, sess)
	}
}

// readMore keeps reading into buf[n:] until the connection is quiet for the
// coalesce window or buf is full. A timeout is not an error.
func readMore(c net.Conn, buf []byte, n int) (int, error) {
	for n < len(buf) {
		_ = c.SetReadDeadline(time.Now().Add(coalesce))
		m, err := c.Read(buf[n:])
		n += m
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			_ = c.SetReadDeadline(time.Time{})
			return n, err
		}
	}
	_ = c.SetReadDeadline(time.Time{})
	return n, nil
}

// pump copies bytes both ways until either side closes. Each TCP read (or
// coalesced run of reads) becomes one sealed data frame; an empty data frame
// signals close. Up to sendDepth frames are posted at once and recvDepth
// long-polls stay open, so a message split across frames does not pay a
// relay round trip per frame. Frames may then reach the relay out of order;
// the receiver restores order from the authenticated sequence number in each
// frame header before opening it.
func pump(id string, c net.Conn, ep *sharednet.Endpoint, sess *relaywire.Session) {
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	done := func() { once.Do(func() { cancel(); c.Close(); sess.Close() }) }
	defer done()
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	// Sending: the reader queues bytes; whenever one of sendDepth senders is
	// free it seals everything queued (up to maxFrame) into one frame and
	// posts it. Bytes that arrive while every sender is busy therefore
	// leave together, and a message split across frames does not wait a
	// relay round trip per frame. Sealing happens under the queue lock, so
	// sequence numbers follow byte order.
	var (
		qmu      sync.Mutex
		qcond    = sync.NewCond(&qmu)
		queued   []byte
		eof      bool
		sentEOF  bool
		maxQueue = 4 * chunk
	)
	go func() {
		<-ctx.Done()
		qmu.Lock()
		eof = true
		qcond.Broadcast()
		qmu.Unlock()
	}()
	go func() {
		buf := make([]byte, maxFrame)
		for {
			n, err := c.Read(buf)
			if err == nil && coalesce > 0 {
				n, err = readMore(c, buf, n)
			}
			qmu.Lock()
			for len(queued) >= maxQueue && !eof {
				qcond.Wait()
			}
			queued = append(queued, buf[:n]...)
			bytesOut.Add(int64(n))
			if err != nil {
				eof = true
			}
			qcond.Broadcast()
			stop := eof
			qmu.Unlock()
			if stop {
				return
			}
		}
	}()
	var senders sync.WaitGroup
	for i := 0; i < sendDepth; i++ {
		senders.Add(1)
		go func() {
			defer senders.Done()
			for {
				qmu.Lock()
				for len(queued) == 0 && !eof {
					qcond.Wait()
				}
				if ctx.Err() != nil || (len(queued) == 0 && sentEOF) {
					qmu.Unlock()
					return
				}
				var payload []byte
				if len(queued) > 0 {
					n := min(len(queued), maxFrame)
					payload = append([]byte(nil), queued[:n]...)
					queued = queued[n:]
				} else {
					sentEOF = true // an empty data frame signals close
				}
				frame, err := sess.Seal(relaywire.FrameData, payload)
				qcond.Broadcast()
				qmu.Unlock()
				if err != nil {
					done()
					return
				}
				if err := ep.Send(ctx, frame); err != nil {
					done()
					return
				}
				framesOut.Add(1)
				padOut.Add(int64(len(frame)))
			}
		}()
	}
	go func() { senders.Wait(); done() }()

	// Receiving: recvDepth long-polls feed one reordering loop.
	raws := make(chan []byte, 4*recvDepth)
	for i := 0; i < recvDepth; i++ {
		go func() {
			for {
				raw, err := ep.Recv(ctx)
				if err != nil {
					if !errors.Is(err, context.Canceled) && ctx.Err() == nil {
						log.Printf("%s: recv: %v", id, err)
					}
					done()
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
	const maxPending = 256
	pending := map[uint64][]byte{}
	var next uint64
	for {
		var raw []byte
		select {
		case raw = <-raws:
		case <-ctx.Done():
			return
		}
		if len(raw) < 10 {
			log.Printf("%s: short frame", id)
			return
		}
		seq := binary.BigEndian.Uint64(raw[2:10])
		if seq < next || len(pending) >= maxPending {
			log.Printf("%s: frame %d out of window (next %d, pending %d)", id, seq, next, len(pending))
			return
		}
		pending[seq] = raw
		for {
			f, ok := pending[next]
			if !ok {
				break
			}
			delete(pending, next)
			next++
			_, data, err := sess.Open(f)
			if err != nil {
				log.Printf("%s: open frame: %v", id, err)
				return
			}
			if len(data) == 0 {
				return
			}
			framesIn.Add(1)
			bytesIn.Add(int64(len(data)))
			if _, err := c.Write(data); err != nil {
				return
			}
		}
	}
}
