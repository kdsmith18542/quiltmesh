package sharednet

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
)

// Session IDs and tickets are listed publicly, so anyone can answer on a
// donor's session. The requester must notice before it sends anything.
func TestRequesterRefusesAnyoneButItsDonor(t *testing.T) {
	_, strangerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	intro := func(session string, sign ed25519.PrivateKey) *relaywire.Introduce {
		kp, err := relaywire.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		in, err := relaywire.NewIntroduce(session, netTicket, kp, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if sign != nil {
			if err := in.Sign(sign); err != nil {
				t.Fatal(err)
			}
		}
		return in
	}
	swapped := intro("session-imposter-3", peerKey)
	swapped.PublicKey = intro("session-imposter-3", nil).PublicKey
	for i, c := range []struct {
		name  string
		intro *relaywire.Introduce
		ok    bool
	}{
		{"unsigned", intro("session-imposter-0", nil), false},
		{"signed by someone else", intro("session-imposter-1", strangerKey), false},
		{"signed for another session", intro("session-imposter-9", peerKey), false},
		{"the donor's signature on another key", swapped, false},
		{"the donor", intro("session-imposter-4", peerKey), true},
	} {
		relay := NewRelay(RelayConfig{MaxWait: 20 * time.Millisecond})
		ts := httptest.NewTLSServer(relay.Handler())
		session := "session-imposter-" + strconv.Itoa(i)
		other, err := NewEndpoint(EndpointConfig{RelayURL: ts.URL, RelayTicket: netTicket, SessionID: session,
			Role: relaywire.RoleDonor, HTTP: ts.Client()})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := relaywire.EncodeIntroduce(c.intro)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := other.Send(ctx, raw); err != nil {
			t.Fatal(err)
		}
		peer, err := OpenPeer(ctx, PeerConfig{RelayURL: ts.URL, RelayTicket: netTicket, SessionID: session,
			Role: relaywire.RoleRequester, Mode: sharedflow.ModeWhole, HTTP: ts.Client(),
			PeerID: requesterSide(relaywire.RoleRequester)})
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrPeerRejected)) {
			t.Errorf("%s: %v", c.name, err)
		}
		if peer != nil {
			peer.Close()
		}
		cancel()
		ts.Close()
		relay.Close()
	}
}

func TestPeersMustProveOrCheckTheDonor(t *testing.T) {
	for _, role := range []relaywire.Role{relaywire.RoleRequester, relaywire.RoleDonor} {
		_, err := OpenPeer(context.Background(), PeerConfig{RelayURL: "https://relay.example", RelayTicket: netTicket,
			SessionID: "session-unproven", Role: role, Mode: sharedflow.ModeWhole})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: %v", role, err)
		}
	}
}

func TestRelayLimitsEachAddress(t *testing.T) {
	now := time.Now()
	relay := NewRelay(RelayConfig{Now: func() time.Time { return now }, TTL: time.Hour, MaxSessions: 5,
		MaxAddressSessions: 3, MaxAddressBytes: 100, MaxBytes: 150, TrustProxy: true})
	defer relay.Close()
	post := func(addr, session string, size int) int {
		r := httptest.NewRequest(http.MethodPost, RelayPath, bytes.NewReader(make([]byte, size)))
		r.Header.Set("Content-Type", "application/octet-stream")
		r.Header.Set("X-Forwarded-For", "203.0.113.99, "+addr) // only the last is the proxy's
		r.Header.Set(HeaderTicket, netTicket)
		r.Header.Set(HeaderSession, "session-"+session)
		r.Header.Set(HeaderRole, "donor")
		w := httptest.NewRecorder()
		relay.Handler().ServeHTTP(w, r)
		return w.Code
	}
	expect := func(what string, got, want int) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: HTTP %d, want %d", what, got, want)
		}
	}
	const full = http.StatusServiceUnavailable
	for i := range 3 {
		expect("within the limit", post("198.51.100.1", "greedy-"+strconv.Itoa(i), 10), http.StatusAccepted)
	}
	expect("a fourth session", post("198.51.100.1", "greedy-3", 10), full)
	expect("an open session", post("198.51.100.1", "greedy-0", 10), http.StatusAccepted)
	expect("too many bytes", post("198.51.100.1", "greedy-0", 70), http.StatusTooManyRequests)
	expect("someone else", post("198.51.100.2", "other-0", 60), http.StatusAccepted)
	expect("too many bytes in all", post("198.51.100.2", "other-0", 60), http.StatusTooManyRequests)
	expect("IPv6", post("2001:db8::1", "six-0", 1), http.StatusAccepted)

	// Sessions nobody has touched for a while make room; live ones do not.
	now = now.Add(abandonedAfter / 2)
	expect("a live session", post("198.51.100.1", "greedy-0", 1), http.StatusAccepted)
	now = now.Add(abandonedAfter/2 + time.Second)
	expect("in place of an abandoned one", post("198.51.100.1", "greedy-3", 1), http.StatusAccepted)
	expect("in place of the other", post("198.51.100.1", "greedy-4", 1), http.StatusAccepted)
	expect("only live ones left", post("198.51.100.1", "greedy-5", 1), full)
	if got := relay.Sessions(); got != 5 {
		t.Fatalf("%d sessions, want 5", got)
	}

	now = now.Add(2 * time.Hour)
	expect("after expiry", post("198.51.100.3", "new-0", 7), http.StatusAccepted)
	if relay.bytes != 7 || len(relay.usage) != 1 {
		t.Fatalf("still counting %d bytes and %d addresses", relay.bytes, len(relay.usage))
	}
}

func TestFullRelayIsShared(t *testing.T) {
	now := time.Now()
	relay := NewRelay(RelayConfig{Now: func() time.Time { now = now.Add(time.Millisecond); return now },
		TTL: time.Hour, MaxSessions: 40, MaxAddressSessions: 8, MaxBytes: 4000, TrustProxy: true})
	defer relay.Close()
	post := func(addr, session string, size int) int {
		r := httptest.NewRequest(http.MethodPost, RelayPath, bytes.NewReader(make([]byte, size)))
		r.Header.Set("Content-Type", "application/octet-stream")
		r.Header.Set("X-Forwarded-For", addr)
		r.Header.Set(HeaderTicket, netTicket)
		r.Header.Set(HeaderSession, "session-"+session)
		r.Header.Set(HeaderRole, "donor")
		w := httptest.NewRecorder()
		relay.Handler().ServeHTTP(w, r)
		return w.Code
	}
	open := func(session string) bool { return relay.boxes[mailboxKey(netTicket, "session-"+session)] != nil }
	// Ten addresses, two of them in one IPv6 /56, fill every place.
	flood := func(size int) {
		for i := range 10 {
			addr := "198.51.100." + strconv.Itoa(i)
			if i >= 8 {
				addr = "2001:db8:0:" + strconv.Itoa(i) + "::1"
			}
			for n := range 8 {
				post(addr, "flood-"+strconv.Itoa(i)+"-"+strconv.Itoa(n), size)
			}
		}
	}
	flood(1)
	if got := relay.Sessions(); got != 40 {
		t.Fatalf("%d sessions, want 40", got)
	}
	if len(relay.usage) != 9 {
		t.Fatalf("%d addresses, want 9", len(relay.usage))
	}
	for i := range 3 {
		if code := post("192.0.2.1", "visitor-"+strconv.Itoa(i), 1); code != http.StatusAccepted {
			t.Fatalf("visitor's session %d: HTTP %d", i, code)
		}
	}
	for range 5 {
		flood(1)
	}
	for i := range 3 {
		if !open("visitor-" + strconv.Itoa(i)) {
			t.Fatalf("the flood took the visitor's session %d", i)
		}
	}
	if !open("flood-0-0") {
		t.Fatal("an address lost its oldest session")
	}

	// The same for the bytes that waiting frames take.
	flood(400)
	if code := post("192.0.2.1", "visitor-0", 100); code != http.StatusAccepted {
		t.Fatalf("visitor's frame: HTTP %d", code)
	}
	flood(400)
	if !open("visitor-0") || relay.bytes > 4000 {
		t.Fatalf("visitor kept: %v, %d bytes", open("visitor-0"), relay.bytes)
	}
	sum := 0
	for _, box := range relay.boxes {
		sum += box.bytes
	}
	if sum != relay.bytes {
		t.Fatalf("counted %d bytes, hold %d", relay.bytes, sum)
	}
}

func TestFullRelayOneSessionEachStillAdmitsANewAddress(t *testing.T) {
	now := time.Now()
	relay := NewRelay(RelayConfig{Now: func() time.Time { now = now.Add(time.Millisecond); return now },
		TTL: time.Hour, MaxSessions: 20, MaxAddressSessions: 8, MaxBytes: 1 << 20, TrustProxy: true})
	defer relay.Close()
	post := func(addr, session string) int {
		r := httptest.NewRequest(http.MethodPost, RelayPath, bytes.NewReader([]byte{1}))
		r.Header.Set("Content-Type", "application/octet-stream")
		r.Header.Set("X-Forwarded-For", addr)
		r.Header.Set(HeaderTicket, netTicket)
		r.Header.Set(HeaderSession, "session-"+session)
		r.Header.Set(HeaderRole, "donor")
		w := httptest.NewRecorder()
		relay.Handler().ServeHTTP(w, r)
		return w.Code
	}
	const full = http.StatusServiceUnavailable
	for i := range 20 {
		addr := "198.51.100." + strconv.Itoa(i+1)
		if code := post(addr, "flood-"+strconv.Itoa(i)); code != http.StatusAccepted {
			t.Fatalf("flood session %d: HTTP %d", i, code)
		}
	}
	if len(relay.usage) != 20 {
		t.Fatalf("%d addresses, want 20", len(relay.usage))
	}
	// Every address holds exactly one session. A new address still gets one
	// by replacing another one-session holder, but nobody can hold two.
	if code := post("203.0.113.5", "visitor-0"); code != http.StatusAccepted {
		t.Fatalf("new address: HTTP %d", code)
	}
	if code := post("203.0.113.5", "visitor-1"); code != full {
		t.Fatalf("second session for new address: HTTP %d", code)
	}
	if code := post("203.0.113.6", "visitor-2"); code != http.StatusAccepted {
		t.Fatalf("next new address: HTTP %d", code)
	}
	if got := relay.Sessions(); got != 20 {
		t.Fatalf("%d sessions, want 20", got)
	}
}

func TestEqualAddressesDoNotEndEachOthersSessions(t *testing.T) {
	relay := NewRelay(RelayConfig{TTL: time.Hour, MaxSessions: 3, MaxAddressSessions: 8, TrustProxy: true})
	defer relay.Close()
	open := func(addr, session string) int {
		r := httptest.NewRequest(http.MethodPost, RelayPath, bytes.NewReader([]byte{1}))
		r.Header.Set("Content-Type", "application/octet-stream")
		r.Header.Set("X-Forwarded-For", addr)
		r.Header.Set(HeaderTicket, netTicket)
		r.Header.Set(HeaderSession, "session-"+session)
		r.Header.Set(HeaderRole, "donor")
		w := httptest.NewRecorder()
		relay.Handler().ServeHTTP(w, r)
		return w.Code
	}
	for _, s := range [][2]string{{"192.0.2.1", "one-a"}, {"192.0.2.1", "one-b"}, {"192.0.2.2", "two-a"}} {
		if code := open(s[0], s[1]); code != http.StatusAccepted {
			t.Fatalf("%s: HTTP %d", s[1], code)
		}
	}
	// One more would only swap which address holds two.
	if code := open("192.0.2.2", "two-b"); code != http.StatusServiceUnavailable {
		t.Fatalf("second session taken from an address with two: HTTP %d", code)
	}
}
