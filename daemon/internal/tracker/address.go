package tracker

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const (
	allowanceIdle = 20 * time.Minute // an address is forgotten after this
	maxAllowances = 1 << 14          // addresses remembered per table

	newDonorBurst     = 16
	newDonorRate      = 1.0 / 60 // per second
	chainRequestBurst = 30
	chainRequestRate  = 1.0 // per second; two waiting tickets use 0.4
)

// clientAddr is the address a request is counted for: an IPv4 address or an
// IPv6 /64.
type clientAddr struct {
	key      string
	loopback bool
}

// requestAddr is the connection's peer or, behind a trusted proxy, the address
// that proxy added last to X-Forwarded-For.
func requestAddr(r *http.Request, trustProxy bool) clientAddr {
	if trustProxy {
		if headers := r.Header.Values("X-Forwarded-For"); len(headers) > 0 {
			last := headers[len(headers)-1]
			last = last[strings.LastIndexByte(last, ',')+1:]
			if a, ok := parseAddr(strings.TrimSpace(last)); ok {
				return a
			}
		}
	}
	a, _ := parseAddr(r.RemoteAddr)
	return a
}

// parseAddr reads an address with an optional port and zone.
func parseAddr(s string) (clientAddr, bool) {
	ip, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"))
	if err != nil {
		ap, err := netip.ParseAddrPort(s)
		if err != nil {
			return clientAddr{}, false
		}
		ip = ap.Addr()
	}
	ip = ip.WithZone("").Unmap()
	a := clientAddr{key: ip.String(), loopback: ip.IsLoopback()}
	if ip.Is6() {
		a.key = netip.PrefixFrom(ip, 64).Masked().Addr().String()
	}
	return a, true
}

// SetTrustProxy sets whether client addresses come from X-Forwarded-For. Only
// a tracker reached through a proxy that sets the header may trust it.
func (t *Tracker) SetTrustProxy(trust bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.trustProxy = trust
}

func (t *Tracker) trustsProxy() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.trustProxy
}

func (t *Tracker) clientAddr(r *http.Request) clientAddr {
	return requestAddr(r, t.trustsProxy())
}

// allowance limits how often each address may do something. It keeps no
// address, only a digest under a random key. When it is full it forgets the
// address idle longest, so a new address is never refused for lack of room.
type allowance struct {
	rate, burst float64
	max         int
	key         [sha256.Size]byte
	entries     map[[sha256.Size]byte]*list.Element
	idle        *list.List // of *allowanceEntry, longest idle first
}

type allowanceEntry struct {
	digest [sha256.Size]byte
	bucket rateBucket
}

func newAllowance(rate, burst float64) *allowance {
	a := &allowance{
		rate: rate, burst: burst, max: maxAllowances,
		entries: map[[sha256.Size]byte]*list.Element{}, idle: list.New(),
	}
	_, _ = rand.Read(a.key[:]) // never fails
	return a
}

func (a *allowance) digest(addr string) (sum [sha256.Size]byte) {
	mac := hmac.New(sha256.New, a.key[:])
	mac.Write([]byte(addr))
	mac.Sum(sum[:0])
	return sum
}

// allow spends one token of addr and reports whether it had one.
func (a *allowance) allow(addr string, now time.Time) bool {
	a.dropIdle(now)
	digest := a.digest(addr)
	el := a.entries[digest]
	if el == nil {
		if len(a.entries) >= a.max {
			a.drop(a.idle.Front())
		}
		el = a.idle.PushBack(&allowanceEntry{digest, rateBucket{tokens: a.burst, last: now}})
		a.entries[digest] = el
	}
	a.idle.MoveToBack(el)
	b := &el.Value.(*allowanceEntry).bucket
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(a.burst, b.tokens+elapsed*a.rate)
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// dropIdle forgets the addresses idle for allowanceIdle.
func (a *allowance) dropIdle(now time.Time) {
	for el := a.idle.Front(); el != nil; el = a.idle.Front() {
		if now.Sub(el.Value.(*allowanceEntry).bucket.last) < allowanceIdle {
			return
		}
		a.drop(el)
	}
}

func (a *allowance) drop(el *list.Element) {
	a.idle.Remove(el)
	delete(a.entries, el.Value.(*allowanceEntry).digest)
}
