package sharednet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
)

const resendSession = "resend-session"

func resendRequest(t *testing.T, relay *Relay, method, role, frame, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, RelayPath, bytes.NewReader([]byte(body)))
	req.Header.Set(HeaderTicket, "ticket")
	req.Header.Set(HeaderSession, resendSession)
	req.Header.Set(HeaderRole, role)
	req.Header.Set(HeaderWaitMs, "0")
	req.Header.Set("Content-Type", "application/octet-stream")
	if frame != "" {
		req.Header.Set(HeaderFrame, frame)
	}
	w := httptest.NewRecorder()
	relay.Handler().ServeHTTP(w, req)
	return w
}

func TestRelayDeliversARepeatedRequestOnce(t *testing.T) {
	relay := NewRelay(RelayConfig{})
	const a, b = "00000000000000aa", "00000000000000bb"
	post := func(frame, body string) {
		t.Helper()
		w := resendRequest(t, relay, http.MethodPost, "donor", frame, body)
		if w.Code != http.StatusAccepted || w.Header().Get(HeaderFrame) != frame {
			t.Fatalf("post %s: %d, echo %q", frame, w.Code, w.Header().Get(HeaderFrame))
		}
	}
	fetch := func(frame, want string) {
		t.Helper()
		w := resendRequest(t, relay, http.MethodGet, "requester", frame, "")
		if got := w.Body.String(); got != want || (want == "") != (w.Code == http.StatusNoContent) {
			t.Fatalf("fetch %s: %d %q, want %q", frame, w.Code, got, want)
		}
	}
	held := func(want int) {
		t.Helper()
		if relay.bytes != want {
			t.Fatalf("relay counts %d bytes, want %d", relay.bytes, want)
		}
	}
	post(a+".0.1", "one")
	post(a+".0.1", "one")
	post(a+".1.1", "two")
	post(a+".0.2", "three")
	post(a+".0.1", "one") // a late copy
	held(11)
	fetch(b+".0.1", "one")
	fetch(b+".0.1", "one")
	fetch(b+".1.1", "two")
	held(11)
	fetch(b+".0.2", "three")
	held(8)
	fetch(b+".0.1", "")
	fetch(b+".0.3", "")
	fetch(b+".1.2", "")
	held(0)
	post(a+".0.3", "four")
	fetch(b+".0.3", "four") // the poll that found nothing, repeated
	for i := range maxInstances {
		fetch(fmt.Sprintf("%016x.0.1", i+1), "")
	}
	held(0) // b was forgotten, and its frame with it
}

func TestRelayFrameHeader(t *testing.T) {
	relay := NewRelay(RelayConfig{})
	const id = "00000000000000aa"
	for _, bad := range []string{"x", id + ".0", id + ".16.1", id + ".0.0", id + ".00.1", id + ".0.-1", id + ".0.99999999999999999999", "AA" + id[2:] + ".0.1"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if w := resendRequest(t, relay, method, "donor", bad, "x"); w.Code != http.StatusBadRequest {
				t.Errorf("%s with %q: %d", method, bad, w.Code)
			}
		}
	}
	w := resendRequest(t, relay, http.MethodPost, "donor", "", "x")
	if w.Code != http.StatusAccepted || w.Header().Get(HeaderFrame) != "" {
		t.Fatalf("a client without the header got %d, echo %q", w.Code, w.Header().Get(HeaderFrame))
	}
	resendRequest(t, relay, http.MethodPost, "donor", "", "y")
	for _, want := range []string{"x", "y"} {
		if got := resendRequest(t, relay, http.MethodGet, "requester", "", "").Body.String(); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	if relay.bytes != 0 {
		t.Fatalf("relay holds %d bytes", relay.bytes)
	}
}

// flaky loses requests before the relay sees them, or their answers, or lets
// them hang; late copies of the ones that hang arrive afterwards.
type flaky struct {
	next http.RoundTripper
	mu   sync.Mutex
	rng  *rand.Rand
	on   atomic.Bool
	lost atomic.Int64
	late sync.WaitGroup
}

func (f *flaky) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	fate := f.rng.Intn(20)
	f.mu.Unlock()
	if !f.on.Load() || fate > 4 {
		return f.next.RoundTrip(r)
	}
	f.lost.Add(1)
	switch fate {
	case 0:
		return nil, errors.New("lost on the way out")
	case 1:
		return &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	case 2:
		<-r.Context().Done()
		if r.GetBody != nil {
			copied := r.Clone(context.Background())
			copied.Body, _ = r.GetBody()
			f.late.Add(1)
			go func() {
				defer f.late.Done()
				time.Sleep(20 * time.Millisecond)
				if resp, err := f.next.RoundTrip(copied); err == nil {
					resp.Body.Close()
				}
			}()
		}
		return nil, r.Context().Err()
	default:
		resp, err := f.next.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if fate == 3 {
			return nil, errors.New("answer lost")
		}
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader([]byte("cut")), brokenReader{}))
		return resp, nil
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("connection broke") }

func resendPair(t *testing.T, handler http.Handler, wrap func(http.RoundTripper) http.RoundTripper) (from, to *Endpoint) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	client := func() *http.Client { return &http.Client{Transport: wrap(srv.Client().Transport)} }
	endpoint := func(role relaywire.Role) *Endpoint {
		e, err := NewEndpoint(EndpointConfig{
			RelayURL: srv.URL, RelayTicket: "ticket", SessionID: resendSession, Role: role,
			HTTP: client(), Wait: 50 * time.Millisecond, Claim: NewClaim(),
		})
		if err != nil {
			t.Fatal(err)
		}
		e.tryTime = 100 * time.Millisecond
		return e
	}
	return endpoint(relaywire.RoleDonor), endpoint(relaywire.RoleRequester)
}

func TestEndpointSurvivesLostRequests(t *testing.T) {
	var wires []*flaky
	from, to := resendPair(t, NewRelay(RelayConfig{}).Handler(), func(next http.RoundTripper) http.RoundTripper {
		f := &flaky{next: next, rng: rand.New(rand.NewSource(int64(len(wires) + 1)))}
		wires = append(wires, f)
		return f
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	exchange := func(i int) {
		t.Helper()
		want := fmt.Sprintf("frame %d", i)
		if err := from.Send(ctx, []byte(want)); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		got, err := to.Recv(ctx)
		if err != nil || string(got) != want {
			t.Fatalf("frame %d: %q, %v", i, got, err)
		}
	}
	exchange(0)
	for _, f := range wires {
		f.on.Store(true)
	}
	for i := 1; i <= 60; i++ {
		exchange(i)
	}

	// Several senders and receivers at once: every frame once, in any order.
	const frames, each = 160, 4
	var wg sync.WaitGroup
	var next atomic.Int64
	got := make(chan string, 2*frames)
	recvCtx, stop := context.WithCancel(ctx)
	defer stop()
	for range each {
		wg.Go(func() {
			for n := next.Add(1); n <= frames; n = next.Add(1) {
				if err := from.Send(ctx, fmt.Appendf(nil, "p%d", n)); err != nil {
					t.Errorf("send: %v", err)
				}
			}
		})
		go func() {
			for {
				raw, err := to.Recv(recvCtx)
				if err != nil {
					return
				}
				got <- string(raw)
			}
		}()
	}
	seen := map[string]bool{}
	for len(seen) < frames {
		select {
		case f := <-got:
			if seen[f] {
				t.Fatalf("%s came twice", f)
			}
			seen[f] = true
		case <-ctx.Done():
			t.Fatalf("%d of %d frames came", len(seen), frames)
		}
	}
	wg.Wait()
	for _, f := range wires {
		f.late.Wait()
		f.on.Store(false)
		if f.lost.Load() == 0 {
			t.Error("nothing was lost")
		}
	}
	select {
	case f := <-got:
		t.Fatalf("%s came after the last one", f)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestCancelledFetchKeepsItsFrame(t *testing.T) {
	var cut atomic.Bool
	from, to := resendPair(t, NewRelay(RelayConfig{}).Handler(), func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := next.RoundTrip(r)
			if err == nil && r.Method == http.MethodGet && resp.StatusCode == http.StatusOK && cut.Load() {
				resp.Body.Close()
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return resp, err
		})
	})
	for _, f := range []string{"one", "two"} {
		if err := from.Send(t.Context(), []byte(f)); err != nil {
			t.Fatal(err)
		}
	}
	cut.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := to.Recv(ctx); err == nil {
		t.Fatal("the cut fetch succeeded")
	}
	cut.Store(false)
	for _, want := range []string{"one", "two"} {
		if got, err := to.Recv(t.Context()); err != nil || string(got) != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
}

func TestOldRelayIsNotSentRepeats(t *testing.T) {
	relay := NewRelay(RelayConfig{}).Handler()
	old := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(HeaderFrame)
		relay.ServeHTTP(w, r)
	})
	var posts, fail atomic.Int64
	from, to := resendPair(t, old, func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := next.RoundTrip(r)
			if r.Method == http.MethodPost {
				posts.Add(1)
				if err == nil && fail.Load() == 1 {
					resp.Body.Close()
					return nil, errors.New("answer lost")
				}
			}
			return resp, err
		})
	})
	if err := from.Send(t.Context(), []byte("one")); err != nil {
		t.Fatal(err)
	}
	if got, err := to.Recv(t.Context()); err != nil || string(got) != "one" {
		t.Fatalf("got %q, %v", got, err)
	}
	fail.Store(1)
	if err := from.Send(t.Context(), []byte("two")); !errors.Is(err, ErrRelayRejected) {
		t.Fatalf("lost post returned %v", err)
	}
	if posts.Load() != 2 {
		t.Fatalf("%d posts, want 2", posts.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A connection that stops carrying anything, without closing, is replaced.
func TestDeadConnectionIsReplaced(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about four seconds")
	}
	srv := httptest.NewUnstartedServer(NewRelay(RelayConfig{}).Handler())
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	var opened, dead atomic.Int64 // connections up to dead carry nothing
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			n := opened.Add(1)
			up, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				c.Close()
				continue
			}
			pipe := func(dst, src net.Conn) {
				defer dst.Close()
				buf := make([]byte, 32<<10)
				for {
					m, err := src.Read(buf)
					if err != nil {
						return
					}
					if n > dead.Load() {
						_, _ = dst.Write(buf[:m])
					}
				}
			}
			go pipe(up, c)
			go pipe(c, up)
		}
	}()
	at, _ := url.Parse(srv.URL)
	at.Host = proxy.Addr().String()
	conf := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	conf.NextProtos = nil
	client := &http.Client{Timeout: 15 * time.Second, Transport: RelayTransport(conf)}
	endpoint := func(role relaywire.Role) *Endpoint {
		e, err := NewEndpoint(EndpointConfig{RelayURL: at.String(), RelayTicket: "ticket", SessionID: resendSession, Role: role, HTTP: client})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	from, to := endpoint(relaywire.RoleDonor), endpoint(relaywire.RoleRequester)
	for i, want := range []string{"before", "after"} {
		if i == 1 {
			dead.Store(opened.Load())
		}
		start := time.Now()
		if err := from.Send(t.Context(), []byte(want)); err != nil {
			t.Fatal(err)
		}
		got, err := to.Recv(t.Context())
		if err != nil || string(got) != want {
			t.Fatalf("got %q, %v", got, err)
		}
		if took := time.Since(start); took > 8*time.Second {
			t.Fatalf("%s took %v", want, took)
		} else {
			t.Logf("%s took %v over %d connections", want, took.Round(time.Millisecond), opened.Load())
		}
	}
}
