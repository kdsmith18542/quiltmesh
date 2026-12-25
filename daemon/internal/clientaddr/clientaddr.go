// Package clientaddr tells which client address a request is counted for.
package clientaddr

import (
	"net/http"
	"net/netip"
	"strings"
)

// Addr is the address a request is counted for: an IPv4 address or an
// IPv6 /56, the block a home connection commonly gets.
type Addr struct {
	Key      string
	Loopback bool
}

// FromRequest is the connection's peer or, behind a trusted proxy, the address
// that proxy added last to X-Forwarded-For.
func FromRequest(r *http.Request, trustProxy bool) Addr {
	if trustProxy {
		if headers := r.Header.Values("X-Forwarded-For"); len(headers) > 0 {
			last := headers[len(headers)-1]
			last = last[strings.LastIndexByte(last, ',')+1:]
			if a, ok := Parse(strings.TrimSpace(last)); ok {
				return a
			}
		}
	}
	a, _ := Parse(r.RemoteAddr)
	return a
}

// Parse reads an address with an optional port and zone.
func Parse(s string) (Addr, bool) {
	ip, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"))
	if err != nil {
		ap, err := netip.ParseAddrPort(s)
		if err != nil {
			return Addr{}, false
		}
		ip = ap.Addr()
	}
	ip = ip.WithZone("").Unmap()
	a := Addr{Key: ip.String(), Loopback: ip.IsLoopback()}
	if ip.Is6() {
		a.Key = netip.PrefixFrom(ip, 56).Masked().Addr().String()
	}
	return a, true
}
