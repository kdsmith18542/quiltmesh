// Package transfer supervises the product iroh sidecar (qm-transfer) and
// coordinates tracker/LAN peer discovery, opt-in seeding and P2P fetches for
// the daemon.
package transfer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type sidecarEvent struct {
	Ev        string            `json:"ev"`
	ID        uint64            `json:"id"`
	SeedID    uint64            `json:"seed_id"`
	Ticket    json.RawMessage   `json:"ticket"`
	Bytes     uint64            `json:"bytes"`
	Tile      string            `json:"tile"`
	OK        bool              `json:"ok"`
	Cancelled bool              `json:"cancelled"`
	Missing   []string          `json:"missing"`
	Msg       string            `json:"msg"`
	Peers     []json.RawMessage `json:"peers"`
	Outboard  []byte            `json:"outboard"`
	Addr      string            `json:"addr"`
	Connected bool              `json:"connected"`
}

type sidecar struct {
	path      string
	relayURLs []string

	startMu      sync.Mutex
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	done         chan struct{}
	closed       bool
	onExit       func()
	onUpload     func(uint64)
	onDownload   func(uint64)
	onExternal   func()
	rateMbit     float64
	downRateMbit float64
	rateSet      bool

	// external is the public address the router opened for seeding, if any.
	external atomic.Pointer[netip.AddrPort]
	// behindNAT is set when the router opened a port but is itself behind
	// another NAT, so its address is not public.
	behindNAT atomic.Bool
	// relayUp is set while the relay that introduces peers is connected.
	relayUp atomic.Bool

	writeMu sync.Mutex

	subsMu sync.Mutex
	subs   map[uint64]chan sidecarEvent
	nextID uint64
}

func newSidecar(path string, relayURLs []string) *sidecar {
	seen := map[string]bool{}
	var clean []string
	for _, raw := range relayURLs {
		u := strings.TrimSpace(raw)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		clean = append(clean, u)
	}
	return &sidecar{path: path, relayURLs: clean, subs: map[uint64]chan sidecarEvent{}}
}

// setOnExit registers a callback fired asynchronously whenever a running
// sidecar process exits unexpectedly (not on Close).
func (s *sidecar) setOnExit(fn func()) {
	s.startMu.Lock()
	s.onExit = fn
	s.startMu.Unlock()
}

// setOnUpload registers a callback for daemon-bound upload byte accounting.
func (s *sidecar) setOnUpload(fn func(uint64)) {
	s.startMu.Lock()
	s.onUpload = fn
	s.startMu.Unlock()
}

// setOnExternal registers a callback for a change of the router-opened address.
func (s *sidecar) setOnExternal(fn func()) {
	s.startMu.Lock()
	s.onExternal = fn
	s.startMu.Unlock()
}

// externalAddr returns the public address the router opened, or nil.
func (s *sidecar) externalAddr() *netip.AddrPort {
	if s == nil {
		return nil
	}
	return s.external.Load()
}

// setExternal stores the router-opened address. An address that is not public
// (a router behind another router) helps nobody and counts as none.
func (s *sidecar) setExternal(raw string) {
	var next *netip.AddrPort
	ap, err := netip.ParseAddrPort(raw)
	if err == nil && publicAddr(ap.Addr()) {
		next = &ap
	}
	s.behindNAT.Store(err == nil && next == nil)
	prev := s.external.Swap(next)
	if (prev == nil && next == nil) || (prev != nil && next != nil && *prev == *next) {
		return
	}
	s.startMu.Lock()
	fn := s.onExternal
	s.startMu.Unlock()
	if fn != nil {
		go fn()
	}
}

// setOnDownload registers a callback for session peer-fetch byte metering.
func (s *sidecar) setOnDownload(fn func(uint64)) {
	s.startMu.Lock()
	s.onDownload = fn
	s.startMu.Unlock()
}

func (s *sidecar) ensureStarted() (chan struct{}, error) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.closed {
		return nil, errors.New("transfer sidecar is closed")
	}
	if s.cmd != nil {
		select {
		case <-s.done:
			// exited; start a fresh process below
		default:
			return s.done, nil
		}
	}
	cmd := exec.Command(s.path)
	if len(s.relayURLs) > 0 {
		cmd.Env = append(os.Environ(), "QUILTMESH_RELAYS="+strings.Join(s.relayURLs, ","))
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	s.cmd, s.stdin, s.done = cmd, in, done
	if s.rateSet {
		// A fresh sidecar process starts with a zero (unlimited) limiter;
		// restore the last rates before any command that could seed/fetch.
		raw, _ := json.Marshal(map[string]any{
			"cmd":       "set_rate",
			"id":        0,
			"up_mbit":   s.rateMbit,
			"down_mbit": s.downRateMbit,
		})
		raw = append(raw, '\n')
		_, _ = in.Write(raw)
	}
	go s.readLoop(out, cmd, done)
	return done, nil
}

func (s *sidecar) readLoop(out io.Reader, cmd *exec.Cmd, done chan struct{}) {
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	for sc.Scan() {
		var ev sidecarEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			continue
		}
		if ev.Ev == "upload" || ev.Ev == "download" {
			if ev.Bytes > 0 {
				s.startMu.Lock()
				fn := s.onUpload
				if ev.Ev == "download" {
					fn = s.onDownload
				}
				s.startMu.Unlock()
				if fn != nil {
					go fn(ev.Bytes)
				}
			}
			continue
		}
		if ev.Ev == "external_addr" {
			s.setExternal(ev.Addr)
			continue
		}
		if ev.Ev == "relay" {
			s.relayUp.Store(ev.Connected)
			continue
		}
		s.subsMu.Lock()
		ch := s.subs[ev.ID]
		s.subsMu.Unlock()
		if ch != nil {
			select {
			case ch <- ev:
			case <-done:
			}
		}
	}
	_ = cmd.Wait()
	s.external.Store(nil)
	s.behindNAT.Store(false)
	s.relayUp.Store(false)
	close(done)
	s.startMu.Lock()
	onExit := s.onExit
	closing := s.closed
	s.startMu.Unlock()
	if !closing && onExit != nil {
		go onExit()
	}
}

func (s *sidecar) nextIDLocked() uint64 {
	s.nextID++
	return s.nextID
}

// write sends one command line. Stop may run at any time, so the pipe is read
// under startMu and a stopped sidecar is an error.
func (s *sidecar) write(raw []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.startMu.Lock()
	in := s.stdin
	s.startMu.Unlock()
	if in == nil {
		return errors.New("transfer sidecar is stopped")
	}
	_, err := in.Write(raw)
	return err
}

func (s *sidecar) begin(ctx context.Context, command map[string]any) (uint64, chan sidecarEvent, chan struct{}, error) {
	done, err := s.ensureStarted()
	if err != nil {
		return 0, nil, nil, err
	}
	s.subsMu.Lock()
	id := s.nextIDLocked()
	ch := make(chan sidecarEvent, 1024)
	s.subs[id] = ch
	s.subsMu.Unlock()
	command["id"] = id
	raw, err := json.Marshal(command)
	if err != nil {
		s.unregister(id)
		return 0, nil, nil, err
	}
	raw = append(raw, '\n')
	if werr := s.write(raw); werr != nil {
		s.unregister(id)
		return 0, nil, nil, werr
	}
	return id, ch, done, nil
}

func (s *sidecar) unregister(id uint64) {
	s.subsMu.Lock()
	delete(s.subs, id)
	s.subsMu.Unlock()
}

func (s *sidecar) call(ctx context.Context, command map[string]any, timeout time.Duration, accept func(sidecarEvent) bool) (sidecarEvent, error) {
	id, ch, done, err := s.begin(ctx, command)
	if err != nil {
		return sidecarEvent{}, err
	}
	defer s.unregister(id)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-ch:
			if ev.Ev == "error" {
				return ev, errors.New(ev.Msg)
			}
			if ev.ID == id && accept(ev) {
				return ev, nil
			}
		case <-done:
			return sidecarEvent{}, errors.New("transfer sidecar exited")
		case <-ctx.Done():
			return sidecarEvent{}, ctx.Err()
		case <-timer.C:
			return sidecarEvent{}, fmt.Errorf("transfer sidecar command timed out after %s", timeout)
		}
	}
}

type sidecarSeed struct {
	SeedID uint64
	Ticket json.RawMessage
}

func (s *sidecar) Seed(ctx context.Context, file string, tiles any, man, bind string) (sidecarSeed, error) {
	command := map[string]any{
		"cmd":   "seed",
		"file":  file,
		"tiles": tiles,
		"man":   man,
	}
	if bind != "" {
		command["bind"] = bind
	}
	timeout := 30 * time.Minute
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 {
			timeout = remaining
		}
	}
	ev, err := s.call(ctx, command, timeout, func(ev sidecarEvent) bool { return ev.Ev == "seeding" })
	if err != nil {
		return sidecarSeed{}, err
	}
	seedID := ev.SeedID
	if seedID == 0 {
		seedID = ev.ID
	}
	return sidecarSeed{SeedID: seedID, Ticket: ev.Ticket}, nil
}

func (s *sidecar) StopSeed(ctx context.Context, seedID uint64) error {
	_, err := s.call(ctx, map[string]any{
		"cmd":     "stop_seed",
		"seed_id": seedID,
	}, 10*time.Second, func(ev sidecarEvent) bool { return ev.Ev == "ack" })
	return err
}

func (s *sidecar) SetRate(ctx context.Context, upMbit, downMbit float64) error {
	s.startMu.Lock()
	s.rateMbit = upMbit
	s.downRateMbit = downMbit
	s.rateSet = true
	s.startMu.Unlock()
	_, err := s.call(ctx, map[string]any{
		"cmd":       "set_rate",
		"up_mbit":   upMbit,
		"down_mbit": downMbit,
	}, 5*time.Second, func(ev sidecarEvent) bool { return ev.Ev == "ack" })
	return err
}

func (s *sidecar) SetReciprocity(ctx context.Context, priorities map[string]float64) error {
	if priorities == nil {
		priorities = map[string]float64{}
	}
	_, err := s.call(ctx, map[string]any{
		"cmd":        "reciprocity",
		"priorities": priorities,
	}, 5*time.Second, func(ev sidecarEvent) bool { return ev.Ev == "ack" })
	return err
}

func (s *sidecar) Discover(ctx context.Context, man string, timeoutMs uint64) ([]json.RawMessage, error) {
	ev, err := s.call(ctx, map[string]any{
		"cmd":        "discover",
		"man":        man,
		"timeout_ms": timeoutMs,
	}, time.Duration(timeoutMs+3000)*time.Millisecond, func(ev sidecarEvent) bool { return ev.Ev == "peers" })
	if err != nil {
		return nil, err
	}
	return ev.Peers, nil
}

// Peers records the supplied endpoint tickets for man in the sidecar's
// bounded peer book and returns up to 20 peers learned by peer exchange.
func (s *sidecar) Peers(ctx context.Context, man string, peers []json.RawMessage) ([]json.RawMessage, error) {
	if peers == nil {
		peers = []json.RawMessage{}
	}
	ev, err := s.call(ctx, map[string]any{
		"cmd":   "peers",
		"man":   man,
		"peers": peers,
	}, 5*time.Second, func(ev sidecarEvent) bool { return ev.Ev == "peers" })
	if err != nil {
		return nil, err
	}
	return ev.Peers, nil
}

func (s *sidecar) Outboard(ctx context.Context, tileID string, peers []json.RawMessage) ([]byte, error) {
	if peers == nil {
		peers = []json.RawMessage{}
	}
	ev, err := s.call(ctx, map[string]any{
		"cmd":     "outboard",
		"tile_id": tileID,
		"peers":   peers,
	}, 12*time.Second, func(ev sidecarEvent) bool { return ev.Ev == "outboard" })
	if err != nil {
		return nil, err
	}
	return ev.Outboard, nil
}

func (s *sidecar) Fetch(
	ctx context.Context,
	out, man string,
	tiles any,
	tilePriorities []uint8,
	peers []json.RawMessage,
	perPeer int,
	pieceKib int,
	bind string,
	onTile func(string) error,
	onProgress func(uint64),
) ([]string, error) {
	return s.FetchWithParity(ctx, out, man, tiles, tilePriorities, peers, nil, perPeer, pieceKib, bind, onTile, onProgress)
}

func (s *sidecar) FetchWithParity(
	ctx context.Context,
	out, man string,
	tiles any,
	tilePriorities []uint8,
	peers []json.RawMessage,
	tileParity map[string]uint8,
	perPeer int,
	pieceKib int,
	bind string,
	onTile func(string) error,
	onProgress func(uint64),
) ([]string, error) {
	priorities := make([]int, len(tilePriorities))
	for i, p := range tilePriorities {
		priorities[i] = int(p)
	}
	if tileParity == nil {
		tileParity = map[string]uint8{}
	}
	command := map[string]any{
		"cmd":             "fetch",
		"man":             man,
		"out":             out,
		"tiles":           tiles,
		"tile_priorities": priorities,
		"tile_parity":     tileParity,
		"peers":           peers,
		"per_peer":        perPeer,
		"piece_kib":       pieceKib,
	}
	if bind != "" {
		// share the stable seeding endpoint so seeders behind NAT can
		// hole-punch to this port (it is the one opened/mapped)
		command["bind"] = bind
	}
	id, ch, done, err := s.begin(ctx, command)
	if err != nil {
		return nil, err
	}
	defer s.unregister(id)
	ctxCh := ctx.Done()
	var cancelTimer <-chan time.Time
	for {
		select {
		case ev := <-ch:
			switch ev.Ev {
			case "tile":
				if onTile != nil {
					if err := onTile(ev.Tile); err != nil {
						return nil, err
					}
				}
			case "progress":
				if onProgress != nil {
					onProgress(ev.Bytes)
				}
			case "done":
				if ctx.Err() != nil {
					return ev.Missing, ctx.Err()
				}
				return ev.Missing, nil
			case "error":
				if ev.Cancelled || ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, errors.New(ev.Msg)
			}
		case <-done:
			return nil, errors.New("transfer sidecar exited")
		case <-ctxCh:
			ctxCh = nil
			s.subsMu.Lock()
			cid := s.nextIDLocked()
			s.subsMu.Unlock()
			raw, _ := json.Marshal(map[string]any{"cmd": "cancel", "id": cid, "fetch_id": id})
			raw = append(raw, '\n')
			_ = s.write(raw)
			cancelTimer = time.After(3 * time.Second)
		case <-cancelTimer:
			return nil, ctx.Err()
		}
	}
}

func (s *sidecar) Stop() {
	s.startMu.Lock()
	cmd, stdin, done := s.cmd, s.stdin, s.done
	s.cmd, s.stdin, s.done = nil, nil, nil
	s.rateSet, s.rateMbit, s.downRateMbit = false, 0, 0
	s.startMu.Unlock()
	if cmd == nil {
		return
	}
	_ = stdin.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-done
	}
}

func (s *sidecar) Close() {
	s.startMu.Lock()
	s.closed = true
	s.startMu.Unlock()
	s.Stop()
}
