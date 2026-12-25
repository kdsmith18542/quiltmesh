package download

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
)

// twoSources downloads a file whose first source answers ranges through first.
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

func TestDownloadStaysWithItsSourceUnderASpeedLimit(t *testing.T) {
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
