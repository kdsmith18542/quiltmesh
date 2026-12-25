package clientaddr

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientAddress(t *testing.T) {
	for _, tc := range []struct {
		name, peer string
		forwarded  []string
		trust      bool
		want       string
		loopback   bool
	}{
		{"peer", "192.0.2.1:80", nil, false, "192.0.2.1", false},
		{"header ignored", "192.0.2.1:80", []string{"10.0.0.1"}, false, "192.0.2.1", false},
		{"header", "127.0.0.1:80", []string{"10.0.0.1"}, true, "10.0.0.1", false},
		{"last entry", "127.0.0.1:80", []string{"127.0.0.1, 10.0.0.1 , 10.0.0.2"}, true, "10.0.0.2", false},
		{"last header", "127.0.0.1:80", []string{"10.0.0.1", "10.0.0.2,10.0.0.3"}, true, "10.0.0.3", false},
		{"missing", "192.0.2.1:80", nil, true, "192.0.2.1", false},
		{"unparseable", "192.0.2.1:80", []string{"10.0.0.1, unknown"}, true, "192.0.2.1", false},
		{"empty entry", "192.0.2.1:80", []string{"10.0.0.1,"}, true, "192.0.2.1", false},
		{"port", "127.0.0.1:80", []string{"10.0.0.1:4711"}, true, "10.0.0.1", false},
		{"IPv6", "[2001:db8:1:2:3:4:5:6]:80", nil, false, "2001:db8:1:2::", false},
		{"IPv6 in brackets", "127.0.0.1:80", []string{"[2001:db8:1:2::9]"}, true, "2001:db8:1:2::", false},
		{"IPv6 with port", "127.0.0.1:80", []string{"[2001:db8:1:2::9]:80"}, true, "2001:db8:1:2::", false},
		{"zone", "[fe80::1%eth0]:80", nil, false, "fe80::", false},
		{"mapped", "[::ffff:192.0.2.1]:80", nil, false, "192.0.2.1", false},
		{"loopback", "127.0.0.9:80", nil, false, "127.0.0.9", true},
		{"IPv6 loopback", "[::1]:80", nil, false, "::", true},
		{"mapped loopback", "[::ffff:127.0.0.1]:80", nil, false, "127.0.0.1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.peer
			for _, v := range tc.forwarded {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := FromRequest(r, tc.trust); got != (Addr{tc.want, tc.loopback}) {
				t.Fatalf("got %+v", got)
			}
		})
	}
}
