// qm-mirror: the project's HTTPS mirror backend (06 #12).
//
// Serves upstream model files stored as <sha256> from one read-only
// directory: GET/HEAD /m/<sha256>, with byte ranges. /speed measures a
// connection (speed.go). It binds to loopback;
// A reverse proxy terminates TLS in front of it. Nothing is written, nothing about
// clients is logged (no IPs; only hourly totals).
//
// Limits (so the mirror can never crowd out the other services on the
// box): one total upload cap for all clients, and a cap on concurrent
// requests per client IP (429 + Retry-After beyond it).
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	addr    = flag.String("addr", "127.0.0.1:8080", "listen address")
	dir     = flag.String("dir", "/data", "directory of <sha256> files")
	upMbit  = flag.Float64("up-mbit", 400, "total upload cap, Mbit/s")
	perIP   = flag.Int("per-ip", 16, "max concurrent requests per client IP")
	trusted = flag.String("trusted-proxy", "127.0.0.1", "only this peer may set X-Forwarded-For")
)

var shaRE = regexp.MustCompile(`^/m/([0-9a-f]{64})$`)

// bucket is a shared token bucket: every response body draws from it.
type bucket struct {
	mu     sync.Mutex
	rate   float64 // bytes/s
	tokens float64
	last   time.Time
}

func (b *bucket) take(n int) {
	for {
		b.mu.Lock()
		now := time.Now()
		b.tokens += now.Sub(b.last).Seconds() * b.rate
		if max := b.rate / 4; b.tokens > max { // at most 250 ms burst
			b.tokens = max
		}
		b.last = now
		if b.tokens >= float64(n) {
			b.tokens -= float64(n)
			b.mu.Unlock()
			return
		}
		wait := time.Duration((float64(n) - b.tokens) / b.rate * float64(time.Second))
		b.mu.Unlock()
		time.Sleep(wait)
	}
}

type limitedWriter struct {
	http.ResponseWriter
	b *bucket
}

func (w limitedWriter) Write(p []byte) (int, error) {
	const chunk = 64 << 10
	n := 0
	for len(p) > 0 {
		c := p
		if len(c) > chunk {
			c = c[:chunk]
		}
		w.b.take(len(c))
		k, err := w.ResponseWriter.Write(c)
		n += k
		if err != nil {
			return n, err
		}
		p = p[k:]
	}
	return n, nil
}

type server struct {
	b        *bucket // everything sent
	in       *bucket // speed test uploads received
	mu       sync.Mutex
	inflight map[string]int
	speed    speedMeter
	served   atomic.Int64
	reqs     atomic.Int64
	refused  atomic.Int64
}

func (s *server) clientIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if host == *trusted {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if net.ParseIP(first) != nil {
				return first
			}
		}
	}
	return host
}

// enter counts a request against the address's limit and answers it if there
// are too many. Each true needs a leave.
func (s *server) enter(w http.ResponseWriter, ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight[ip] >= *perIP {
		s.refused.Add(1)
		w.Header().Set("Retry-After", "2")
		http.Error(w, "too many parallel requests", http.StatusTooManyRequests)
		return false
	}
	s.inflight[ip]++
	return true
}

func (s *server) leave(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight[ip]--; s.inflight[ip] == 0 {
		delete(s.inflight, ip)
	}
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path == "/healthz" {
		fmt.Fprintln(w, "ok")
		return
	}
	if r.URL.Path == speedPath {
		s.serveSpeed(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	m := shaRE.FindStringSubmatch(r.URL.Path)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	ip := s.clientIP(r)
	if !s.enter(w, ip) {
		return
	}
	defer s.leave(ip)
	f, err := os.Open(filepath.Join(*dir, m[1]))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	s.reqs.Add(1)
	w.Header().Set("ETag", `"`+m[1]+`"`)
	w.Header().Set("X-Linked-Etag", `"`+m[1]+`"`) // same header the upstream uses for SHA-256
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Content-Type", "application/octet-stream")
	cw := &countingWriter{limitedWriter{w, s.b}, &s.served}
	http.ServeContent(cw, r, "", time.Time{}, f)
}

type countingWriter struct {
	limitedWriter
	n *atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	k, err := c.limitedWriter.Write(p)
	c.n.Add(int64(k))
	return k, err
}

func main() {
	flag.Parse()
	s := &server{
		b:        &bucket{rate: *upMbit * 1e6 / 8, last: time.Now()},
		in:       &bucket{rate: *upMbit * 1e6 / 8, last: time.Now()},
		inflight: map[string]int{},
	}
	go func() {
		for range time.Tick(time.Hour) {
			log.Printf("last hour: %d requests, %.2f GB served, %d refused (per-IP limit)",
				s.reqs.Swap(0), float64(s.served.Swap(0))/1e9, s.refused.Swap(0))
		}
	}()
	srv := &http.Server{
		Addr:              *addr,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	log.Printf("qm-mirror on %s, dir %s, cap %.0f Mbit/s, %d per IP", *addr, *dir, *upMbit, *perIP)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
