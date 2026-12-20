package sharednode

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

const (
	DefaultQueueMaxEntries       = 32
	DefaultQueueMaxPerSession    = 4
	DefaultQueueMaxActive        = 1
	DefaultQueueMaxWait          = 30 * time.Second
	DefaultQueueReadyTimeout     = 5 * time.Second
	DefaultQueueEstimatedService = time.Second
	DefaultQueuePollInterval     = 50 * time.Millisecond
	MaxQueueEntries              = 1024
	MaxQueueActive               = 64
	MaxQueueWindow               = 24 * time.Hour
	MaxQueueWaitLimit            = 10 * time.Minute
	MaxQueueReadyTimeout         = 10 * time.Minute
	MaxQueueEstimatedService     = 60 * time.Second
	MaxQueuePollInterval         = 5 * time.Second
)

var (
	ErrQueueInvalid  = errors.New("sharednode: invalid queue request")
	ErrQueueFull     = errors.New("sharednode: donor queue full")
	ErrQueueExpired  = errors.New("sharednode: queue entry expired")
	ErrQueueUnknown  = errors.New("sharednode: queue entry unknown")
	ErrQueuePriority = errors.New("sharednode: queue priority proof rejected")
)

// PriorityVerifier validates an optional bounded priority proof (for example
// a future blind-token verifier) and returns its non-negative priority rank.
// A missing proof never blocks free admission; invalid supplied proofs fail
// closed when a verifier is configured.
type PriorityVerifier func(proof []byte) (rank uint64, ok bool)

// QueueConfig configures one bounded per-donor queue and admission limiter.
type QueueConfig struct {
	MaxEntries       int
	MaxPerSession    int
	MaxActive        int
	RateLimit        int
	RateWindow       time.Duration
	MaxWait          time.Duration
	ReadyTimeout     time.Duration
	EstimatedService time.Duration
	PollInterval     time.Duration
	PriorityVerifier PriorityVerifier
	Now              func() time.Time
}

// QueueStatus is the metadata sent in queue_pos and used by tests/drivers.
type QueueStatus struct {
	Position  uint64
	ETAMs     uint64
	ExpiresMs uint64
	Ready     bool
}

// QueueStats is a metadata-only snapshot of queue occupancy.
type QueueStats struct {
	Total  int
	Queued int
	Ready  int
	Active int
	Grants int
}

type queueTicketState uint8

const (
	queueQueued queueTicketState = iota
	queueReady
	queueActive
	queueRemoved
)

// QueueTicket represents one bounded queue entry. Drivers hold it between
// AwaitOffer and Release; accessors are metadata-only.
type QueueTicket struct {
	ctrl      *QueueController
	key       string
	req       string
	session   string
	manifest  string
	stage     string
	priority  uint64
	maxTokens uint64
	seq       uint64
	deadline  time.Time
	state     queueTicketState
	readyAt   time.Time
}

func (t *QueueTicket) RequestID() string { return t.req }
func (t *QueueTicket) Session() string   { return t.session }
func (t *QueueTicket) Manifest() string  { return t.manifest }
func (t *QueueTicket) Stage() string     { return t.stage }

// QueueRequest is the optional requester-side queue handshake request.
type QueueRequest struct {
	PriorityProof []byte
	MaxTokens     uint64
}

// QueueController enforces a bounded FIFO/fairness queue with optional
// priority ranks and a sliding-window donor admission rate limit. It contains
// no prompt/tensor content and keys fairness by ephemeral queue session + req.
type QueueController struct {
	mu           sync.Mutex
	cfg          QueueConfig
	entries      map[string]*QueueTicket
	seq          uint64
	grantCounter uint64
	lastGrant    map[string]uint64
	grants       []time.Time
	queued       int
	ready        int
	active       int
}

// NewQueueController validates cfg and returns an empty queue controller.
func NewQueueController(cfg QueueConfig) (*QueueController, error) {
	if cfg.MaxEntries == 0 {
		cfg.MaxEntries = DefaultQueueMaxEntries
	}
	if cfg.MaxEntries < 1 || cfg.MaxEntries > MaxQueueEntries {
		return nil, ErrInvalidConfig
	}
	if cfg.MaxPerSession == 0 {
		cfg.MaxPerSession = DefaultQueueMaxPerSession
		if cfg.MaxPerSession > cfg.MaxEntries {
			cfg.MaxPerSession = cfg.MaxEntries
		}
	}
	if cfg.MaxPerSession < 1 || cfg.MaxPerSession > cfg.MaxEntries {
		return nil, ErrInvalidConfig
	}
	if cfg.MaxActive == 0 {
		cfg.MaxActive = DefaultQueueMaxActive
	}
	if cfg.MaxActive < 1 || cfg.MaxActive > MaxQueueActive {
		return nil, ErrInvalidConfig
	}
	if cfg.RateLimit < 0 || cfg.RateWindow < 0 || cfg.RateWindow > MaxQueueWindow {
		return nil, ErrInvalidConfig
	}
	if cfg.RateLimit > 0 {
		if cfg.RateLimit > 1<<20 {
			return nil, ErrInvalidConfig
		}
		if cfg.RateWindow == 0 {
			cfg.RateWindow = 10 * time.Second
		}
		if cfg.RateWindow < time.Millisecond || cfg.RateWindow > MaxQueueWindow {
			return nil, ErrInvalidConfig
		}
	}
	if cfg.MaxWait == 0 {
		cfg.MaxWait = DefaultQueueMaxWait
	}
	if cfg.MaxWait < time.Millisecond || cfg.MaxWait > MaxQueueWaitLimit {
		return nil, ErrInvalidConfig
	}
	if cfg.ReadyTimeout == 0 {
		cfg.ReadyTimeout = DefaultQueueReadyTimeout
	}
	if cfg.ReadyTimeout < time.Millisecond || cfg.ReadyTimeout > MaxQueueReadyTimeout {
		return nil, ErrInvalidConfig
	}
	if cfg.EstimatedService == 0 {
		cfg.EstimatedService = DefaultQueueEstimatedService
	}
	if cfg.EstimatedService < time.Millisecond || cfg.EstimatedService > MaxQueueEstimatedService {
		return nil, ErrInvalidConfig
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = DefaultQueuePollInterval
	}
	if cfg.PollInterval < time.Millisecond || cfg.PollInterval > MaxQueuePollInterval {
		return nil, ErrInvalidConfig
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &QueueController{
		cfg: cfg, entries: map[string]*QueueTicket{}, lastGrant: map[string]uint64{},
	}, nil
}

func (q *QueueController) now() time.Time {
	if q == nil || q.cfg.Now == nil {
		return time.Now().UTC()
	}
	return q.cfg.Now().UTC()
}

// Join enqueues a validated queue_join request. Queue entries expire at their
// bounded deadline; capacity, per-session and priority-proof failures fail
// closed without mutating the queue.
func (q *QueueController) Join(msg *sharedproto.Message) (*QueueTicket, QueueStatus, error) {
	if q == nil || msg == nil || msg.Type != sharedproto.TypeQueueJoin {
		return nil, QueueStatus{}, ErrQueueInvalid
	}
	if err := sharedproto.Validate(msg); err != nil {
		return nil, QueueStatus{}, ErrQueueInvalid
	}
	rank := uint64(0)
	if q.cfg.PriorityVerifier != nil && len(msg.PriorityProof) > 0 {
		var ok bool
		rank, ok = q.cfg.PriorityVerifier(msg.PriorityProof)
		if !ok {
			return nil, QueueStatus{}, ErrQueuePriority
		}
	}
	now := q.now()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.refreshLocked(now)
	key := msg.Session + "\x00" + msg.Req
	if _, exists := q.entries[key]; exists {
		return nil, QueueStatus{}, ErrQueueInvalid
	}
	if len(q.entries) >= q.cfg.MaxEntries {
		return nil, QueueStatus{}, ErrQueueFull
	}
	sessionCount := 0
	for _, t := range q.entries {
		if t.session == msg.Session {
			sessionCount++
		}
	}
	if sessionCount >= q.cfg.MaxPerSession {
		return nil, QueueStatus{}, ErrQueueFull
	}
	ttl := time.Duration(msg.DeadlineMs) * time.Millisecond
	if ttl > q.cfg.MaxWait {
		ttl = q.cfg.MaxWait
	}
	deadline := now.Add(ttl)
	if !deadline.After(now) {
		return nil, QueueStatus{}, ErrQueueExpired
	}
	q.seq++
	ticket := &QueueTicket{
		ctrl: q, key: key, req: msg.Req, session: msg.Session, manifest: msg.Man, stage: msg.Stage,
		priority: rank, maxTokens: msg.MaxTokens, seq: q.seq, deadline: deadline, state: queueQueued,
	}
	q.entries[key] = ticket
	q.queued++
	q.refreshLocked(now)
	status, err := q.statusLocked(ticket, now)
	if err != nil {
		return nil, QueueStatus{}, err
	}
	return ticket, status, nil
}

func (q *QueueController) removeLocked(t *QueueTicket) {
	if q.entries[t.key] != t {
		return
	}
	switch t.state {
	case queueQueued:
		q.queued--
	case queueReady:
		q.ready--
	case queueActive:
		q.active--
	}
	t.state = queueRemoved
	delete(q.entries, t.key)
	t.ctrl = nil
}

func (q *QueueController) pruneExpiredLocked(now time.Time) {
	for _, t := range q.entries {
		expired := !t.deadline.After(now)
		if !expired && t.state == queueReady && !t.readyAt.Add(q.cfg.ReadyTimeout).After(now) {
			expired = true
		}
		if expired {
			q.removeLocked(t)
		}
	}
}

func (q *QueueController) pruneGrantsLocked(now time.Time) {
	if q.cfg.RateLimit <= 0 {
		q.grants = nil
		return
	}
	cutoff := now.Add(-q.cfg.RateWindow)
	i := 0
	for i < len(q.grants) && !q.grants[i].After(cutoff) {
		i++
	}
	if i > 0 {
		q.grants = append([]time.Time(nil), q.grants[i:]...)
	}
}

func (q *QueueController) rateWaitLocked(now time.Time) time.Duration {
	if q.cfg.RateLimit <= 0 {
		return 0
	}
	q.pruneGrantsLocked(now)
	if len(q.grants) < q.cfg.RateLimit {
		return 0
	}
	wait := q.grants[0].Add(q.cfg.RateWindow).Sub(now)
	if wait < 0 {
		return 0
	}
	return wait
}

func (q *QueueController) betterLocked(a, b *QueueTicket) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	la, lb := q.lastGrant[a.session], q.lastGrant[b.session]
	if la != lb {
		return la < lb
	}
	if a.seq != b.seq {
		return a.seq < b.seq
	}
	return a.key < b.key
}

func (q *QueueController) pickLocked() *QueueTicket {
	var best *QueueTicket
	for _, t := range q.entries {
		if t.state != queueQueued {
			continue
		}
		if best == nil || q.betterLocked(t, best) {
			best = t
		}
	}
	return best
}

func (q *QueueController) refreshLocked(now time.Time) {
	q.pruneExpiredLocked(now)
	q.pruneGrantsLocked(now)
	for q.active+q.ready < q.cfg.MaxActive {
		if q.cfg.RateLimit > 0 && len(q.grants) >= q.cfg.RateLimit {
			break
		}
		best := q.pickLocked()
		if best == nil {
			break
		}
		best.state = queueReady
		best.readyAt = now
		q.queued--
		q.ready++
		if q.cfg.RateLimit > 0 {
			q.grants = append(q.grants, now)
		}
		q.grantCounter++
		q.lastGrant[best.session] = q.grantCounter
	}
}

func (q *QueueController) statusLocked(t *QueueTicket, now time.Time) (QueueStatus, error) {
	if t == nil || t.ctrl != q || q.entries[t.key] != t || t.state == queueRemoved {
		return QueueStatus{}, ErrQueueExpired
	}
	expires := t.deadline.Sub(now)
	if t.state == queueReady {
		readyExpires := t.readyAt.Add(q.cfg.ReadyTimeout).Sub(now)
		if readyExpires < expires {
			expires = readyExpires
		}
	}
	if expires <= 0 {
		q.removeLocked(t)
		return QueueStatus{}, ErrQueueExpired
	}
	expiresMs := uint64((expires + time.Millisecond - 1) / time.Millisecond)
	if expiresMs == 0 {
		expiresMs = 1
	}
	if t.state == queueReady || t.state == queueActive {
		return QueueStatus{Position: 0, ETAMs: 0, ExpiresMs: expiresMs, Ready: true}, nil
	}
	position := uint64(1)
	for _, other := range q.entries {
		if other.state == queueQueued && q.betterLocked(other, t) {
			position++
		}
	}
	eta := time.Duration(position) * q.cfg.EstimatedService
	if rateWait := q.rateWaitLocked(now); rateWait > eta {
		eta = rateWait
	}
	if eta < time.Millisecond {
		eta = time.Millisecond
	}
	etaMs := uint64((eta + time.Millisecond - 1) / time.Millisecond)
	return QueueStatus{Position: position, ETAMs: etaMs, ExpiresMs: expiresMs}, nil
}

// Status refreshes scheduling/expiry and returns the current ticket status.
func (q *QueueController) Status(t *QueueTicket) (QueueStatus, error) {
	if q == nil || t == nil || t.ctrl != q {
		return QueueStatus{}, ErrQueueUnknown
	}
	now := q.now()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.entries[t.key] != t || t.state == queueRemoved {
		return QueueStatus{}, ErrQueueExpired
	}
	q.refreshLocked(now)
	return q.statusLocked(t, now)
}

// Acquire converts a ready reservation into the active slot. Callers must call
// Release when the admitted request completes.
func (q *QueueController) Acquire(t *QueueTicket) bool {
	if q == nil || t == nil || t.ctrl != q {
		return false
	}
	now := q.now()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.entries[t.key] != t || t.state == queueRemoved {
		return false
	}
	q.refreshLocked(now)
	if q.entries[t.key] != t || t.state != queueReady {
		return false
	}
	t.state = queueActive
	q.ready--
	q.active++
	return true
}

// Release frees an active (or abandoned ready) ticket and advances the queue.
func (q *QueueController) Release(t *QueueTicket) {
	if q == nil || t == nil {
		return
	}
	now := q.now()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.entries[t.key] != t {
		return
	}
	q.removeLocked(t)
	q.refreshLocked(now)
}

// Leave removes a queued/ready entry; active entries must Release instead.
func (q *QueueController) Leave(t *QueueTicket) bool {
	if q == nil || t == nil {
		return false
	}
	now := q.now()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.entries[t.key] != t || t.state == queueActive || t.state == queueRemoved {
		return false
	}
	q.removeLocked(t)
	q.refreshLocked(now)
	return true
}

// Stats returns a metadata-only queue occupancy snapshot.
func (q *QueueController) Stats() QueueStats {
	if q == nil {
		return QueueStats{}
	}
	now := q.now()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.refreshLocked(now)
	return QueueStats{
		Total: len(q.entries), Queued: q.queued, Ready: q.ready, Active: q.active, Grants: len(q.grants),
	}
}

type queueRecvResult struct {
	msg *sharedproto.Message
	err error
}

// awaitQueuedOffer handles bounded queue_join/queue_pos/queue_leave handshakes
// before a donor receives its offer. It enforces queue/manifest/stage binding,
// priority/fairness ordering, rate limits and ready reservations. On success
// the returned ticket is active and the caller must Release it. The offer and
// decline types name the session kind: gen_offer/gen_decline (whole),
// stage_offer/stage_decline (pipeline) or embed_offer/gen_decline (embedding).
func awaitQueuedOffer(ctx context.Context, link Link, q *QueueController, mode sharedflow.Mode,
	offerType, declineType sharedproto.Type, manifest, stage string) (*sharedproto.Message, *QueueTicket, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if q == nil || link == nil {
		return nil, nil, ErrInvalidConfig
	}
	expectedDecline := declineType
	recvCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	recvCh := make(chan queueRecvResult, 1)
	startRecv := func() {
		go func() {
			msg, err := link.RecvMessage(recvCtx)
			recvCh <- queueRecvResult{msg: msg, err: err}
		}()
	}
	startRecv()
	ticker := time.NewTicker(q.cfg.PollInterval)
	defer ticker.Stop()
	var ticket *QueueTicket
	var lastStatus QueueStatus
	haveStatus := false
	acquired := false
	defer func() {
		if ticket != nil && !acquired {
			q.Leave(ticket)
		}
	}()
	sendStatus := func(status QueueStatus) error {
		return link.SendMessage(ctx, &sharedproto.Message{
			Type: sharedproto.TypeQueuePos, Req: ticket.req, Position: status.Position,
			ETAMs: status.ETAMs, ExpiresMs: status.ExpiresMs,
		})
	}
	for {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-ticker.C:
			if ticket == nil {
				continue
			}
			status, err := q.Status(ticket)
			if err != nil {
				return nil, nil, err
			}
			if !haveStatus || status != lastStatus {
				if err := sendStatus(status); err != nil {
					return nil, nil, err
				}
				lastStatus, haveStatus = status, true
			}
		case res := <-recvCh:
			if res.err != nil {
				return nil, nil, fmt.Errorf("%w: receive queue/offer message: %v", ErrProtocol, res.err)
			}
			msg := res.msg
			switch msg.Type {
			case sharedproto.TypeQueueJoin:
				if ticket != nil {
					return nil, nil, fmt.Errorf("%w: duplicate queue_join", ErrProtocol)
				}
				if manifest != "" && msg.Man != manifest {
					return nil, nil, ErrDeclined
				}
				if mode == sharedflow.ModePipeline {
					if stage != "" && msg.Stage != stage {
						return nil, nil, ErrDeclined
					}
				} else if msg.Stage != "" && msg.Stage != "model" {
					return nil, nil, ErrDeclined
				}
				t, status, err := q.Join(msg)
				if err != nil {
					if errors.Is(err, ErrQueuePriority) {
						return nil, nil, fmt.Errorf("%w: bad_proof", ErrDeclined)
					}
					return nil, nil, fmt.Errorf("%w: queue rejected: %v", ErrDeclined, err)
				}
				ticket = t
				lastStatus, haveStatus = status, true
				if err := sendStatus(status); err != nil {
					return nil, nil, err
				}
				startRecv()
			case sharedproto.TypeQueueLeave:
				if ticket == nil || msg.Req != ticket.req {
					return nil, nil, fmt.Errorf("%w: invalid queue_leave", ErrProtocol)
				}
				q.Leave(ticket)
				ticket = nil
				haveStatus = false
				startRecv()
			case offerType:
				if ticket == nil {
					_ = link.SendMessage(ctx, &sharedproto.Message{
						Type: expectedDecline, Reason: string(sharedproto.ErrCodeBusy),
					})
					return nil, nil, fmt.Errorf("%w: %s", ErrDeclined, sharedproto.ErrCodeBusy)
				}
				if msg.Req != ticket.req || (manifest != "" && msg.Man != manifest) ||
					!stageMatchesOffer(mode, msg.Stage, stage) {
					_ = link.SendMessage(ctx, &sharedproto.Message{
						Type: expectedDecline, Reason: string(sharedproto.ErrCodeBusy),
					})
					return nil, nil, fmt.Errorf("%w: offer does not match queue entry", ErrDeclined)
				}
				if !q.Acquire(ticket) {
					_ = link.SendMessage(ctx, &sharedproto.Message{
						Type: expectedDecline, Reason: string(sharedproto.ErrCodeBusy),
					})
					return nil, nil, fmt.Errorf("%w: queue reservation expired", ErrDeclined)
				}
				acquired = true
				return msg, ticket, nil
			default:
				return nil, nil, fmt.Errorf("%w: expected queue message or offer, got %s", ErrProtocol, msg.Type)
			}
		}
	}
}

// waitInQueue sends queue_join and waits for the donor's queue_pos position 0
// reservation before the caller sends its offer. Context cancellation leaves
// the queue best-effort when a queue entry was created.
func waitInQueue(ctx context.Context, link Link, manifest, stage, reqID, session string,
	maxTokens, deadlineMs uint64, qr *QueueRequest) (err error) {
	if qr == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if maxTokens == 0 {
		maxTokens = 1
	}
	if maxTokens > sharedproto.MaxTokensPerFrame {
		return ErrInvalidConfig
	}
	if deadlineMs == 0 || deadlineMs > sharedproto.MaxDeadlineMs {
		return ErrInvalidConfig
	}
	join := &sharedproto.Message{
		Type: sharedproto.TypeQueueJoin, Man: manifest, Req: reqID, Stage: stage,
		DeadlineMs: deadlineMs, MaxTokens: maxTokens, Session: session,
		PriorityProof: append([]byte(nil), qr.PriorityProof...),
	}
	if err := link.SendMessage(ctx, join); err != nil {
		return fmt.Errorf("%w: send queue_join: %v", ErrProtocol, err)
	}
	joined := true
	ready := false
	defer func() {
		if joined && !ready {
			leaveCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_ = link.SendMessage(leaveCtx, &sharedproto.Message{Type: sharedproto.TypeQueueLeave, Req: reqID})
			cancel()
		}
	}()
	for {
		msg, rerr := link.RecvMessage(ctx)
		if rerr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: receive queue_pos: %v", ErrProtocol, rerr)
		}
		switch msg.Type {
		case sharedproto.TypeQueuePos:
			if msg.Req != reqID {
				return fmt.Errorf("%w: queue position request mismatch", ErrProtocol)
			}
			if msg.Position == 0 {
				ready = true
				return nil
			}
		case sharedproto.TypeStageError, sharedproto.TypeGenError:
			return fmt.Errorf("%w: %s", ErrProtocol, msg.Code)
		default:
			return fmt.Errorf("%w: unexpected queue response %s", ErrProtocol, msg.Type)
		}
	}
}

// stageMatchesOffer reports whether an offer's stage matches the queue/donor
// binding (whole-model offers use empty or "model" stage).
func stageMatchesOffer(mode sharedflow.Mode, msgStage, stage string) bool {
	if mode == sharedflow.ModePipeline {
		return stage == "" || msgStage == stage
	}
	return msgStage == "" || msgStage == "model"
}
