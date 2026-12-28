// Package linkspeed measures this PC's connection to the project's server, so
// that a sharing limit in percent is a percent of something real. It moves
// random bytes only, and keeps the two speeds and when they were measured.
package linkspeed

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Assumed stands in for a speed that is not measured, in Mbit/s.
	Assumed = 20.0
	// MaxAge is how long a measurement holds.
	MaxAge = 7 * 24 * time.Hour

	streams = 4
	// Requests start small and grow until one takes about stepTime, so that
	// a slow line is not kept busy for long.
	firstChunk = 64 << 10
	maxChunk   = 8 << 20
	stepTime   = 300 * time.Millisecond
	// A direction ends after testTime or maxBytes, whichever is first.
	testTime = 5 * time.Second
	maxBytes = 100e6
	// warmUp is left out of the result: connections start slowly.
	warmUp = time.Second
	// overtime bounds the requests still under way at the end.
	overtime = 25 * time.Second
	// maxMbit bounds a stored speed.
	maxMbit = 1e6
)

// ErrBusy means that a measurement is under way.
var ErrBusy = errors.New("linkspeed: already measuring")

// Result is one measurement, in Mbit/s.
type Result struct {
	UpMbit     float64   `json:"upMbit"`
	DownMbit   float64   `json:"downMbit"`
	MeasuredAt time.Time `json:"measuredAt"`
}

func (r Result) valid() bool {
	ok := func(v float64) bool { return v > 0 && v <= maxMbit }
	return ok(r.UpMbit) && ok(r.DownMbit) && !r.MeasuredAt.IsZero()
}

// Meter measures and remembers. Create one with New.
type Meter struct {
	url, path string
	client    *http.Client
	testTime  time.Duration
	warmUp    time.Duration

	mu     sync.Mutex
	last   Result
	busy   bool
	failed bool // the latest attempt
	notify func()
}

// New reads the last measurement from dir. base is the server's address; with
// an empty one nothing can be measured.
func New(base, dir string) *Meter {
	m := &Meter{path: filepath.Join(dir, "link-speed.json"), testTime: testTime, warmUp: warmUp}
	if base = strings.TrimRight(strings.TrimSpace(base), "/"); base != "" {
		m.url = base + "/speed"
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	// HTTP/2 would put every stream on one connection.
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	t.ForceAttemptHTTP2 = false
	// The clone may carry an offer of HTTP/2 from the default transport.
	t.TLSNextProto, t.TLSClientConfig = nil, nil
	t.MaxIdleConnsPerHost = streams
	t.DisableCompression = true
	m.client = &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	// A damaged file only costs another measurement.
	if raw, err := os.ReadFile(m.path); err == nil {
		var r Result
		if json.Unmarshal(raw, &r) == nil && r.valid() {
			m.last = r
		}
	}
	return m
}

// OnChange sets what to call after each new measurement.
func (m *Meter) OnChange(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notify = f
}

// Last returns the latest measurement; ok is false if there is none.
func (m *Meter) Last() (r Result, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last, m.last.valid()
}

// Capacity returns the speeds that limits are a percentage of.
func (m *Meter) Capacity() (up, down float64) {
	if r, ok := m.Last(); ok {
		return r.UpMbit, r.DownMbit
	}
	return Assumed, Assumed
}

// Due reports whether there is something to measure at now.
func (m *Meter) Due(now time.Time) bool {
	r, ok := m.Last()
	age := now.Sub(r.MeasuredAt)
	return m.url != "" && (!ok || age >= MaxAge || age < 0)
}

// Measure times both directions, one after the other. If either fails, the
// earlier measurement stays.
func (m *Meter) Measure(ctx context.Context) (Result, error) {
	if m.url == "" {
		return Result{}, errors.New("linkspeed: no server")
	}
	m.mu.Lock()
	if m.busy {
		m.mu.Unlock()
		return Result{}, ErrBusy
	}
	m.busy = true
	m.mu.Unlock()
	return m.measure(ctx)
}

// Start is Measure in the background. Status tells how it went.
func (m *Meter) Start(ctx context.Context) error {
	if m.url == "" {
		return errors.New("linkspeed: no server")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy {
		return ErrBusy
	}
	m.busy = true
	go func() {
		if _, err := m.measure(ctx); err != nil {
			log.Printf("connection speed not measured: %v", err)
		}
	}()
	return nil
}

// Status is what the app shows.
type Status struct {
	// Without a measurement the speeds are the assumed ones.
	UpMbit     float64    `json:"upMbit"`
	DownMbit   float64    `json:"downMbit"`
	MeasuredAt *time.Time `json:"measuredAt,omitempty"`
	Measuring  bool       `json:"measuring"`
	Failed     bool       `json:"failed"`
}

// Status returns the speeds in use and the state of the latest attempt.
func (m *Meter) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Status{UpMbit: Assumed, DownMbit: Assumed, Measuring: m.busy, Failed: m.failed}
	if m.last.valid() {
		at := m.last.MeasuredAt
		s.UpMbit, s.DownMbit, s.MeasuredAt = m.last.UpMbit, m.last.DownMbit, &at
	}
	return s
}

// measure needs busy to be set and clears it.
func (m *Meter) measure(ctx context.Context) (r Result, err error) {
	defer func() {
		m.mu.Lock()
		m.busy, m.failed = false, err != nil
		m.mu.Unlock()
	}()
	defer m.client.CloseIdleConnections()

	down, err := m.time(ctx, m.get)
	if err != nil {
		return Result{}, fmt.Errorf("download speed: %w", err)
	}
	noise := make([]byte, maxChunk)
	if _, err := rand.Read(noise); err != nil {
		return Result{}, err
	}
	up, err := m.time(ctx, func(ctx context.Context, n int) error { return m.post(ctx, noise[:n]) })
	if err != nil {
		return Result{}, fmt.Errorf("upload speed: %w", err)
	}
	r = Result{UpMbit: up, DownMbit: down, MeasuredAt: time.Now().UTC().Truncate(time.Second)}
	if !r.valid() {
		return Result{}, errors.New("linkspeed: no usable result")
	}
	m.mu.Lock()
	m.last = r
	notify := m.notify
	m.mu.Unlock()
	if notify != nil {
		notify()
	}
	return r, m.save(r)
}

// save keeps r for the next start.
func (m *Meter) save(r Result) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

// chunk is one finished request, in time since the start.
type chunk struct {
	from, to time.Duration
	bytes    int
}

// time moves chunks over several connections and returns the speed in Mbit/s.
func (m *Meter) time(ctx context.Context, move func(context.Context, int) error) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, m.testTime+overtime)
	defer cancel()
	start := time.Now()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		chunks []chunk
		moved  atomic.Int64
		end    time.Duration // when the first connection was done
		first  error
	)
	for range streams {
		wg.Go(func() {
			var mine []chunk
			var err error
			// The connections share the bytes, so that they end together: one
			// left alone would speed up and spoil the result.
			for n := firstChunk; time.Since(start) < m.testTime && moved.Add(int64(n)) <= maxBytes; {
				from := time.Since(start)
				if err = move(ctx, n); err != nil {
					break
				}
				to := time.Since(start)
				mine = append(mine, chunk{from, to, n})
				if to-from < stepTime && n < maxChunk {
					n *= 2
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if first == nil {
					first = err
					cancel()
				}
				return
			}
			if len(mine) == 0 {
				return
			}
			chunks = append(chunks, mine...)
			if last := mine[len(mine)-1].to; end == 0 || last < end {
				end = last
			}
		})
	}
	wg.Wait()
	if first != nil {
		return 0, first
	}
	return rate(chunks, m.warmUp, end) * 8 / 1e6, nil
}

// rate returns the bytes a second between from and to, when every connection
// was busy. A chunk that is partly outside counts in proportion.
func rate(chunks []chunk, from, to time.Duration) float64 {
	// A very fast line is done soon after the warm-up, or before it.
	if to < 2*from {
		from = 0
	}
	var total float64
	for _, c := range chunks {
		if in := min(c.to, to) - max(c.from, from); in > 0 {
			total += float64(c.bytes) * float64(in) / float64(c.to-c.from)
		}
	}
	if to <= from {
		return 0
	}
	return total / (to - from).Seconds()
}

func (m *Meter) get(ctx context.Context, n int) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s?bytes=%d", m.url, n), nil)
	if err != nil {
		return err
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	got, err := io.Copy(io.Discard, io.LimitReader(resp.Body, int64(n)+1))
	if err == nil && got != int64(n) {
		err = fmt.Errorf("got %d of %d bytes", got, n)
	}
	return err
}

func (m *Meter) post(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
