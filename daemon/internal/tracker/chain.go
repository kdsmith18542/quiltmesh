package tracker

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

const (
	maxChainExclude = 16
	// chainPlanTries bounds planning again when a chosen donor left meanwhile.
	chainPlanTries = 3

	reasonFull    = "full"
	reasonNoRoute = "no_route"
)

// ChainStage is one donor's signed announcement and the layers it is to run.
type ChainStage struct {
	Announce   RouteAnnounceRequest `json:"announce"`
	LayerStart uint32               `json:"layer_start"`
	LayerEnd   uint32               `json:"layer_end"`
}

// ChainResponse is returned by GET /v0/chain: a route held for the requester,
// a place in line, or the reason there is neither.
type ChainResponse struct {
	Stages       []ChainStage `json:"stages,omitempty"`
	Ticket       string       `json:"ticket,omitempty"`
	Position     int          `json:"position,omitempty"`
	RetrySeconds int          `json:"retry_seconds,omitempty"`
	Reason       string       `json:"reason,omitempty"` // "full" or "no_route"
	Needed       int          `json:"needed,omitempty"`
}

// chainAsk is a checked request to /v0/chain.
type chainAsk struct {
	manifest, ticket string
	exclude          []string
	addr             string
}

func parseChainAsk(r *http.Request) (chainAsk, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return chainAsk{}, errors.New("bad query")
	}
	ask := chainAsk{manifest: q.Get("man"), ticket: q.Get("ticket")}
	if !routeManRE.MatchString(ask.manifest) {
		return chainAsk{}, errors.New("bad manifest digest")
	}
	if len(q["exclude"]) > 1 {
		return chainAsk{}, errors.New("bad excluded donors")
	}
	if list := q.Get("exclude"); list != "" {
		if strings.Count(list, ",") >= maxChainExclude {
			return chainAsk{}, errors.New("too many excluded donors")
		}
		ask.exclude = strings.Split(list, ",")
		if slices.ContainsFunc(ask.exclude, func(id string) bool { return !canonicalNodeID(id) }) {
			return chainAsk{}, errors.New("bad excluded donors")
		}
	}
	return ask, nil
}

// canonicalNodeID reports whether id is the one spelling NodeID gives a key.
func canonicalNodeID(id string) bool {
	pub, err := identity.ParseNodeID(id)
	return err == nil && identity.NodeID(pub) == id
}

// chainRequest counts a request against its address and checks it. It answers
// the request itself when ok is false.
func (t *Tracker) chainRequest(w http.ResponseWriter, r *http.Request) (ask chainAsk, ok bool) {
	addr := t.clientAddr(r).key
	t.mu.Lock()
	ok = t.chainRequests.allow(addr, t.now().UTC())
	t.mu.Unlock()
	if !ok {
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusTooManyRequests, "chain rate limit exceeded")
		return ask, false
	}
	ask, err := parseChainAsk(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return ask, false
	}
	ask.addr = addr
	return ask, true
}

func (t *Tracker) handleChain(w http.ResponseWriter, r *http.Request) {
	ask, ok := t.chainRequest(w, r)
	if !ok {
		return
	}
	models := t.enabledChainModels()
	i := slices.IndexFunc(models, func(m chainplan.Model) bool { return m.Manifest == ask.manifest })
	if i < 0 {
		writeError(w, http.StatusBadRequest, "not a shared model")
		return
	}

	// One route at a time, so that no two requesters are given the same donor.
	// Planning runs without t.mu.
	t.chainMu.Lock()
	if r.Context().Err() != nil {
		t.chainMu.Unlock()
		return // gone; a place or hold would be wasted
	}
	resp := t.proposeChain(models[i], ask)
	t.chainMu.Unlock() // before writing, which a slow reader can delay
	writeJSON(w, http.StatusOK, resp)
}

func (t *Tracker) handleLeaveChain(w http.ResponseWriter, r *http.Request) {
	ask, ok := t.chainRequest(w, r)
	if !ok {
		return
	}
	t.chainMu.Lock()
	t.mu.Lock()
	if tk := t.tickets[ask.ticket]; tk != nil && tk.manifest == ask.manifest {
		t.dropTicketLocked(tk)
	}
	t.mu.Unlock()
	t.chainMu.Unlock()
	writeJSON(w, http.StatusOK, struct{}{})
}

// proposeChain answers a request for a route. It needs chainMu.
func (t *Tracker) proposeChain(m chainplan.Model, ask chainAsk) ChainResponse {
	t.mu.Lock()
	now := t.now().UTC()
	t.expireTicketsLocked(now)
	line := t.lines[m.Manifest]
	ahead := line
	tk := t.tickets[ask.ticket]
	if tk != nil && (tk.manifest != m.Manifest || tk.grants >= maxTicketGrants) {
		tk = nil
	}
	full := false
	switch {
	case tk == nil:
		full = len(line) >= maxLine
	case tk.donors != nil:
		// A retry had its turn: it is planned before the line.
		t.releaseLocked(tk)
		ahead = nil
	case tk.overdue(now):
		full = true
	default:
		tk.renewed, tk.exclude = now, ask.exclude
		ahead = line[:slices.Index(line, tk)]
	}
	if full {
		t.dropTicketLocked(tk)
	}
	t.mu.Unlock()
	if full {
		return ChainResponse{Reason: reasonFull}
	}

	for range chainPlanTries {
		donors := t.modelDonors(m.Manifest)
		stages := planInLine(m.Layers, donors, ahead, ask.exclude)
		if stages != nil {
			if resp, ok := t.grantChain(tk, ask, stages); ok {
				return resp
			}
			continue
		}
		if needed := missingDonors(m, donors, ask.exclude); needed > 0 {
			t.mu.Lock()
			t.dropTicketLocked(tk)
			t.mu.Unlock()
			return ChainResponse{Reason: reasonNoRoute, Needed: needed}
		}
		break
	}
	return t.waitInLine(tk, ask)
}

// modelDonors returns the donors that hold layers of a model.
func (t *Tracker) modelDonors(man string) []chainDonor {
	t.mu.Lock()
	donors := t.chainDonorsLocked(t.now().UTC())
	t.mu.Unlock()
	return slices.DeleteFunc(donors, func(d chainDonor) bool { return d.run.Manifest != man })
}

func (d chainDonor) planned() chainplan.Donor {
	return chainplan.Donor{ID: d.id, RelayURL: d.relayURL, Start: d.run.Start, End: d.run.End, Maintainer: d.maintainer}
}

// free reports whether the donor can be offered now.
func (d chainDonor) free() bool { return d.state == donorHelping && !d.held }

// planInLine plans a route over the free donors after setting one aside for
// each ticket ahead that they can serve. It returns nil when none remains.
func planInLine(layers int, donors []chainDonor, ahead []*chainTicket, exclude []string) []chainplan.Stage {
	var free []chainplan.Donor
	for _, d := range donors {
		if d.free() {
			free = append(free, d.planned())
		}
	}
	// next is the best route over all of free.
	next, ok := chainplan.Route(layers, free)
	without := func(exclude []string) []chainplan.Stage {
		left := withoutDonors(free, exclude)
		if len(left) == len(free) {
			return next
		}
		stages, _ := chainplan.Route(layers, left)
		return stages
	}
	for _, tk := range ahead {
		if !ok {
			return nil
		}
		if stages := without(tk.exclude); stages != nil {
			free = withoutDonors(free, stageDonors(stages))
			next, ok = chainplan.Route(layers, free)
		}
	}
	if !ok {
		return nil
	}
	return without(exclude)
}

func withoutDonors(donors []chainplan.Donor, ids []string) []chainplan.Donor {
	if len(ids) == 0 {
		return donors
	}
	out := make([]chainplan.Donor, 0, len(donors))
	for _, d := range donors {
		if !slices.Contains(ids, d.ID) {
			out = append(out, d)
		}
	}
	return out
}

func stageDonors(stages []chainplan.Stage) []string {
	ids := make([]string, len(stages))
	for i, s := range stages {
		ids[i] = s.DonorID
	}
	return ids
}

// missingDonors returns 0 when helping, busy and held donors together have a
// route, and otherwise an estimate, at least 1, of the donors still needed.
func missingDonors(m chainplan.Model, donors []chainDonor, exclude []string) int {
	var all []chainplan.Donor
	var held []chainplan.Coverage
	for _, d := range donors {
		if !slices.Contains(exclude, d.id) {
			all = append(all, d.planned())
			held = append(held, chainplan.Coverage{Run: d.run, Volunteer: !d.maintainer})
		}
	}
	if _, ok := chainplan.Route(m.Layers, all); ok {
		return 0
	}
	return max(1, chainplan.Needed(m, held))
}

// grantChain holds the donors of stages for the ticket, or for a new one when
// tk is nil. ok is false when a donor has changed since the route was planned.
func (t *Tracker) grantChain(tk *chainTicket, ask chainAsk, stages []chainplan.Stage) (resp ChainResponse, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now().UTC()
	t.pruneRoutesLocked(ask.manifest, now)
	for _, s := range stages {
		e, ok := t.routes[ask.manifest][routeKey(s.DonorID, ChainStageID)]
		start, end, h := uint32(s.Start), uint32(s.End), e.req.Hint
		if !ok || h.LayerStart > start || h.LayerEnd < end ||
			len(resp.Stages) > 0 && h.RelayURL != resp.Stages[0].Announce.Hint.RelayURL {
			return ChainResponse{}, false
		}
		resp.Stages = append(resp.Stages, ChainStage{Announce: e.req, LayerStart: start, LayerEnd: end})
	}
	addr := ask.addr
	if tk != nil {
		addr = tk.addr
	}
	if t.addressHoldsLocked(addr) >= maxAddressHolds {
		t.dropTicketLocked(tk)
		return ChainResponse{Reason: reasonFull}, true
	}
	if tk == nil {
		tk = t.addTicketLocked(ask.manifest, addr)
	}
	t.leaveLineLocked(tk)
	tk.grants++
	tk.donors, tk.heldUntil = stageDonors(stages), now.Add(holdTTL)
	for _, id := range tk.donors {
		t.holds[id] = tk
	}
	resp.Ticket = tk.id
	return resp, true
}

// waitInLine returns the ticket's place, giving it the last one when it has
// none. A new ticket is made when tk is nil.
func (t *Tracker) waitInLine(tk *chainTicket, ask chainAsk) ChainResponse {
	t.mu.Lock()
	defer t.mu.Unlock()
	line := t.lines[ask.manifest]
	i := slices.Index(line, tk)
	if i < 0 {
		addr := ask.addr
		if tk != nil {
			addr = tk.addr
		}
		places := 0
		for _, o := range line {
			if o.addr == addr {
				places++
			}
		}
		if len(line) >= maxLine || places >= maxAddressPlaces {
			t.dropTicketLocked(tk)
			return ChainResponse{Reason: reasonFull}
		}
		if tk == nil {
			tk = t.addTicketLocked(ask.manifest, addr)
		}
		now := t.now().UTC()
		tk.joined, tk.renewed, tk.exclude = now, now, ask.exclude
		i = len(line)
		t.lines[ask.manifest] = append(line, tk)
	}
	return ChainResponse{Ticket: tk.id, Position: i + 1, RetrySeconds: int(chainRetry / time.Second)}
}

func (c *Client) chainRequest(ctx context.Context, method, man, ticket string, exclude []string, out any) error {
	q := url.Values{"man": {man}}
	if ticket != "" {
		q.Set("ticket", ticket)
	}
	if len(exclude) > 0 {
		q.Set("exclude", strings.Join(exclude, ","))
	}
	hreq, err := http.NewRequestWithContext(ctx, method, c.BaseURL+"/v0/chain?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.doJSON(hreq, out)
}

// Chain asks for a route that runs the whole model without the excluded
// donors. ticket is the one from the last answer, or "".
func (c *Client) Chain(ctx context.Context, man, ticket string, exclude []string) (ChainResponse, error) {
	var resp ChainResponse
	return resp, c.chainRequest(ctx, http.MethodGet, man, ticket, exclude, &resp)
}

// LeaveChain gives up a ticket's place in line or held route.
func (c *Client) LeaveChain(ctx context.Context, man, ticket string) error {
	var resp struct{}
	return c.chainRequest(ctx, http.MethodDelete, man, ticket, nil, &resp)
}
