package transfer

import (
	"encoding/json"
	"net/netip"
)

// Seed reach values: who can connect to this PC, judged by the addresses it
// announces. A public address is a chance to connect, not proof.
const (
	SeedReachPublic  = "public"
	SeedReachHome    = "home"
	SeedReachBlocked = "blocked" // home only: the router is behind another NAT
)

var sharedNAT = netip.MustParsePrefix("100.64.0.0/10") // carrier-grade NAT

// publicAddr reports whether an address is usable from the internet.
func publicAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsGlobalUnicast() && !a.IsPrivate() && !sharedNAT.Contains(a)
}

// withExternalAddr adds the router-opened address to a sidecar ticket. The
// ticket itself lists only the addresses of this PC's network interfaces.
func withExternalAddr(ticket json.RawMessage, external *netip.AddrPort) json.RawMessage {
	if external == nil {
		return ticket
	}
	var t map[string]json.RawMessage
	var addrs []json.RawMessage
	if json.Unmarshal(ticket, &t) != nil || t == nil || json.Unmarshal(t["addrs"], &addrs) != nil {
		return ticket
	}
	added, err := json.Marshal(map[string]string{"Ip": external.String()})
	if err != nil {
		return ticket
	}
	for _, a := range addrs {
		if string(a) == string(added) {
			return ticket
		}
	}
	if t["addrs"], err = json.Marshal(append(addrs, added)); err != nil {
		return ticket
	}
	out, err := json.Marshal(t)
	if err != nil {
		return ticket
	}
	return out
}

// ticketReach reports whether a ticket holds an address usable from the
// internet: a public one, or a connected relay that helps two peers connect.
func ticketReach(ticket json.RawMessage, relayUp bool) string {
	var t struct {
		Addrs []map[string]string `json:"addrs"`
	}
	if json.Unmarshal(ticket, &t) != nil {
		return ""
	}
	for _, a := range t.Addrs {
		if relayUp && a["Relay"] != "" {
			return SeedReachPublic
		}
		if ap, err := netip.ParseAddrPort(a["Ip"]); err == nil && publicAddr(ap.Addr()) {
			return SeedReachPublic
		}
	}
	return SeedReachHome
}

// handleExternalAddr announces every seed again when the router-opened address
// changes, so trackers do not hold the old one until the next interval.
func (s *Service) handleExternalAddr() {
	s.mu.Lock()
	now := s.now()
	for _, st := range s.seeds {
		if st == nil || st.pending {
			continue
		}
		for i := range st.nextAnnounce {
			st.nextAnnounce[i] = now
		}
	}
	s.mu.Unlock()
	if s.sidecar.externalAddr() != nil {
		s.logf("transfer: the router opened a port for sharing")
	} else {
		s.logf("transfer: the router no longer has a port open for sharing")
	}
}
