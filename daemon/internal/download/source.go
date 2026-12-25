package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

const (
	// quietLimit is how long a connection may bring nothing before it is dropped.
	quietLimit = 30 * time.Second
	// A connection slower than slowRate over slowWindow makes the download
	// compare its sources.
	slowWindow = 20 * time.Second
	slowRate   = 256 << 10 // bytes a second
	// compareEvery is the least time between two comparisons for one file.
	compareEvery = 2 * time.Minute
	// A comparison reads this much from each source, for at most compareTime.
	compareBytes = 4 << 20
	compareTime  = 5 * time.Second
	// Another source has to be this much faster to be worth the change.
	fasterBy = 1.5
)

var (
	errQuiet = errors.New("the connection went quiet")
	errSlow  = errors.New("another source is faster")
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

// getRange requests bytes start to end, both included. Reading the body fails
// when nothing arrives for a while, or when the connection is slow and the
// download has moved to a faster source. The caller resolves the URL again and
// retries after any failure.
func (m *Manager) getRange(ctx context.Context, rs *runState, url string, start, end uint64) (*http.Response, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	resp, err := m.downloadHTTP.Do(req)
	if err != nil {
		cancel()
		m.changeSource(ctx, rs, url)
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		m.changeSource(ctx, rs, url)
	}
	resp.Body = &watchedBody{
		ReadCloser: resp.Body, cancel: cancel, quiet: m.quietLimit, window: m.slowWindow, since: time.Now(),
		capped: func() bool { return m.rateLimit != nil && m.rateLimit() > 0 },
		change: func() bool { return m.changeSource(ctx, rs, url) },
	}
	return resp, nil
}

// watchedBody is a response body that does not wait for ever.
type watchedBody struct {
	io.ReadCloser
	cancel        context.CancelFunc
	quiet, window time.Duration
	since         time.Time // start of the window
	got           int64     // bytes in the window
	capped        func() bool
	change        func() bool // reports whether the download has moved
}

func (b *watchedBody) Read(p []byte) (int, error) {
	timer := time.AfterFunc(b.quiet, b.cancel)
	n, err := b.ReadCloser.Read(p)
	if !timer.Stop() && err != nil {
		b.change()
		return n, errQuiet
	}
	if err != nil {
		return n, err
	}
	b.got += int64(n)
	if took := time.Since(b.since); took >= b.window {
		// The user's own speed limit makes every source slow.
		slow := float64(b.got) < slowRate*took.Seconds() && !b.capped()
		if slow && b.change() {
			return n, errSlow
		}
		b.since, b.got = time.Now(), 0
	}
	return n, nil
}

func (b *watchedBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

// changeSource compares the sources of a file after trouble with url, and moves
// the download to another one if that is clearly faster. It reports whether the
// download no longer uses url. The second source is contacted only here, so an
// ordinary download stays with the first.
func (m *Manager) changeSource(ctx context.Context, rs *runState, url string) bool {
	rs.resolveMu.Lock()
	defer rs.resolveMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	if cur, ok := rs.validURL(m.now()); ok && cur != url {
		return true // another worker has moved it
	}
	sources := rs.sources(m)
	if len(sources) < 2 || !rs.comparedAt.IsZero() && time.Since(rs.comparedAt) < compareEvery {
		return false
	}
	defer func() { rs.comparedAt = time.Now() }()
	size := rs.entry.Manifest.Files[rs.fileIdx].Size
	used := m.speed(ctx, url, size)
	best, bestURL, bestSource := used*fasterBy, "", ""
	for _, source := range sources[1:] {
		tctx, cancel := context.WithTimeout(ctx, compareTime)
		u, err := m.resolve(tctx, []string{source})
		cancel()
		if err != nil {
			continue
		}
		if s := m.speed(ctx, u, size); s > best {
			best, bestURL, bestSource = s, u, source
		}
	}
	if bestURL == "" {
		return false
	}
	rs.setURL(bestURL, m.now())
	rs.cdnMu.Lock()
	rs.source = bestSource
	rs.cdnMu.Unlock()
	return true
}

// speed reads the start of the file and returns bytes a second, or 0 if the
// source gives none.
func (m *Manager) speed(ctx context.Context, url string, size uint64) float64 {
	ctx, cancel := context.WithTimeout(ctx, compareTime)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil || size == 0 {
		return 0
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", min(size, compareBytes)-1))
	start := time.Now()
	resp, err := m.downloadHTTP.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return 0
	}
	n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, compareBytes))
	return float64(n) / time.Since(start).Seconds()
}
