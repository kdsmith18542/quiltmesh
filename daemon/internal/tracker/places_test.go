package tracker

import "testing"

// A donor that serves a chat and has room for another lists a new session.
func TestNewSessionEndsTheHold(t *testing.T) {
	c := newLineTest(t)
	keys := c.route()
	c.askRoute("10.0.0.1", "")
	next := c.askPlace(1, "10.0.0.2", "").Ticket
	// Renewing the session that was given away frees nobody.
	c.relist(keys)
	c.askPlace(2, "10.0.0.3", "")
	hint := func(start, end uint32) RouteHint {
		h := c.hint(start, end)
		h.SessionID, h.RelayTicket, h.QueuePosition = "session-donor-next", "relay-ticket-next-0123456789", 1
		return h
	}
	for i, r := range [][2]uint32{{0, 18}, {18, 36}} {
		if err := c.announce(keys[i], hint(r[0], r[1])); err != nil {
			t.Fatal(err)
		}
	}
	resp := c.askRoute("10.0.0.2", next)
	if resp.Stages[0].Announce.Hint.SessionID != "session-donor-next" {
		t.Fatalf("route %+v", resp)
	}
}
