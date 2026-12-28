package linkspeed

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// line shares one speed among all requests, like a home connection.
type line struct {
	mu   sync.Mutex
	free time.Time
	bps  float64
}

func (l *line) pass(n int) {
	l.mu.Lock()
	if now := time.Now(); l.free.Before(now) {
		l.free = now
	}
	l.free = l.free.Add(time.Duration(float64(n) / l.bps * float64(time.Second)))
	until := l.free
	l.mu.Unlock()
	time.Sleep(time.Until(until))
}

func speedServer(t *testing.T, upMbit, downMbit float64) *httptest.Server {
	t.Helper()
	up, down := &line{bps: upMbit * 1e6 / 8}, &line{bps: downMbit * 1e6 / 8}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("request over %s", r.Proto)
		}
		buf := make([]byte, 16<<10)
		if r.Method == http.MethodPost {
			for {
				n, err := r.Body.Read(buf)
				up.pass(n)
				if err != nil {
					break
				}
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		n, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
		w.Header().Set("Content-Length", strconv.Itoa(n))
		for n > 0 {
			k := min(n, len(buf))
			down.pass(k)
			if _, err := w.Write(buf[:k]); err != nil {
				return
			}
			n -= k
		}
	}))
	srv.EnableHTTP2 = true // as the real server does
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestMeasureFindsEachDirection(t *testing.T) {
	dir := t.TempDir()
	// HTTP/2 use by the default transport must not carry over.
	if resp, err := http.Get("https://127.0.0.1:1/"); err == nil {
		resp.Body.Close()
	}
	srv := speedServer(t, 20, 80)
	m := New(srv.URL, dir)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	m.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	m.testTime, m.warmUp = 2*time.Second, 400*time.Millisecond
	if up, down := m.Capacity(); up != Assumed || down != Assumed || !m.Due(time.Now()) {
		t.Fatalf("before measuring: %v up, %v down", up, down)
	}
	told := 0
	m.OnChange(func() { told++ })
	r, err := m.Measure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	near := func(got, want float64) bool { return got > want*0.75 && got < want*1.25 }
	if !near(r.UpMbit, 20) || !near(r.DownMbit, 80) {
		t.Fatalf("measured %.1f up and %.1f down, want about 20 and 80", r.UpMbit, r.DownMbit)
	}
	if told != 1 || m.Due(time.Now()) || !m.Due(time.Now().Add(MaxAge)) {
		t.Fatalf("told %d times, due %v", told, m.Due(time.Now()))
	}
	if again, ok := New("", dir).Last(); !ok || again != r {
		t.Fatalf("after a restart: %+v, want %+v", again, r)
	}
}

func TestFailedMeasurementKeepsTheEarlierOne(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	m := New(srv.URL, dir)
	want := Result{UpMbit: 5, DownMbit: 50, MeasuredAt: time.Now().UTC().Truncate(time.Second)}
	m.last = want
	if _, err := m.Measure(context.Background()); err == nil {
		t.Fatal("a server without the speed test gave a result")
	}
	got, _ := m.Last()
	if st := m.Status(); got != want || st.Measuring || !st.Failed || st.UpMbit != 5 {
		t.Fatalf("kept %+v, status %+v", got, st)
	}
}

func TestOnlyOneMeasurementAtATime(t *testing.T) {
	entered, release := make(chan struct{}, streams), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "later", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	m := New(srv.URL, t.TempDir())
	done := make(chan error, 1)
	go func() { _, err := m.Measure(context.Background()); done <- err }()
	<-entered
	if _, err := m.Measure(context.Background()); err != ErrBusy {
		t.Fatalf("second measurement: %v", err)
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("a refused measurement gave a result")
	}
}

func TestDamagedFileIsIgnored(t *testing.T) {
	for _, raw := range []string{"", "{", `{"upMbit":-1,"downMbit":5,"measuredAt":"2026-12-28T00:00:00Z"}`, `{"upMbit":5,"downMbit":5}`} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "link-speed.json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if up, down := New("https://example.test", dir).Capacity(); up != Assumed || down != Assumed {
			t.Errorf("%q gave %v and %v", raw, up, down)
		}
	}
}

func TestRateCountsOnlyTheSharedTime(t *testing.T) {
	const s = time.Second
	chunks := []chunk{
		{0, 1 * s, 900},      // warm-up
		{1 * s, 3 * s, 200},  // 100 a second
		{0, 2 * s, 200},      // half of it is inside
		{2 * s, 6 * s, 1200}, // a quarter of it is inside
	}
	if got := rate(chunks, 1*s, 3*s); got != 300 {
		t.Fatalf("rate = %v, want 300", got)
	}
	if got := rate([]chunk{{0, s / 2, 100}}, 1*s, s/2); got != 200 {
		t.Fatalf("rate of a short test = %v, want 200", got)
	}
}
