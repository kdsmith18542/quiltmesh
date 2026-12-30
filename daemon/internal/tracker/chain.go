package tracker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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
	again            []chainplan.Stage // the chat's last route, to use again if it is free
	context          uint64            // least context the requester needs; 0 for any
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
	if len(q["context"]) > 1 {
		return chainAsk{}, errors.New("bad chain context")
	}
	if raw := q.Get("context"); raw != "" {
		if ask.context, err = strconv.ParseUint(raw, 10, 64); err != nil || ask.context == 0 || ask.context > (1<<24) {
			return chainAsk{}, errors.New("bad chain context")
		}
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
	if len(q["again"]) > 1 {
		return chainAsk{}, errors.New("bad earlier route")
	}
	if ask.again, err = parseStages(q.Get("again")); err != nil {
		return chainAsk{}, err
	}
	return ask, nil
}

// parseStages reads what formatStages wrote.
func parseStages(list string) ([]chainplan.Stage, error) {
	if list == "" {
		return nil, nil
	}
	if strings.Count(list, ",") >= chainplan.MaxStages {
		return nil, errors.New("bad earlier route")
	}
	var out []chainplan.Stage
	for _, item := range strings.Split(list, ",") {
		at := strings.LastIndexByte(item, ':')
		first, last, ok := strings.Cut(item[at+1:], "-")
		start, err1 := strconv.ParseUint(first, 10, 16)
		end, err2 := strconv.ParseUint(last, 10, 16)
		if at < 0 || !ok || err1 != nil || err2 != nil || !canonicalNodeID(item[:at]) {
			return nil, errors.New("bad earlier route")
		}
		out = append(out, chainplan.Stage{DonorID: item[:at], Start: int(start), End: int(end)})
	}
	return out, nil
}

func formatStages(stages []chainplan.Stage) string {
	items := make([]string, len(stages))
	for i, s := range stages {
		items[i] = fmt.Sprintf("%s:%d-%d", s.DonorID, s.Start, s.End)
	}
	return strings.Join(items, ",")
}

// canonicalNodeID reports whether id is the one spelling NodeID gives a key.
func canonicalNodeID(id string) bool {
	pub, err := identity.ParseNodeID(id)
	return err == nil && identity.NodeID(pub) == id
}

// chainRequest counts a request against its address and checks it. It answers
// the request itself when ok is false.
func (t *Tracker) chainRequest(w http.ResponseWriter, r *http.Request) (ask chainAsk, ok bool) {
	addr := t.clientAddr(r).Key
	if !t.allowChainRequest(addr) {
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

func (t *Tracker) allowChainRequest(addr string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.chainRequests.allow(addr, t.steadyLocked())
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
	// The answer is written without chainMu, since a slow reader can delay it.
	if resp, ok := t.proposeChain(r.Context(), models[i], ask); ok {
		writeJSON(w, http.StatusOK, resp)
	}
}

func (t *Tracker) handleLeaveChain(w http.ResponseWriter, r *http.Request) {
	ask, ok := t.chainRequest(w, r)
	if !ok {
		return
	}
	t.leaveChain(ask)
	writeJSON(w, http.StatusOK, struct{}{})
}

func (t *Tracker) leaveChain(ask chainAsk) {
	t.chainMu.Lock()
	defer t.chainMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if tk := t.tickets[ask.ticket]; tk != nil && tk.manifest == ask.manifest {
		t.dropTicketLocked(tk)
	}
}

// chainTurn is where a request stands before a route is planned for it.
type chainTurn struct {
	tk    *chainTicket   // nil for a new request
	addr  string         // counted for its hold
	ahead []*chainTicket // tickets before it in line
	holds map[string]int // routes held per address
	full  bool
}

// takeTurnLocked finds the request's ticket and renews its place or ends its
// hold. It needs chainMu too.
func (t *Tracker) takeTurnLocked(ask chainAsk) (turn chainTurn) {
	now := t.steadyLocked()
	t.expireTicketsLocked(now)
	tk := t.tickets[ask.ticket]
	if tk != nil && tk.manifest != ask.manifest {
		tk = nil
	}
	if tk != nil && tk.grants >= maxTicketGrants {
		t.dropTicketLocked(tk)
		tk = nil
	}
	line := t.lines[ask.manifest]
	ahead, addr := line, ask.addr
	switch {
	case tk == nil:
		if len(line) >= maxLine {
			return chainTurn{full: true}
		}
	case tk.donors != nil:
		// A retry had its turn: it is planned before the line.
		t.releaseLocked(tk)
		ahead, addr = nil, tk.addr
	default:
		i := slices.Index(line, tk)
		if i < 0 { // it waited too long
			t.dropTicketLocked(tk)
			return chainTurn{full: true}
		}
		tk.renewed, tk.exclude = now, ask.exclude
		ahead, addr = line[:i], tk.addr
	}
	return chainTurn{tk: tk, addr: addr, ahead: ahead, holds: t.addressHoldsLocked()}
}

func (t *Tracker) takeTurn(ask chainAsk) chainTurn {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.takeTurnLocked(ask)
}

// proposeChain answers a request for a route. ok is false when the requester
// has gone.
func (t *Tracker) proposeChain(ctx context.Context, m chainplan.Model, ask chainAsk) (resp ChainResponse, ok bool) {
	// One route at a time, so that no two requesters are given the same donor.
	// Planning runs without t.mu.
	t.chainMu.Lock()
	defer t.chainMu.Unlock()
	if ctx.Err() != nil {
		return ChainResponse{}, false // a place or hold would be wasted
	}
	turn := t.takeTurn(ask)
	if turn.full {
		return ChainResponse{Reason: reasonFull}, true
	}
	for range chainPlanTries {
		donors := t.modelDonors(m.Manifest)
		if stages := planInLine(m.Layers, donors, turn, ask); stages != nil {
			if resp, ok := t.grantChain(turn.tk, ask, stages); ok {
				return resp, true
			}
			continue
		}
		if needed := missingDonors(m, donors, ask.exclude, ask.context); needed > 0 {
			t.dropTicket(turn.tk)
			return ChainResponse{Reason: reasonNoRoute, Needed: needed}, true
		}
		break
	}
	return t.waitInLine(turn.tk, ask), true
}

// modelDonors returns the donors that hold layers of a model.
func (t *Tracker) modelDonors(man string) []chainDonor {
	return slices.DeleteFunc(t.chainDonors(), func(d chainDonor) bool { return d.run.Manifest != man })
}

func (t *Tracker) chainDonors() []chainDonor {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.chainDonorsLocked(t.now().UTC())
}

func (d chainDonor) planned() chainplan.Donor {
	return chainplan.Donor{ID: d.id, RelayURL: d.relayURL, Start: d.run.Start, End: d.run.End, Maintainer: d.maintainer,
		RTTMs: d.rttMs, Caps: d.caps, Chats: d.chats}
}

// free reports whether the donor can be offered now.
func (d chainDonor) free() bool { return d.state == donorHelping && !d.held }

// planInLine plans the fastest route over the free donors after setting one
// aside for each ticket ahead that they can serve. Addresses get no route beyond
// maxAddressHolds, and none is set aside for that. The route the request had
// before is used again if its donors are among those left. It returns nil when
// none remains.
func planInLine(layers int, donors []chainDonor, turn chainTurn, ask chainAsk) []chainplan.Stage {
	holds := maps.Clone(turn.holds) // and routes set aside
	if holds[turn.addr] >= maxAddressHolds {
		return nil
	}
	var free []chainplan.Donor
	for _, d := range donors {
		if d.free() && d.contextCovers(ask.context) {
			free = append(free, d.planned())
		}
	}
	// next is the best route over all of free.
	next, ok := chainplan.Fastest(layers, free)
	without := func(exclude []string) []chainplan.Stage {
		left := withoutDonors(free, exclude)
		if len(left) == len(free) {
			return next
		}
		stages, _ := chainplan.Fastest(layers, left)
		return stages
	}
	for _, tk := range turn.ahead {
		if !ok {
			return nil
		}
		if holds[tk.addr] >= maxAddressHolds {
			continue
		}
		if stages := without(tk.exclude); stages != nil {
			holds[tk.addr]++
			free = withoutDonors(free, stageDonors(stages))
			next, ok = chainplan.Fastest(layers, free)
		}
	}
	if !ok || holds[turn.addr] >= maxAddressHolds {
		return nil
	}
	if left := withoutDonors(free, ask.exclude); chainplan.Again(layers, left, ask.again) {
		return ask.again
	}
	return without(ask.exclude)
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
func missingDonors(m chainplan.Model, donors []chainDonor, exclude []string, contextTokens uint64) int {
	var all []chainplan.Donor
	var held []chainplan.Coverage
	for _, d := range donors {
		if !slices.Contains(exclude, d.id) && d.contextCovers(contextTokens) {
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
	t.pruneRoutesLocked(ask.manifest, t.now().UTC())
	for _, s := range stages {
		e, ok := t.routes[ask.manifest][routeKey(s.DonorID, ChainStageID)]
		start, end, h := uint32(s.Start), uint32(s.End), e.req.Hint
		if !ok || h.LayerStart > start || h.LayerEnd < end ||
			len(resp.Stages) > 0 && h.RelayURL != resp.Stages[0].Announce.Hint.RelayURL {
			return ChainResponse{}, false
		}
		resp.Stages = append(resp.Stages, ChainStage{Announce: e.req, LayerStart: start, LayerEnd: end})
	}
	if tk == nil {
		tk = t.addTicketLocked(ask.manifest, ask.addr)
	}
	t.leaveLineLocked(tk)
	tk.grants++
	tk.donors, tk.heldUntil = stageDonors(stages), t.steadyLocked().Add(holdTTL)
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
		now := t.steadyLocked()
		tk.joined, tk.renewed, tk.exclude = now, now, ask.exclude
		i = len(line)
		t.lines[ask.manifest] = append(line, tk)
	}
	return ChainResponse{Ticket: tk.id, Position: i + 1, RetrySeconds: int(chainRetry / time.Second)}
}

func (c *Client) chainRequest(ctx context.Context, method, man, ticket string, exclude []string, again []chainplan.Stage, contextTokens uint64, out any) error {
	q := url.Values{"man": {man}}
	if ticket != "" {
		q.Set("ticket", ticket)
	}
	if len(exclude) > 0 {
		q.Set("exclude", strings.Join(exclude, ","))
	}
	if len(again) > 0 {
		q.Set("again", formatStages(again))
	}
	if contextTokens > 0 {
		q.Set("context", strconv.FormatUint(contextTokens, 10))
	}
	hreq, err := http.NewRequestWithContext(ctx, method, c.BaseURL+"/v0/chain?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.doJSON(hreq, out)
}

// Chain asks for a route that runs the whole model without the excluded
// donors. ticket is the one from the last answer, or "". again is a route to use
// if its donors are free, or nil. contextTokens is the least context the
// requester needs (0 for any); trackers that do not know these fields ignore
// them.
func (c *Client) Chain(ctx context.Context, man, ticket string, exclude []string, again []chainplan.Stage, contextTokens uint64) (ChainResponse, error) {
	var resp ChainResponse
	return resp, c.chainRequest(ctx, http.MethodGet, man, ticket, exclude, again, contextTokens, &resp)
}

// LeaveChain gives up a ticket's place in line or held route.
func (c *Client) LeaveChain(ctx context.Context, man, ticket string) error {
	var resp struct{}
	return c.chainRequest(ctx, http.MethodDelete, man, ticket, nil, nil, 0, &resp)
}
