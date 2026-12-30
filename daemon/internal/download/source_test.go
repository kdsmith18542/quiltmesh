package download

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
)

func TestSpeedMeasuresTheRangeBeingFetched(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Range")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("some bytes"))
	}))
	t.Cleanup(srv.Close)
	m := &Manager{}
	start, end := uint64(5000), uint64(5000+compareBytes+1000)
	if speed := m.speed(context.Background(), srv.Client(), srv.URL+"/file", start, end); speed <= 0 {
		t.Fatalf("speed = %v, want positive", speed)
	}
	want := fmt.Sprintf("bytes=%d-%d", start, start+compareBytes-1)
	if got != want {
		t.Fatalf("range = %q, want %q", got, want)
	}
}

// twoSources downloads a file whose first source answers ranges through first.
// With a limit, it fetches the file as a slice for Shared mode.
func twoSources(t *testing.T, limit uint64, first func(w http.ResponseWriter, r *http.Request, next http.Handler)) (job Job, second int64) {
	t.Helper()
	data := make([]byte, 360000)
	for i := range data {
		data[i] = byte(i * (i >> 8))
	}
	files := &rangeServer{data: data}
	var other atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slow := strings.HasPrefix(r.URL.Path, "/first")
		r.URL.Path = "/file"
		switch {
		case slow && r.Method == http.MethodGet:
			first(w, r, files)
			return
		case !slow:
			other.Add(1)
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	entry := makeEntry(t, "two", data, []int{len(data) / 2, len(data) - len(data)/2}, srv.URL+"/first")
	entry.Manifest.Files[0].Sources = []string{srv.URL + "/first", srv.URL + "/second"}
	st := mustStore(t)
	m, err := New(Config{Entries: []catalog.Entry{entry}, Store: st, ModelsDir: t.TempDir(),
		Transport: srv.Client().Transport, AllowHost: func(string) bool { return true },
		RateLimit: func() uint64 { return limit }})
	if err != nil {
		t.Fatal(err)
	}
	m.quietLimit, m.slowWindow = 200*time.Millisecond, 100*time.Millisecond
	if limit > 0 {
		if err := m.FetchSliceTiles(t.Context(), "two", filepath.Join(t.TempDir(), "slice"), entry.Manifest.Tiles); err != nil {
			t.Fatal(err)
		}
		return Job{Status: StatusDone}, other.Load()
	}
	if _, err := m.Start("two"); err != nil {
		t.Fatal(err)
	}
	return waitJob(t, m, "two"), other.Load()
}

func TestDownloadLeavesASourceThatGoesQuiet(t *testing.T) {
	job, second := twoSources(t, 0, func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		w.Header().Set("Content-Length", "180000")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("quilt"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	if job.Status != StatusDone || second == 0 {
		t.Fatalf("job %+v, second source asked %d times", job, second)
	}
}

func TestDownloadLeavesASlowSource(t *testing.T) {
	job, second := twoSources(t, 0, trickle)
	if job.Status != StatusDone || second == 0 {
		t.Fatalf("job %+v, second source asked %d times", job, second)
	}
}

// trickle serves the range in small pieces, far below slowRate at first.
func trickle(w http.ResponseWriter, r *http.Request, next http.Handler) {
	rec := httptest.NewRecorder()
	next.ServeHTTP(rec, r)
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	body := rec.Body.Bytes()
	for i := 0; len(body) > 0 && r.Context().Err() == nil; i++ {
		n := min(len(body), 1000)
		if i > 20 {
			n = len(body)
		}
		_, _ = w.Write(body[:n])
		w.(http.Flusher).Flush()
		body = body[n:]
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTotalPaceRunsOnFromRangeToRange(t *testing.T) {
	const window = 20 * time.Second
	start := time.Now()
	// run fetches ranges of 8 s each, with a minute without any in between.
	run := func(rate int64) int {
		p, now, total, slow := &totalPace{}, start, int64(0), 0
		for range 10 {
			p.open(now, total)
			for range 8 {
				now, total = now.Add(time.Second), total+rate
				if p.slow(now, total, window) {
					slow++
				}
			}
			p.close(now)
			now = now.Add(time.Minute)
		}
		return slow
	}
	if n := run(slowTotal * 3 / 4); n != 4 {
		t.Errorf("a slow download was seen %d times in 80 s, want 4", n)
	}
	if n := run(slowTotal * 5 / 4); n != 0 {
		t.Errorf("a good download was called slow %d times", n)
	}
}

// Each connection is fast enough alone, but the download is not.
func TestDownloadLeavesAModeratelySlowSource(t *testing.T) {
	job, second := twoSources(t, 0, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		// 1000 bytes a millisecond on each of the two connections.
		due := time.Now()
		pieces(w, r, next, func() { due = due.Add(time.Millisecond); time.Sleep(time.Until(due)) })
	})
	if job.Status != StatusDone || second == 0 {
		t.Fatalf("job %+v, second source asked %d times", job, second)
	}
}

func TestSliceStaysWithItsSourceUnderASpeedLimit(t *testing.T) {
	job, second := twoSources(t, 1<<30, trickle)
	if job.Status != StatusDone || second != 0 {
		t.Fatalf("job %+v, second source asked %d times", job, second)
	}
}

func TestDownloadStaysWithAGoodSource(t *testing.T) {
	job, second := twoSources(t, 0, func(w http.ResponseWriter, r *http.Request, next http.Handler) { next.ServeHTTP(w, r) })
	if job.Status != StatusDone || second != 0 {
		t.Fatalf("job %+v, second source asked %d times", job, second)
	}
}

func TestDownloadLeavesASourceThatFails(t *testing.T) {
	job, second := twoSources(t, 0, func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	})
	if job.Status != StatusDone || second == 0 {
		t.Fatalf("job %+v, second source asked %d times", job, second)
	}
}

// oneSource downloads a file over HTTP/2 from a single source that answers
// ranges through serve, and returns how often the download changed connection.
func oneSource(t *testing.T, serve func(w http.ResponseWriter, r *http.Request, next http.Handler)) (Job, int) {
	t.Helper()
	data := make([]byte, 360000)
	for i := range data {
		data[i] = byte(i * (i >> 8))
	}
	files := &rangeServer{data: data}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			serve(w, r, files)
			return
		}
		files.ServeHTTP(w, r)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	entry := makeEntry(t, "one", data, []int{len(data) / 2, len(data) - len(data)/2}, srv.URL+"/file")
	m, err := New(Config{Entries: []catalog.Entry{entry}, Store: mustStore(t), ModelsDir: t.TempDir(),
		Transport: srv.Client().Transport, AllowHost: func(string) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	m.quietLimit, m.slowWindow = 5*time.Second, 100*time.Millisecond
	if _, err := m.Start("one"); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, m, "one")
	_, changes := m.client()
	return job, changes
}

func TestDownloadLeavesAStuckConnection(t *testing.T) {
	var mu sync.Mutex
	stuck := ""
	job, changes := oneSource(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		mu.Lock()
		if stuck == "" {
			stuck = r.RemoteAddr
		}
		slow := stuck == r.RemoteAddr
		mu.Unlock()
		if !slow {
			next.ServeHTTP(w, r)
			return
		}
		pieces(w, r, next, func() { time.Sleep(50 * time.Millisecond) })
	})
	if job.Status != StatusDone || changes != 1 {
		t.Fatalf("job %+v after %d changes of connection, want 1", job, changes)
	}
}

func TestDownloadKeepsItsConnectionOnASlowLine(t *testing.T) {
	var line sync.Mutex
	job, changes := oneSource(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		pieces(w, r, next, func() {
			line.Lock()
			time.Sleep(3 * time.Millisecond)
			line.Unlock()
		})
	})
	if job.Status != StatusDone || changes != 0 {
		t.Fatalf("job %+v after %d changes of connection, want 0", job, changes)
	}
}

// pieces serves the range 1000 bytes at a time, calling wait before each.
func pieces(w http.ResponseWriter, r *http.Request, next http.Handler, wait func()) {
	rec := httptest.NewRecorder()
	next.ServeHTTP(rec, r)
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	for body := rec.Body.Bytes(); len(body) > 0 && r.Context().Err() == nil; {
		wait()
		n := min(len(body), 1000)
		_, _ = w.Write(body[:n])
		w.(http.Flusher).Flush()
		body = body[n:]
	}
}
