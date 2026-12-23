package tracker

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"time"
)

const (
	holdTTL          = 30 * time.Second // chosen donors are not offered to others
	placeTTL         = 15 * time.Second // a place without renewal
	maxWait          = 5 * time.Minute
	chainRetry       = 5 * time.Second
	maxLine          = 20 // places per model
	maxAddressPlaces = 2  // per model
	maxAddressHolds  = 2
	maxTicketGrants  = 2
)

// chainTicket is a requester's place in line or the route it was given.
// Tickets and lines change only under both chainMu and mu, so either is enough
// to read them. Holds are guarded by mu; only a withdrawal ends one without
// chainMu.
type chainTicket struct {
	id, manifest, addr string

	// While in line.
	joined, renewed time.Time
	exclude         []string

	// While holding a route.
	donors    []string
	heldUntil time.Time

	grants int
}

// overdue reports whether a ticket in line has waited too long. It is out of
// the line and kept only to tell its requester so.
func (tk *chainTicket) overdue(now time.Time) bool { return now.Sub(tk.joined) >= maxWait }

// waiting reports whether a ticket in line still counts.
func (tk *chainTicket) waiting(now time.Time) bool {
	return now.Sub(tk.renewed) < placeTTL && !tk.overdue(now)
}

func (t *Tracker) expireTicketsLocked(now time.Time) {
	for man, line := range t.lines {
		line = slices.DeleteFunc(line, func(tk *chainTicket) bool { return !tk.waiting(now) })
		if t.lines[man] = line; len(line) == 0 {
			delete(t.lines, man)
		}
	}
	for _, tk := range t.tickets {
		if tk.donors != nil && !now.Before(tk.heldUntil) || tk.donors == nil && now.Sub(tk.renewed) >= placeTTL {
			t.dropTicketLocked(tk)
		}
	}
}

// dropTicketLocked forgets a ticket with its place or hold. tk may be nil.
func (t *Tracker) dropTicketLocked(tk *chainTicket) {
	if tk == nil {
		return
	}
	t.releaseLocked(tk)
	t.leaveLineLocked(tk)
	delete(t.tickets, tk.id)
}

// releaseLocked ends the ticket's hold.
func (t *Tracker) releaseLocked(tk *chainTicket) {
	for _, id := range tk.donors {
		if t.holds[id] == tk {
			delete(t.holds, id)
		}
	}
	tk.donors = nil
}

func (t *Tracker) leaveLineLocked(tk *chainTicket) {
	line := slices.DeleteFunc(t.lines[tk.manifest], func(o *chainTicket) bool { return o == tk })
	if t.lines[tk.manifest] = line; len(line) == 0 {
		delete(t.lines, tk.manifest)
	}
}

// addTicketLocked returns a new ticket with neither a place nor a hold.
func (t *Tracker) addTicketLocked(man, addr string) *chainTicket {
	var id [16]byte
	_, _ = rand.Read(id[:]) // never fails
	tk := &chainTicket{id: hex.EncodeToString(id[:]), manifest: man, addr: addr}
	t.tickets[tk.id] = tk
	return tk
}

// heldLocked reports whether the donor is held for a requester.
func (t *Tracker) heldLocked(id string, now time.Time) bool {
	tk := t.holds[id]
	return tk != nil && now.Before(tk.heldUntil)
}

// addressHoldsLocked counts the routes an address holds. A route whose donors
// have all withdrawn is not held any more.
func (t *Tracker) addressHoldsLocked(addr string) int {
	held := map[*chainTicket]bool{}
	for _, tk := range t.holds {
		if tk.addr == addr {
			held[tk] = true
		}
	}
	return len(held)
}

// waitingLocked counts the live places in a model's line.
func (t *Tracker) waitingLocked(man string, now time.Time) int {
	n := 0
	for _, tk := range t.lines[man] {
		if tk.waiting(now) {
			n++
		}
	}
	return n
}

// DropExpired forgets tickets, holds and address digests past their time.
// Requests do the same for what they use; calling this regularly covers a
// tracker nobody is asking.
func (t *Tracker) DropExpired() {
	t.chainMu.Lock()
	defer t.chainMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now().UTC()
	t.expireTicketsLocked(now)
	t.newDonors.dropIdle(now)
	t.chainRequests.dropIdle(now)
}
