package main

import (
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

// The speed test lets the app measure a home connection, so that a sharing
// limit in percent means something. GET /speed?bytes=N answers with N random
// bytes and POST /speed reads a body and drops it. Nothing is kept or logged.
const (
	speedPath = "/speed"
	// maxSpeedBytes is the most one request may move.
	maxSpeedBytes = 16 << 20
	// speedBudget is what one address may move each way in speedPeriod.
	speedBudget = 512 << 20
	speedPeriod = time.Hour
	// speedTimeout bounds one request.
	speedTimeout = time.Minute
	// maxSpeedClients bounds the addresses remembered in one period.
	maxSpeedClients = 100_000
)

// speedNoise is random, so that nothing on the way can compress it.
var speedNoise = func() []byte {
	b := make([]byte, 1<<20)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}()

// speedMeter counts what each address moved in the current period.
type speedMeter struct {
	since time.Time
	used  map[string]*[2]int64
}

// speedKey is the address, or for IPv6 its /64: a home has that many.
func speedKey(ip string) string {
	p := net.ParseIP(ip)
	if p == nil || p.To4() != nil {
		return ip
	}
	return p.Mask(net.CIDRMask(64, 128)).String()
}

// admitSpeed books n bytes in direction dir (0 down, 1 up).
func (s *server) admitSpeed(ip string, dir int, n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.speed.used == nil || now.Sub(s.speed.since) >= speedPeriod {
		s.speed = speedMeter{since: now, used: map[string]*[2]int64{}}
	}
	key := speedKey(ip)
	u := s.speed.used[key]
	if u == nil {
		if len(s.speed.used) >= maxSpeedClients {
			return false
		}
		u = new([2]int64)
		s.speed.used[key] = u
	}
	if u[dir]+n > speedBudget {
		return false
	}
	u[dir] += n
	return true
}

func (s *server) serveSpeed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	dir, n := 0, r.ContentLength
	switch r.Method {
	case http.MethodGet:
		var err error
		if n, err = strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64); err != nil {
			n = -1
		}
	case http.MethodPost:
		dir = 1
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if n <= 0 || n > maxSpeedBytes {
		http.Error(w, "bad size", http.StatusBadRequest)
		return
	}
	ip := s.clientIP(r)
	if !s.enter(w, ip) {
		return
	}
	defer s.leave(ip)
	if !s.admitSpeed(ip, dir, n) {
		s.refused.Add(1)
		w.Header().Set("Retry-After", strconv.Itoa(int(speedPeriod.Seconds())))
		http.Error(w, "speed test limit reached", http.StatusTooManyRequests)
		return
	}
	s.reqs.Add(1)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(speedTimeout))
	_ = rc.SetWriteDeadline(time.Now().Add(speedTimeout))
	if dir == 1 {
		// The next request on this connection sets its own deadline.
		defer rc.SetReadDeadline(time.Time{})
		if got, err := io.Copy(io.Discard, limitedReader{r.Body, s.in}); err != nil || got != n {
			http.Error(w, "short body", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	defer rc.SetReadDeadline(time.Time{})
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	cw := &countingWriter{limitedWriter{w, s.b}, &s.served}
	for n > 0 {
		k, err := cw.Write(speedNoise[:min(n, int64(len(speedNoise)))])
		if err != nil {
			return
		}
		n -= int64(k)
	}
}

// limitedReader draws what it reads from a bucket.
type limitedReader struct {
	r io.Reader
	b *bucket
}

func (l limitedReader) Read(p []byte) (int, error) {
	if len(p) > 64<<10 {
		p = p[:64<<10]
	}
	n, err := l.r.Read(p)
	if n > 0 {
		l.b.take(n)
	}
	return n, err
}
