package sharednet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
)

// HeaderFrame numbers a request as <instance>.<lane>.<number>, so that one
// that failed on the way can be repeated and its frame still arrives once. A
// relay that knows it repeats it in the answer. See docs/design/relay-resend.md.
const HeaderFrame = "X-QM-Frame"

const (
	maxLanes     = 16 // for each direction of one endpoint
	maxInstances = 4  // endpoints remembered for each side of a session

	// tryTime is what the first try of a request gets besides the time its
	// frame takes at slowestLink bytes a second. Each further try gets twice
	// as much as the one before.
	tryTime     = 3 * time.Second
	slowestLink = 64 << 10
	// resendFor is how long a request is repeated. A requester does not wait
	// longer than this for a reply that has gone silent.
	resendFor = 10 * time.Second
)

var laneRE = regexp.MustCompile(`^([0-9a-f]{16})\.(1[0-5]|[0-9])\.([1-9][0-9]{0,18})$`)

// laneAt is a parsed HeaderFrame. The zero value stands for a request without.
type laneAt struct {
	instance string
	lane     int
	number   uint64
}

func (a laneAt) String() string {
	return a.instance + "." + strconv.Itoa(a.lane) + "." + strconv.FormatUint(a.number, 10)
}

func (a laneAt) echo(w http.ResponseWriter) {
	if a.instance != "" {
		w.Header().Set(HeaderFrame, a.String())
	}
}

func parseLane(r *http.Request) (laneAt, bool) {
	raw := r.Header.Get(HeaderFrame)
	if raw == "" {
		return laneAt{}, true
	}
	m := laneRE.FindStringSubmatch(raw)
	if m == nil {
		return laneAt{}, false
	}
	lane, _ := strconv.Atoi(m[2])
	number, err := strconv.ParseUint(m[3], 10, 64)
	return laneAt{m[1], lane, number}, err == nil
}

// laneSet is what the relay remembers of one side's requests, oldest endpoint
// first.
type laneSet struct {
	instances []*instanceLanes
}

type instanceLanes struct {
	id    string
	posts [maxLanes]uint64 // the last number stored
	polls [maxLanes]pollLane
}

type pollLane struct {
	number uint64
	held   []byte // handed out under number, until a higher one arrives
}

// post is the last number stored on the lane of at, or nil without a lane.
func (l *instanceLanes) post(at laneAt) *uint64 {
	if l == nil {
		return nil
	}
	return &l.posts[at.lane]
}

// lanesLocked returns the lanes of the endpoint that sent at, or nil if it
// does not number its requests.
func (b *mailbox) lanesLocked(r *Relay, role relaywire.Role, at laneAt) *instanceLanes {
	if at.instance == "" {
		return nil
	}
	set := b.lanes[role]
	if set == nil {
		if b.lanes == nil {
			b.lanes = map[relaywire.Role]*laneSet{}
		}
		set = &laneSet{}
		b.lanes[role] = set
	}
	for _, l := range set.instances {
		if l.id == at.instance {
			return l
		}
	}
	if len(set.instances) == maxInstances {
		for i := range set.instances[0].polls {
			r.countLocked(b, -len(set.instances[0].polls[i].held))
		}
		set.instances = append(set.instances[:0:0], set.instances[1:]...)
	}
	l := &instanceLanes{id: at.instance}
	set.instances = append(set.instances, l)
	return l
}

// fetchLocked returns the frame for a poll, or nil if there is none yet. A
// stale poll is one its sender has already given up on.
func (r *Relay) fetchLocked(box *mailbox, role relaywire.Role, at laneAt) (frame []byte, stale bool) {
	lanes := box.lanesLocked(r, role, at)
	if lanes == nil {
		frame, _ = r.popLocked(box, role)
		return frame, false
	}
	lane := &lanes.polls[at.lane]
	if at.number < lane.number {
		return nil, true
	}
	if at.number > lane.number {
		r.countLocked(box, -len(lane.held))
		*lane = pollLane{number: at.number}
	}
	if lane.held == nil {
		if frame, ok := r.popLocked(box, role); ok {
			lane.held = frame
			r.countLocked(box, len(frame))
		}
	}
	return lane.held, false
}

func newInstance() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}

// laneClient hands out an endpoint's lanes for one direction. The lowest free
// lane goes first, so that a single caller stays on one and gets back what a
// request it gave up on had taken.
type laneClient struct {
	mu   sync.Mutex
	used [maxLanes]bool
	done [maxLanes]uint64
	free chan struct{} // closed when a lane is released
}

func (c *laneClient) take(ctx context.Context) (lane int, number uint64, err error) {
	for {
		c.mu.Lock()
		for i := range c.used {
			if !c.used[i] {
				c.used[i] = true
				number := c.done[i] + 1
				c.mu.Unlock()
				return i, number, nil
			}
		}
		if c.free == nil {
			c.free = make(chan struct{})
		}
		free := c.free
		c.mu.Unlock()
		select {
		case <-free:
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		}
	}
}

// release frees a lane. finished says that its number is used up.
func (c *laneClient) release(lane int, finished bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.used[lane] = false
	if finished {
		c.done[lane]++
	}
	if c.free != nil {
		close(c.free)
		c.free = nil
	}
}

// lostError is a request that may or may not have reached the relay. It does not
// unwrap to its cause: a try that ran out of time is not a cancelled caller.
type lostError struct{ err error }

func (e *lostError) Error() string { return fmt.Sprintf("%v: %v", ErrRelayRejected, e.err) }
func (e *lostError) Unwrap() error { return ErrRelayRejected }

// attempt ends one try of a request when its time is up.
type attempt struct {
	timer *time.Timer
	until time.Time
}

func (a *attempt) add(d time.Duration) {
	a.until = a.until.Add(d)
	a.timer.Reset(time.Until(a.until))
}

// allow adds the time n bytes take on a slow link.
func (a *attempt) allow(n int) {
	a.add(time.Duration(n) * time.Second / slowestLink)
}

// do makes one request. An answer from a proxy that lost the relay counts as a
// lost request.
func (e *Endpoint) do(req *http.Request) (*http.Response, error) {
	resp, err := e.http.Do(req)
	if err != nil {
		return nil, &lostError{err}
	}
	if resp.Header.Get(HeaderFrame) != "" {
		e.resends.Store(true)
	} else if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
		resp.Body.Close()
		return nil, &lostError{fmt.Errorf("HTTP %d", resp.StatusCode)}
	}
	return resp, nil
}

// repeat runs one request, again if it was lost and the relay can tell a
// repeat from a new one.
func (e *Endpoint) repeat(ctx context.Context, request func(context.Context, *attempt) error) error {
	giveUp := time.Now().Add(resendFor)
	limit := e.tryTime
	for {
		if !e.resends.Load() {
			limit = time.Minute // the client's own limit comes first
		} else {
			limit = min(limit, time.Until(giveUp))
		}
		tryCtx, cancel := context.WithCancel(ctx)
		try := &attempt{timer: time.AfterFunc(limit, cancel), until: time.Now().Add(limit)}
		began := time.Now()
		err := request(tryCtx, try)
		try.timer.Stop()
		cancel()
		var lost *lostError
		if !errors.As(err, &lost) {
			return err
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %v", ErrRelayRejected, ctx.Err())
		}
		if !e.resends.Load() || time.Until(giveUp) < e.tryTime/12 {
			return err
		}
		// A connection that is refused at once is not tried in a tight loop.
		if err := sleep(ctx, e.tryTime/12-time.Since(began)); err != nil {
			return fmt.Errorf("%w: %v", ErrRelayRejected, err)
		}
		limit *= 2
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
