package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// quietLimit is how long a connection may bring nothing before it is dropped.
	quietLimit = 30 * time.Second
	// A connection slower than slowRate over slowWindow, or a download slower
	// than slowTotal over all its connections, makes the download compare its
	// sources.
	slowWindow = 20 * time.Second
	slowRate   = 512 << 10 // bytes a second
	slowTotal  = 4 << 20   // bytes a second
	// compareEvery is the least time between two comparisons for one file. It
	// doubles each time nothing better is found, up to compareRarely.
	compareEvery  = 2 * time.Minute
	compareRarely = 32 * time.Minute
	// A comparison reads this much from each source, for at most compareTime.
	compareBytes = 4 << 20
	compareTime  = 5 * time.Second
	// Another source or a new connection has to be this much faster than the
	// one in use, and than all workers together, to be worth the change.
	fasterBy = 1.5
)

var (
	errQuiet = errors.New("the connection went quiet")
	errSlow  = errors.New("the download has moved to a faster connection")
)

// sources lists where to fetch the file, the one in use first.
func (r *runState) sources(m *Manager) []string {
	all := m.sourcesFor(r.entry.Manifest.Files[r.fileIdx])
	r.cdnMu.Lock()
	defer r.cdnMu.Unlock()
	if i := slices.Index(all, r.source); i > 0 {
		return append([]string{r.source}, slices.Delete(slices.Clone(all), i, i+1)...)
	}
	return all
}

// client returns the client that ranges are fetched with. Its number changes
// when the download moves to a new connection.
func (m *Manager) client() (*http.Client, int) {
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	return m.downloadHTTP, m.clientNum
}

// newConnection returns a client that shares no connection with the current
// one, or nil if the transport cannot be copied. Over HTTP/2 all workers share
// one connection to a host, so without this a slow one is used to the end.
func (m *Manager) newConnection() *http.Client {
	cur, _ := m.client()
	tr, ok := cur.Transport.(*http.Transport)
	if !ok {
		return nil
	}
	c := *cur
	c.Transport = tr.Clone()
	return &c
}

// getRange requests bytes start to end, both included. Reading the body fails
// when nothing arrives for a while, or when the connection is slow and the
// download has moved to a faster source or connection. The caller resolves the URL again and
// retries after any failure.
func (m *Manager) getRange(ctx context.Context, rs *runState, url string, start, end uint64) (*http.Response, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	client, num := m.client()
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		m.changeSource(ctx, rs, url, num, start, end)
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		m.changeSource(ctx, rs, url, num, start, end)
	}
	rs.pace.open(time.Now(), rs.received.Load())
	resp.Body = &watchedBody{
		ReadCloser: resp.Body, cancel: cancel, quiet: m.quietLimit, window: m.slowWindow, since: time.Now(),
		total: &rs.received, pace: &rs.pace,
		capped: func() bool { return rs.limited(m) },
		change: func() bool { return m.changeSource(ctx, rs, url, num, start, end) },
	}
	return resp, nil
}

// watchedBody is a response body that does not wait for ever.
type watchedBody struct {
	io.ReadCloser
	cancel        context.CancelFunc
	quiet, window time.Duration
	since         time.Time     // start of the window
	got           int64         // bytes in the window
	total         *atomic.Int64 // bytes on all connections
	pace          *totalPace
	closed        bool
	capped        func() bool
	change        func() bool // reports whether the download has moved
}

func (b *watchedBody) Read(p []byte) (int, error) {
	timer := time.AfterFunc(b.quiet, b.cancel)
	n, err := b.ReadCloser.Read(p)
	b.total.Add(int64(n))
	if !timer.Stop() && err != nil {
		b.change()
		return n, errQuiet
	}
	if err != nil {
		return n, err
	}
	b.got += int64(n)
	slow := b.pace.slow(time.Now(), b.total.Load(), b.window)
	took := time.Since(b.since)
	if took >= b.window && float64(b.got) < slowRate*took.Seconds() {
		slow = true
	}
	// The user's own speed limit makes every source slow.
	if slow && !b.capped() && b.change() {
		return n, errSlow
	}
	if slow || took >= b.window {
		b.since, b.got = time.Now(), 0
	}
	return n, nil
}

func (b *watchedBody) Close() error {
	b.cancel()
	if !b.closed {
		b.closed = true
		b.pace.close(time.Now())
	}
	return b.ReadCloser.Close()
}

// totalPace measures a download over all its connections. A range is often
// fetched in less than a window, so the window runs on from one to the next.
// Time with no range open does not count.
type totalPace struct {
	mu          sync.Mutex
	bodies      int
	since, idle time.Time
	before      int64 // bytes at since
}

func (p *totalPace) open(now time.Time, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.since.IsZero() {
		p.since, p.before = now, total
	} else if p.bodies == 0 {
		p.since = p.since.Add(now.Sub(p.idle))
	}
	p.bodies++
}

func (p *totalPace) close(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.bodies--; p.bodies == 0 {
		p.idle = now
	}
}

// slow reports, once a window, whether the download was slower than slowTotal.
func (p *totalPace) slow(now time.Time, total int64, window time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	took := now.Sub(p.since)
	if took < window {
		return false
	}
	slow := float64(total-p.before) < slowTotal*took.Seconds()
	p.since, p.before = now, total
	return slow
}

// changeSource compares the sources of a file, and a new connection to the one
// in use, after trouble with url on connection num. It moves the download if
// one of them is clearly faster and reports whether the download no longer uses
// that url and connection. The second source is contacted only here, so an
// ordinary download stays with the first.
func (m *Manager) changeSource(ctx context.Context, rs *runState, url string, num int, start, end uint64) bool {
	rs.resolveMu.Lock()
	defer rs.resolveMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	if _, now := m.client(); now != num {
		return true // another worker has moved it
	}
	if cur, ok := rs.validURL(m.now()); ok && cur != url {
		return true
	}
	wait := max(compareEvery, rs.compareWait)
	if !rs.comparedAt.IsZero() && time.Since(rs.comparedAt) < wait {
		return false
	}
	defer func() { rs.comparedAt = time.Now() }()
	client, _ := m.client()
	type choice struct {
		client      *http.Client
		url, source string
		speed       float64
	}
	choices := []*choice{{client: client, url: url}}
	fresh := m.newConnection()
	if fresh != nil {
		choices = append(choices, &choice{client: fresh, url: url})
	}
	for _, source := range rs.sources(m)[1:] {
		choices = append(choices, &choice{client: client, source: source})
	}
	// All are measured at once, so that on a busy line each gets the same share.
	before, started := rs.received.Load(), time.Now()
	var wg sync.WaitGroup
	for _, c := range choices {
		wg.Go(func() {
			if c.url == "" {
				tctx, cancel := context.WithTimeout(ctx, compareTime)
				defer cancel()
				u, err := m.resolve(tctx, []string{c.source})
				if err != nil {
					return
				}
				c.url = u
			}
			c.speed = m.speed(ctx, c.client, c.url, start, end)
		})
	}
	wg.Wait()
	used := choices[0].speed
	least := used
	if used > 0 {
		// What the other workers received meanwhile counts for staying.
		least = max(used, float64(rs.received.Load()-before)/time.Since(started).Seconds())
	}
	least *= fasterBy
	var best *choice
	for _, c := range choices[1:] {
		if c.speed > least {
			best, least = c, c.speed
		}
	}
	if fresh != nil && (best == nil || best.client != fresh) {
		fresh.CloseIdleConnections()
	}
	if best == nil {
		rs.compareWait = min(2*wait, compareRarely)
		return false
	}
	rs.compareWait = 0
	if best.client != client {
		m.clientMu.Lock()
		m.downloadHTTP = best.client
		m.clientNum++
		m.clientMu.Unlock()
		return true
	}
	rs.setURL(best.url, m.now())
	rs.cdnMu.Lock()
	rs.source = best.source
	rs.cdnMu.Unlock()
	return true
}

// speed reads the start of the range being fetched and returns bytes a second,
// or 0 if the source gives none. Measuring the range itself, not the start of
// the file, keeps a cached header from making a slow source look fast.
func (m *Manager) speed(ctx context.Context, client *http.Client, url string, start, end uint64) float64 {
	ctx, cancel := context.WithTimeout(ctx, compareTime)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil || end < start {
		return 0
	}
	last := start + min(end-start+1, uint64(compareBytes)) - 1
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, last))
	began := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return 0
	}
	n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, compareBytes))
	return float64(n) / time.Since(began).Seconds()
}
