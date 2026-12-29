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
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/stagelink"
)

const chunk = relaywire.MaxDataPayload

var (
	stats       stagelink.Stats
	linkOptions = stagelink.Options{Stats: &stats}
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
	fs.IntVar(&linkOptions.MaxFrame, "max-frame", chunk, "largest payload per frame in bytes (lower it to test split messages)")
	fs.IntVar(&linkOptions.SendDepth, "send-depth", stagelink.DefaultDepth, "frames posted to the relay at once")
	fs.IntVar(&linkOptions.RecvDepth, "recv-depth", stagelink.DefaultRecvDepth, "long-poll receives kept open at once")
	fs.IntVar(&linkOptions.MinFrame, "min-frame", 0, "pad every frame as at least this many bytes")
	uploadMbps := fs.Float64("upload-mbps", 0, "limit what is sent to the relay to this many Mbit/s; 0 is unlimited")
	keepWarm := fs.Duration("keep-warm", 0, "send the relay a small request this often, so that TCP does not fall back to its initial window between messages; 0 is off")
	relayClock := fs.Bool("relay-clock", false, "take the handshake time from the relay's Date header instead of the local clock")
	fs.DurationVar(&linkOptions.Coalesce, "coalesce", stagelink.DefaultCoalesce, "keep reading this long after the first bytes before sending a frame; 0 sends each read")
	_ = fs.Parse(os.Args[2:])
	if linkOptions.Coalesce == 0 {
		linkOptions.Coalesce = -1 // stagelink reads zero as its default
	}
	if linkOptions.MaxFrame < 1 || linkOptions.MaxFrame > chunk {
		log.Fatalf("-max-frame must be 1..%d", chunk)
	}
	if linkOptions.SendDepth < 1 || linkOptions.RecvDepth < 1 {
		log.Fatal("-send-depth and -recv-depth must be at least 1")
	}
	if *relayURL == "" || *ticket == "" || *prefix == "" || *local == "" {
		log.Fatal("-relay, -ticket, -session-prefix and -local are required")
	}
	client, err := httpClient(*caFile, *uploadMbps)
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
	if *keepWarm > 0 {
		go t.warm(*keepWarm)
	}
	if mode == "listen" {
		err = t.listen(*local)
	} else {
		err = t.dial(*local)
	}
	log.Fatal(err)
}

func httpClient(caFile string, uploadMbps float64) (*http.Client, error) {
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
	tr := &http.Transport{TLSClientConfig: cfg, MaxIdleConnsPerHost: 16, ForceAttemptHTTP2: true}
	if uploadMbps > 0 {
		up := &uplink{rate: uploadMbps * 1e6 / 8}
		var d net.Dialer
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := d.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &limitedConn{Conn: c, up: up}, nil
		}
	}
	return &http.Client{Timeout: 15 * time.Second, Transport: tr}, nil
}

// uplink is one upload limit shared by every connection.
type uplink struct {
	mu   sync.Mutex
	rate float64 // bytes a second
	free time.Time
}

// limitedConn sends as if through the uplink: a write leaves once everything
// before it, and itself, would have been uploaded.
type limitedConn struct {
	net.Conn
	up *uplink
}

func (c *limitedConn) Write(p []byte) (int, error) {
	c.up.mu.Lock()
	if now := time.Now(); c.up.free.Before(now) {
		c.up.free = now
	}
	c.up.free = c.up.free.Add(time.Duration(float64(len(p)) / c.up.rate * float64(time.Second)))
	due := c.up.free
	c.up.mu.Unlock()
	time.Sleep(time.Until(due))
	return c.Conn.Write(p)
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

// warm keeps the connection to the relay from going idle. TCP restarts from
// ten packets after a pause of one retransmission timeout, and a larger
// message then takes another round trip on each leg.
func (t *tunnel) warm(every time.Duration) {
	for range time.Tick(every) {
		go func() {
			if resp, err := t.http.Head(t.relay); err == nil {
				resp.Body.Close()
			}
		}()
	}
}

func (t *tunnel) report() {
	for range time.Tick(10 * time.Second) {
		log.Printf("frames out=%d in=%d payload bytes out=%d in=%d wire bytes out=%d",
			stats.FramesOut.Load(), stats.FramesIn.Load(), stats.BytesOut.Load(), stats.BytesIn.Load(), stats.WireOut.Load())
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

// pump runs one link and logs why it ended, unless a side simply closed.
func pump(id string, c net.Conn, ep *sharednet.Endpoint, sess *relaywire.Session) {
	if err := stagelink.Pump(context.Background(), c, ep, sess, linkOptions); err != nil {
		log.Printf("%s: %v", id, err)
	}
}
