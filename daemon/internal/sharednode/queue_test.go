package sharednode

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

type queueClock struct {
	mu  sync.Mutex
	now time.Time
}

func newQueueClock() *queueClock {
	return &queueClock{now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
}

func (c *queueClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *queueClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func queueJoinMsg(req, session string, deadlineMs, maxTokens uint64, proof []byte) *sharedproto.Message {
	return &sharedproto.Message{
		Type: sharedproto.TypeQueueJoin, Man: nodeManifest, Req: req, Stage: "model",
		DeadlineMs: deadlineMs, MaxTokens: maxTokens, Session: session, PriorityProof: proof,
	}
}

func TestQueueControllerBoundsExpiryAndLeave(t *testing.T) {
	clock := newQueueClock()
	q, err := NewQueueController(QueueConfig{
		MaxEntries: 2, MaxPerSession: 1, MaxActive: 1, MaxWait: time.Second,
		ReadyTimeout: 100 * time.Millisecond, PollInterval: 5 * time.Millisecond, Now: clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	t1, st, err := q.Join(queueJoinMsg("req-queue-0001", "session-q-unit01", 1000, 10, nil))
	if err != nil || !st.Ready || st.Position != 0 || t1 == nil {
		t.Fatalf("first join = %+v err=%v", st, err)
	}
	// Per-session bound prevents one conversation session from filling queue.
	if _, _, err := q.Join(queueJoinMsg("req-queue-0002", "session-q-unit01", 1000, 10, nil)); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("per-session bound error = %v", err)
	}
	t2, st, err := q.Join(queueJoinMsg("req-queue-0002", "session-q-unit02", 1000, 10, nil))
	if err != nil || st.Ready || st.Position != 1 || st.ETAMs == 0 || st.ExpiresMs == 0 || t2 == nil {
		t.Fatalf("second join = %+v err=%v", st, err)
	}
	// Global bounded capacity.
	if _, _, err := q.Join(queueJoinMsg("req-queue-0003", "session-q-unit03", 1000, 10, nil)); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("global bound error = %v", err)
	}
	// Duplicate session+req key fails closed.
	if q.Leave(t1) != true {
		t.Fatal("leave of ready ticket failed")
	}
	if _, _, err := q.Join(queueJoinMsg("req-queue-0003", "session-q-unit03", 50, 10, nil)); err != nil {
		t.Fatalf("join after leave failed: %v", err)
	}
	stats := q.Stats()
	if stats.Total != 2 || stats.Queued != 1 || stats.Ready != 1 || stats.Active != 0 {
		t.Fatalf("queue stats = %+v", stats)
	}
	// Ready reservation and queued deadline expiry both release capacity.
	clock.Advance(150 * time.Millisecond)
	if q.Acquire(t2) {
		t.Fatal("expired ready ticket acquired")
	}
	stats = q.Stats()
	if stats.Total != 0 || stats.Queued != 0 || stats.Ready != 0 || stats.Active != 0 {
		t.Fatalf("expired stats = %+v", stats)
	}
	// Invalid joins fail closed without mutating state.
	if _, _, err := q.Join(&sharedproto.Message{Type: sharedproto.TypeQueueJoin}); !errors.Is(err, ErrQueueInvalid) {
		t.Fatalf("invalid join error = %v", err)
	}
}

func TestQueueControllerPriorityFairnessAndAcquire(t *testing.T) {
	clock := newQueueClock()
	q, err := NewQueueController(QueueConfig{
		MaxEntries: 8, MaxPerSession: 4, MaxActive: 1, MaxWait: 10 * time.Second,
		ReadyTimeout: time.Second, PollInterval: 5 * time.Millisecond, Now: clock.Now,
		PriorityVerifier: func(proof []byte) (uint64, bool) {
			if len(proof) == 1 && proof[0] == 9 {
				return 10, true
			}
			return 0, false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	holder, _, err := q.Join(queueJoinMsg("req-hold-0001", "session-q-hold01", 5000, 10, nil))
	if err != nil || !q.Acquire(holder) {
		t.Fatalf("holder acquire = %v err=%v", q.Acquire(holder), err)
	}
	if _, _, err := q.Join(queueJoinMsg("req-bad-0001", "session-q-bad001", 5000, 10, []byte{1})); !errors.Is(err, ErrQueuePriority) {
		t.Fatalf("bad priority proof error = %v", err)
	}
	low, lowSt, err := q.Join(queueJoinMsg("req-low-0001", "session-q-low001", 5000, 10, nil))
	if err != nil || lowSt.Ready || lowSt.Position != 1 {
		t.Fatalf("low join = %+v err=%v", lowSt, err)
	}
	high, highSt, err := q.Join(queueJoinMsg("req-high-001", "session-q-high01", 5000, 10, []byte{9}))
	if err != nil || highSt.Ready || highSt.Position != 1 {
		t.Fatalf("high join = %+v err=%v", highSt, err)
	}
	if st, err := q.Status(low); err != nil || st.Position != 2 {
		t.Fatalf("low position after high join = %+v err=%v", st, err)
	}
	// Releasing the holder promotes the higher-priority entry first.
	q.Release(holder)
	if st, err := q.Status(high); err != nil || !st.Ready || st.Position != 0 {
		t.Fatalf("high status after release = %+v err=%v", st, err)
	}
	if st, err := q.Status(low); err != nil || st.Ready || st.Position != 1 || st.ETAMs == 0 {
		t.Fatalf("low status after release = %+v err=%v", st, err)
	}
	if !q.Acquire(high) || q.Acquire(high) {
		t.Fatal("high acquire transition failed")
	}
	if q.Leave(high) {
		t.Fatal("left active ticket without release")
	}
	q.Release(high)
	if st, err := q.Status(low); err != nil || !st.Ready || st.Position != 0 {
		t.Fatalf("low promoted after high release = %+v err=%v", st, err)
	}
	if !q.Acquire(low) {
		t.Fatal("low acquire failed")
	}
	q.Release(low)
	if st := q.Stats(); st.Total != 0 || st.Active != 0 || st.Ready != 0 || st.Queued != 0 {
		t.Fatalf("final stats = %+v", st)
	}
}

func TestQueueControllerFairnessAndRateLimit(t *testing.T) {
	clock := newQueueClock()
	q, err := NewQueueController(QueueConfig{
		MaxEntries: 8, MaxPerSession: 4, MaxActive: 1, MaxWait: 10 * time.Second,
		ReadyTimeout: time.Second, PollInterval: 5 * time.Millisecond, Now: clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	holder, _, _ := q.Join(queueJoinMsg("req-hold-0002", "session-q-hold02", 5000, 10, nil))
	if !q.Acquire(holder) {
		t.Fatal("holder acquire failed")
	}
	s1a, _, _ := q.Join(queueJoinMsg("req-s1a-0001", "session-q-sess01", 5000, 10, nil))
	s2, _, _ := q.Join(queueJoinMsg("req-s2-00001", "session-q-sess02", 5000, 10, nil))
	s1b, _, _ := q.Join(queueJoinMsg("req-s1b-0001", "session-q-sess01", 5000, 10, nil))
	q.Release(holder)
	// s1 joins first and is promoted, then fairness rotates to s2 rather than
	// granting the same session's second entry back-to-back.
	if st, _ := q.Status(s1a); !st.Ready {
		t.Fatalf("s1a not ready: %+v", st)
	}
	if !q.Acquire(s1a) {
		t.Fatal("s1a acquire")
	}
	q.Release(s1a)
	if st, _ := q.Status(s2); !st.Ready {
		t.Fatalf("s2 not ready after fairness rotation: %+v", st)
	}
	if st, _ := q.Status(s1b); st.Ready {
		t.Fatalf("s1b promoted over s2: %+v", st)
	}
	q.Release(s2)
	q.Release(s1b)

	// Sliding-window donor rate limit.
	rateClock := newQueueClock()
	rate, err := NewQueueController(QueueConfig{
		MaxEntries: 4, MaxPerSession: 2, MaxActive: 2, RateLimit: 1, RateWindow: 10 * time.Second,
		MaxWait: 30 * time.Second, ReadyTimeout: 30 * time.Second, EstimatedService: 100 * time.Millisecond,
		PollInterval: 5 * time.Millisecond, Now: rateClock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	ra, _, err := rate.Join(queueJoinMsg("req-rate-0001", "session-q-rate001", 20000, 10, nil))
	if err != nil {
		t.Fatal(err)
	}
	if st, err := rate.Status(ra); err != nil || !st.Ready {
		t.Fatalf("first rate join = %+v err=%v", st, err)
	}
	rb, st, err := rate.Join(queueJoinMsg("req-rate-0002", "session-q-rate002", 20000, 10, nil))
	if err != nil || st.Ready || st.Position != 1 || st.ETAMs < 9000 {
		t.Fatalf("rate-limited join = %+v err=%v", st, err)
	}
	rateClock.Advance(5 * time.Second)
	if st, err := rate.Status(rb); err != nil || st.Ready || st.Position != 1 {
		t.Fatalf("half-window status = %+v err=%v", st, err)
	}
	rateClock.Advance(5 * time.Second)
	if st, err := rate.Status(rb); err != nil || !st.Ready || st.Position != 0 {
		t.Fatalf("window-ready status = %+v err=%v", st, err)
	}
	if !rate.Acquire(ra) {
		t.Fatal("first rate acquire")
	}
	rate.Release(ra)
	if !rate.Acquire(rb) {
		t.Fatal("second rate acquire")
	}
	rate.Release(rb)
	rc, st, err := rate.Join(queueJoinMsg("req-rate-0003", "session-q-rate003", 20000, 10, nil))
	if err != nil || st.Ready || st.Position != 1 || st.ETAMs < 9000 {
		t.Fatalf("third rate join = %+v err=%v", st, err)
	}
	rateClock.Advance(10 * time.Second)
	if st, err := rate.Status(rc); err != nil || !st.Ready {
		t.Fatalf("third rate ready = %+v err=%v", st, err)
	}
	rate.Leave(rc)
}

func TestQueueRelayPriorityRateAndLeave(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	clock := newQueueClock()
	q, err := NewQueueController(QueueConfig{
		MaxEntries: 8, MaxPerSession: 4, MaxActive: 1, MaxWait: 5 * time.Second,
		ReadyTimeout: 2 * time.Second, EstimatedService: 100 * time.Millisecond,
		PollInterval: 5 * time.Millisecond, Now: clock.Now,
		PriorityVerifier: func(proof []byte) (uint64, bool) {
			return 10, len(proof) == 1 && proof[0] == 9
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	openPair := func(sessionID string, mode sharedflow.Mode) (*sharednet.Peer, *sharednet.Peer) {
		t.Helper()
		type res struct {
			role relaywire.Role
			p    *sharednet.Peer
			err  error
		}
		ch := make(chan res, 2)
		for _, role := range []relaywire.Role{relaywire.RoleRequester, relaywire.RoleDonor} {
			go func(role relaywire.Role) {
				p, err := sharednet.OpenPeer(context.Background(), sharednet.PeerConfig{
					RelayURL: ts.URL, RelayTicket: nodeTicket, SessionID: sessionID,
					Role: role, Mode: mode, HTTP: ts.Client(), Wait: 50 * time.Millisecond,
					IdentityKey: donorSide(role), PeerID: requesterSide(role),
				})
				ch <- res{role, p, err}
			}(role)
		}
		var req, donor *sharednet.Peer
		for i := 0; i < 2; i++ {
			r := <-ch
			if r.err != nil {
				t.Fatalf("OpenPeer %s: %v", sessionID, r.err)
			}
			if r.role == relaywire.RoleRequester {
				req = r.p
			} else {
				donor = r.p
			}
		}
		return req, donor
	}
	type peerResult struct {
		tokens []uint64
		err    error
	}
	// Hold the active slot with a blocked request.
	holdReq, holdDonor := openPair("session-queue-hold01", sharedflow.ModeWhole)
	started := make(chan struct{})
	release := make(chan struct{})
	holdDonorDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := ServeWholeDonor(ctx, holdDonor, WholeDonor{
			Manifest: nodeManifest, Queue: q,
			Execute: TokenExecutorFunc(func(ctx context.Context, _ string, tokens []uint64, _ uint64) ([]uint64, error) {
				close(started)
				select {
				case <-release:
					return []uint64{11}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}),
		})
		holdDonorDone <- err
	}()
	holdReqDone := make(chan peerResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := RequestWhole(ctx, holdReq, WholeRequest{
			Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-queue-hold01",
			RelayTicket: nodeTicket, PromptTokens: []uint64{1}, Queue: &QueueRequest{},
		})
		if err != nil {
			holdReqDone <- peerResult{err: err}
			return
		}
		holdReqDone <- peerResult{tokens: resp.OutputTokens}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("holder request did not start")
	}
	// Queue a lower-priority request and a higher-priority request.
	execOrder := make(chan string, 4)
	type queuedReq struct {
		req, donorReq, donor *sharednet.Peer
		queue                *QueueRequest
		wantToken            uint64
		name                 string
		done                 chan peerResult
	}
	startQueued := func(sessionID, name string, proof []byte, wantToken uint64) *queuedReq {
		rq, dn := openPair(sessionID, sharedflow.ModeWhole)
		qr := &queuedReq{req: rq, donor: dn, name: name, wantToken: wantToken,
			queue: &QueueRequest{PriorityProof: proof}, done: make(chan peerResult, 1)}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := ServeWholeDonor(ctx, dn, WholeDonor{
				Manifest: nodeManifest, Queue: q,
				Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
					execOrder <- name
					return []uint64{wantToken}, nil
				}),
			})
			_ = err
		}()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			resp, err := RequestWhole(ctx, rq, WholeRequest{
				Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: sessionID,
				RelayTicket: nodeTicket, PromptTokens: []uint64{1}, Queue: qr.queue,
			})
			if err != nil {
				qr.done <- peerResult{err: err}
				return
			}
			qr.done <- peerResult{tokens: resp.OutputTokens}
		}()
		return qr
	}
	low := startQueued("session-queue-low001", "low", nil, 21)
	time.Sleep(30 * time.Millisecond)
	high := startQueued("session-queue-high01", "high", []byte{9}, 31)
	deadline := time.Now().Add(3 * time.Second)
	for q.Stats().Queued < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("queued stats = %+v", q.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Queue leave removes a waiting entry over the encrypted relay.
	leaveCtx, cancelLeave := context.WithCancel(context.Background())
	leaveReq, leaveDonor := openPair("session-queue-leav1", sharedflow.ModeWhole)
	leaveDonorCtx, cancelLeaveDonor := context.WithCancel(context.Background())
	go func() {
		_, _ = ServeWholeDonor(leaveDonorCtx, leaveDonor, WholeDonor{
			Manifest: nodeManifest, Queue: q,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return []uint64{99}, nil
			}),
		})
	}()
	leaveDone := make(chan error, 1)
	go func() {
		_, err := RequestWhole(leaveCtx, leaveReq, WholeRequest{
			Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-queue-leav1",
			RelayTicket: nodeTicket, PromptTokens: []uint64{1}, Queue: &QueueRequest{},
		})
		leaveDone <- err
	}()
	deadline = time.Now().Add(3 * time.Second)
	for q.Stats().Queued < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("leave queued stats = %+v", q.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelLeave()
	select {
	case err := <-leaveDone:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("leave request error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("leave request did not return")
	}
	deadline = time.Now().Add(3 * time.Second)
	for q.Stats().Queued >= 3 {
		if time.Now().After(deadline) {
			t.Fatalf("queue_leave did not remove entry: %+v", q.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelLeaveDonor()
	_ = leaveReq.Close()
	_ = leaveDonor.Close()
	// Release the holder; high priority must execute before low.
	close(release)
	select {
	case res := <-holdReqDone:
		if res.err != nil || len(res.tokens) != 1 || res.tokens[0] != 11 {
			t.Fatalf("holder result = %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("holder requester did not finish")
	}
	select {
	case err := <-holdDonorDone:
		if err != nil {
			t.Fatalf("holder donor: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("holder donor did not finish")
	}
	for _, req := range []*queuedReq{high, low} {
		select {
		case res := <-req.done:
			if res.err != nil || len(res.tokens) != 1 || res.tokens[0] != req.wantToken {
				t.Fatalf("%s result = %+v", req.name, res)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s requester did not finish", req.name)
		}
	}
	if got := <-execOrder; got != "high" {
		t.Fatalf("first promoted execution = %q, want high", got)
	}
	if got := <-execOrder; got != "low" {
		t.Fatalf("second promoted execution = %q, want low", got)
	}
	statsDeadline := time.Now().Add(2 * time.Second)
	for {
		st := q.Stats()
		if st.Total == 0 && st.Active == 0 && st.Queued == 0 && st.Ready == 0 {
			break
		}
		if time.Now().After(statsDeadline) {
			t.Fatalf("final relay stats = %+v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Sliding-window donor rate limit waits for the injected clock over relay.
	rateClock := newQueueClock()
	rate, err := NewQueueController(QueueConfig{
		MaxEntries: 4, MaxPerSession: 2, MaxActive: 1, RateLimit: 1, RateWindow: 100 * time.Millisecond,
		MaxWait: 5 * time.Second, ReadyTimeout: time.Second, EstimatedService: 10 * time.Millisecond,
		PollInterval: 5 * time.Millisecond, Now: rateClock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	runRate := func(sessionID string, want uint64, done chan peerResult) {
		rq, dn := openPair(sessionID, sharedflow.ModeWhole)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = ServeWholeDonor(ctx, dn, WholeDonor{
				Manifest: nodeManifest, Queue: rate,
				Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
					return []uint64{want}, nil
				}),
			})
		}()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			resp, err := RequestWhole(ctx, rq, WholeRequest{
				Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: sessionID,
				RelayTicket: nodeTicket, PromptTokens: []uint64{1}, Queue: &QueueRequest{},
			})
			if err != nil {
				done <- peerResult{err: err}
				return
			}
			done <- peerResult{tokens: resp.OutputTokens}
		}()
	}
	firstDone := make(chan peerResult, 1)
	runRate("session-queue-rate01", 41, firstDone)
	select {
	case res := <-firstDone:
		if res.err != nil || len(res.tokens) != 1 || res.tokens[0] != 41 {
			t.Fatalf("first rate result = %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first rate request did not finish")
	}
	secondDone := make(chan peerResult, 1)
	runRate("session-queue-rate02", 42, secondDone)
	deadline = time.Now().Add(3 * time.Second)
	for rate.Stats().Queued < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("rate queued stats = %+v", rate.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case res := <-secondDone:
		t.Fatalf("second rate request ran before window elapsed: %+v", res)
	default:
	}
	rateClock.Advance(100 * time.Millisecond)
	select {
	case res := <-secondDone:
		if res.err != nil || len(res.tokens) != 1 || res.tokens[0] != 42 {
			t.Fatalf("second rate result = %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second rate request did not finish after window")
	}
}

func TestQueueRequiresJoinBeforeOfferOverRelay(t *testing.T) {
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	ts := httptest.NewTLSServer(relay.Handler())
	defer ts.Close()
	defer relay.Close()
	q, err := NewQueueController(QueueConfig{PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	reqPeer, donorPeer := openNetPeers(t, ts.URL, ts.Client(), sharedflow.ModeWhole, "session-queue-direct", nodeTicket)
	defer reqPeer.Close()
	defer donorPeer.Close()
	donorDone := make(chan error, 1)
	go func() {
		_, err := ServeWholeDonor(context.Background(), donorPeer, WholeDonor{
			Manifest: nodeManifest, Queue: q,
			Execute: TokenExecutorFunc(func(context.Context, string, []uint64, uint64) ([]uint64, error) {
				return []uint64{1}, nil
			}),
		})
		donorDone <- err
	}()
	_, err = RequestWhole(context.Background(), reqPeer, WholeRequest{
		Manifest: nodeManifest, TemplateHash: nodeHash, SessionID: "session-queue-direct",
		RelayTicket: nodeTicket, PromptTokens: []uint64{1},
	})
	if !errors.Is(err, ErrDeclined) || !bytes.Contains([]byte(err.Error()), []byte("busy")) {
		t.Fatalf("direct offer with queue error = %v", err)
	}
	select {
	case derr := <-donorDone:
		if !errors.Is(derr, ErrDeclined) {
			t.Fatalf("donor direct offer error = %v", derr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("donor did not return")
	}
}
