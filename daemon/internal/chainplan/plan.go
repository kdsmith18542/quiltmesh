package chainplan

import (
	"cmp"
	"math"
	"slices"
)

// Run is the layers [Start, End) of the model with digest Manifest.
type Run struct {
	Manifest   string
	Start, End int
}

// Coverage is a run another donor holds. Maintainer runs have Volunteer false.
type Coverage struct {
	Run
	Volunteer bool
}

// Reason says why a donor got no run.
type Reason string

const (
	TooSmall Reason = "too_small"
	// NoDisk means the donor's memory holds a run but its disk does not.
	NoDisk Reason = "no_disk"
	NoNeed Reason = "no_need"
	// Unsupported is set by the tracker; Assign never returns it.
	Unsupported Reason = "unsupported"
)

// wantedVolunteers is the volunteer depth Assign fills every layer to first.
const wantedVolunteers = 2

// maxVolunteers is the depth Assign then adds copies up to: extra copies let a
// model answer more people at once. The tracker lists at most 1024 peers per
// manifest, so this lets every live helper take a copy.
const maxVolunteers = 1024

// Places is how many chats a donor serves at once if its memory has room for them.
const Places = 4

// typicalMemory is the contribution Needed counts donors in.
const typicalMemory = 3 << 29

// depths counts the runs over each layer of m. Runs out of range are ignored.
func depths(m Model, covered []Coverage, volunteersOnly bool) []int {
	d := make([]int, m.Layers)
	for _, c := range covered {
		if c.Manifest != m.Manifest || c.Start < 0 || c.End > m.Layers || volunteersOnly && !c.Volunteer ||
			m.splitsCore(c.Start, c.End) {
			continue
		}
		for i := c.Start; i < c.End; i++ {
			d[i]++
		}
	}
	return d
}

// Room is what a donor has for a run.
type Room struct {
	Memory uint64
	Disk   uint64 // 0 if the donor did not say it is short of any
	Places int    // chats to have memory for, 0 for one
}

func (r Room) fits(m Model, start, end int) bool {
	return m.PlacesCost(start, end, max(1, r.Places)) <= r.Memory && (r.Disk == 0 || m.RunDisk(start, end) <= r.Disk)
}

// DiskNeeded is the most disk that a run given to a donor with this much
// memory could take.
func DiskNeeded(models []Model, memory uint64) uint64 {
	var most uint64
	for _, m := range models {
		for _, r := range m.candidates(Room{Memory: memory}) {
			most = max(most, m.RunDisk(r.Start, r.End))
		}
	}
	return most
}

// allowedCuts lists every layer boundary that a run may start or end at: every
// boundary for an ordinary model, and every boundary outside the interior of a
// looped core for a looped model.
func (m Model) allowedCuts() []int {
	cuts := make([]int, 0, m.Layers+1)
	for i := 0; i <= m.Layers; i++ {
		if m.Loop != nil && i > m.Loop.Start && i < m.Loop.End {
			continue
		}
		cuts = append(cuts, i)
	}
	return cuts
}

// candidates are the runs a donor with this room may be given: from each
// multiple of MinRun the longest affordable run, and the longest affordable
// run ending at the last layer. None is the whole model. A looped model only
// offers runs that do not split its core.
func (m Model) candidates(room Room) []Run {
	var out []Run
	step := m.MinRun()
	if step < 1 {
		return nil
	}
	if m.Loop != nil {
		cuts := m.allowedCuts()
		for _, start := range cuts {
			for _, end := range cuts {
				if end <= start || end-start < step || end-start >= m.Layers {
					continue
				}
				if room.fits(m, start, end) {
					out = append(out, Run{m.Manifest, start, end})
				}
			}
		}
		return out
	}
	for start := 0; start+step <= m.Layers; start += step {
		for end := m.Layers; end >= start+step; end-- {
			if end-start < m.Layers && room.fits(m, start, end) {
				out = append(out, Run{m.Manifest, start, end})
				break
			}
		}
	}
	for start := 1; start+step <= m.Layers; start++ {
		if room.fits(m, start, m.Layers) {
			out = append(out, Run{m.Manifest, start, m.Layers})
			break
		}
	}
	return out
}

// choose picks the run after which the fewest more of these runs fill the
// layers at the lowest depth. Among equals it picks the run holding the most
// layers at depth 0, then at depth 1 and so on, then the longest, then the
// lowest start. lowest is the least depth in that run, or math.MaxInt without
// runs.
func choose(runs []Run, depth []int) (best Run, lowest int) {
	var top []int // the depths in best, ascending
	var left int  // the runs still needed after best
	for _, r := range runs {
		n := runsToFill(runs, depth, r)
		d := slices.Sorted(slices.Values(depth[r.Start:r.End]))
		if top == nil || cmp.Or(cmp.Compare(left, n), compareDepths(d, top), cmp.Compare(best.Start, r.Start)) > 0 {
			best, top, left = r, d, n
		}
	}
	if top == nil {
		return Run{}, math.MaxInt
	}
	return best, top[0]
}

// runsToFill is the fewest of runs that hold every layer at the lowest depth
// outside taken. Layers that no run reaches are left out.
func runsToFill(runs []Run, depth []int, taken Run) int {
	low, n := slices.Min(depth), 0
	for at := 0; at < len(depth); {
		if at >= taken.Start && at < taken.End || depth[at] > low {
			at++
			continue
		}
		// The run that reaches furthest from the first open layer.
		end := at
		for _, r := range runs {
			if r.Start <= at {
				end = max(end, r.End)
			}
		}
		if end == at {
			at++
			continue
		}
		at, n = end, n+1
	}
	return n
}

// compareDepths ranks two ascending lists of a run's depths, positive when a
// is better: the first lower depth wins, then the longer list.
func compareDepths(a, b []int) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return cmp.Compare(b[i], a[i])
		}
	}
	return cmp.Compare(len(a), len(b))
}

// pick is the run for a donor holding nothing.
func pick(models []Model, covered []Coverage, room Room) (Run, Reason) {
	var extra Run
	reason := TooSmall
	for _, m := range models {
		runs := m.candidates(room)
		if len(runs) == 0 {
			if reason == TooSmall && len(m.candidates(Room{Memory: room.Memory})) > 0 {
				reason = NoDisk
			}
			continue
		}
		reason = NoNeed
		best, lowest := choose(runs, depths(m, covered, true))
		if lowest < wantedVolunteers {
			return best, ""
		}
		if lowest < maxVolunteers && extra == (Run{}) {
			extra = best
			// The model has its copies, so another donor is to answer more people:
			// it gets fewer layers if that makes room for more chats.
			roomy := room
			roomy.Places = Places
			if runs := m.candidates(roomy); len(runs) > 0 {
				extra, _ = choose(runs, depths(m, covered, true))
			}
		}
	}
	if extra != (Run{}) {
		return extra, ""
	}
	return Run{}, reason
}

// Assign picks the run a donor with this much room should hold, or says why
// there is none. models are in fill order. covered never includes the asking
// donor's own run, and held is the run it has now, or nil.
//
// A held run is on the donor's disk already, so only memory limits it. One that
// still fits is given up only when its layers can spare the
// donor and the new run holds a layer nobody has.
func Assign(models []Model, covered []Coverage, room Room, held *Run) (Run, Reason) {
	run, reason := pick(models, covered, room)
	if held == nil {
		return run, reason
	}
	i := slices.IndexFunc(models, func(m Model) bool { return m.Manifest == held.Manifest })
	// The range is checked before any arithmetic or RunCost, which panics out
	// of range: held comes from the network.
	if i < 0 || held.Start < 0 || held.End <= held.Start || held.End > models[i].Layers {
		return run, reason
	}
	m, n := models[i], held.End-held.Start
	if n < m.MinRun() || n >= m.Layers || m.splitsCore(held.Start, held.End) || m.RunCost(held.Start, held.End) > room.Memory {
		return run, reason
	}
	if slices.Min(depths(m, covered, true)[held.Start:held.End]) >= wantedVolunteers && reason == "" {
		j := slices.IndexFunc(models, func(m Model) bool { return m.Manifest == run.Manifest })
		if slices.Contains(depths(models[j], covered, true)[run.Start:run.End], 0) {
			return run, ""
		}
	}
	return *held, ""
}

// Needed estimates how many more donors of 1.5 GiB each it takes until every
// layer of m is held by someone, maintainers included. It places them one at a
// time, so it can be higher than the fewest that would do. Where such a donor
// cannot reach an unheld layer, it counts runs of MinRun layers.
func Needed(m Model, covered []Coverage) int {
	depth := depths(m, covered, false)
	affordable := m.candidates(Room{Memory: typicalMemory})
	var smallest []Run
	if m.Loop != nil {
		step := max(1, m.MinRun())
		cuts := m.allowedCuts()
		for _, start := range cuts {
			for _, end := range cuts {
				if end-start >= step && end-start < m.Layers {
					smallest = append(smallest, Run{m.Manifest, start, end})
				}
			}
		}
	} else {
		for start, step := 0, m.MinRun(); start < m.Layers; start += step {
			s := min(start, m.Layers-step)
			smallest = append(smallest, Run{m.Manifest, s, s + step})
		}
	}
	n := 0
	for ; slices.Contains(depth, 0); n++ {
		best, lowest := choose(affordable, depth)
		if lowest != 0 {
			best, _ = choose(smallest, depth)
		}
		for i := best.Start; i < best.End; i++ {
			depth[i]++
		}
	}
	return n
}

// Donor is a donor's announced range on one relay.
type Donor struct {
	ID, RelayURL string
	Start, End   int
	Maintainer   bool
	// RTTMs is the donor's stated round trip to the relay in milliseconds, 0 if
	// it states none, and Caps its capability class. Only Fastest uses them.
	RTTMs uint64
	Caps  string
	// Chats is how many it serves already. Fastest prefers donors with fewer.
	Chats int
}

func (d Donor) cost() int {
	if d.Maintainer {
		return 1
	}
	return 0
}

// Stage is the layers [Start, End) one donor of a chain runs.
type Stage struct {
	DonorID    string
	Start, End int
}

// plan is a chain of n stages. It is a value so that searching allocates
// nothing.
type plan struct {
	stages      [MaxStages]Stage
	n           int
	maintainers int
	relay       string
}

// comparePlans orders plans: fewer stages, fewer maintainers, then donor IDs
// in chain order and the relay.
func comparePlans(a, b *plan) int {
	if c := cmp.Or(cmp.Compare(a.n, b.n), cmp.Compare(a.maintainers, b.maintainers)); c != 0 {
		return c
	}
	for i := range a.n {
		if c := cmp.Compare(a.stages[i].DonorID, b.stages[i].DonorID); c != 0 {
			return c
		}
	}
	return cmp.Compare(a.relay, b.relay)
}

// usableDonors returns the donors with a valid range, each once per relay with
// its widest one, sorted by relay and ID.
func usableDonors(layers int, donors []Donor) []Donor {
	usable := make([]Donor, 0, len(donors))
	for _, d := range donors {
		if d.Start >= 0 && d.End <= layers && d.Start < d.End {
			usable = append(usable, d)
		}
	}
	slices.SortFunc(usable, func(a, b Donor) int {
		return cmp.Or(
			cmp.Compare(a.RelayURL, b.RelayURL),
			cmp.Compare(a.ID, b.ID),
			cmp.Compare(b.End-b.Start, a.End-a.Start),
			cmp.Compare(a.Start, b.Start),
			cmp.Compare(a.cost(), b.cost()),
			cmp.Compare(b.RTTMs, a.RTTMs),
			cmp.Compare(a.Caps, b.Caps),
			cmp.Compare(a.Chats, b.Chats),
		)
	})
	return slices.CompactFunc(usable, func(a, b Donor) bool { return a.RelayURL == b.RelayURL && a.ID == b.ID })
}

// Route plans a chain of 2 to MaxStages distinct donors on one relay that runs
// all the layers, preferring fewer stages and then fewer maintainers. A donor
// listed more than once on a relay counts with its widest range only.
func Route(layers int, donors []Donor) ([]Stage, bool) {
	best := route(layers, usableDonors(layers, donors))
	if best.n == 0 {
		return nil, false
	}
	return slices.Clone(best.stages[:best.n]), true
}

// route is Route for what usableDonors returned, with n 0 for no route. It
// reorders the donors of each relay.
func route(layers int, usable []Donor) (best plan) {
	var search chainSearch
	for len(usable) > 0 {
		relay := usable[0].RelayURL
		n := 1
		for n < len(usable) && usable[n].RelayURL == relay {
			n++
		}
		group := usable[:n]
		usable = usable[n:]

		stages := fewestStages(layers, group)
		if len(group) < 2 || stages == 0 {
			continue
		}
		slices.SortFunc(group, func(a, b Donor) int {
			return cmp.Or(cmp.Compare(a.cost(), b.cost()), cmp.Compare(a.ID, b.ID))
		})
		var p plan
		var ok bool
		// A donor holding every layer (one stage) joins a chain in two stages
		// or in none. Without one a shortest chain never uses a donor twice.
		if stages <= 2 {
			p, ok = twoStages(layers, group)
		} else {
			p, ok = search.longerChain(layers, group)
		}
		p.relay = relay
		if ok && (best.n == 0 || comparePlans(&p, &best) < 0) {
			best = p
		}
	}
	return best
}

// fewestStages is the length of the shortest chain of group's ranges, donors
// reused or not, or 0 when none within MaxStages runs all the layers.
func fewestStages(layers int, group []Donor) int {
	at := 0
	for n := 1; n <= MaxStages; n++ {
		reach := at
		for _, d := range group {
			if d.Start <= at {
				reach = max(reach, d.End)
			}
		}
		if reach == at {
			break
		}
		if at = reach; at == layers {
			return n
		}
	}
	return 0
}

// twoStages finds the best chain of two distinct donors. group is sorted by
// cost and ID.
func twoStages(layers int, group []Donor) (best plan, ok bool) {
	for split := layers - 1; split > 0; split-- {
		// The two best donors for each end, enough to find a distinct pair.
		var heads, tails [2]Donor
		h, t := 0, 0
		for _, d := range group {
			if h < 2 && d.Start == 0 && d.End >= split {
				heads[h], h = d, h+1
			}
			if t < 2 && d.Start <= split && d.End == layers {
				tails[t], t = d, t+1
			}
		}
		for _, a := range heads[:h] {
			for _, b := range tails[:t] {
				if a.ID == b.ID {
					continue
				}
				p := plan{n: 2, maintainers: a.cost() + b.cost()}
				p.stages[0] = Stage{a.ID, 0, split}
				p.stages[1] = Stage{b.ID, split, layers}
				if !ok || comparePlans(&p, &best) < 0 {
					best, ok = p, true
				}
			}
		}
	}
	return best, ok
}

type chainStep struct {
	maintainers, end int
	id               string
	ok               bool
}

// chainSearch holds longerChain's working buffers, reused across relays.
type chainSearch struct {
	// steps[k][at] starts the best k+1 stages that run [at, layers).
	steps [MaxStages][]chainStep
	// ends[e] is the best place in (at, e] to hand over to k stages.
	ends []chainStep
}

// longerChain finds the best chain of 3 to MaxStages stages, given that no
// shorter chain of group's ranges exists.
func (c *chainSearch) longerChain(layers int, group []Donor) (plan, bool) {
	if c.ends == nil {
		c.ends = make([]chainStep, layers+1)
		for k := range c.steps {
			c.steps[k] = make([]chainStep, layers)
		}
	}
	for k := range c.steps {
		for at := range layers {
			if k > 0 {
				c.ends[at] = chainStep{}
				for e := at + 1; e <= layers; e++ {
					c.ends[e] = c.ends[e-1]
					if e == layers {
						continue
					}
					if next := c.steps[k-1][e]; next.ok && (!c.ends[e].ok || next.maintainers <= c.ends[e].maintainers) {
						c.ends[e] = chainStep{maintainers: next.maintainers, end: e, ok: true}
					}
				}
			}
			var best chainStep
			for _, d := range group {
				if d.Start > at || d.End <= at {
					continue
				}
				s := chainStep{end: layers, ok: d.End == layers}
				if k > 0 {
					s = c.ends[d.End]
				}
				s.id = d.ID
				s.maintainers += d.cost()
				if s.ok && (!best.ok || s.maintainers < best.maintainers) {
					best = s
				}
			}
			c.steps[k][at] = best
		}
		if k < 2 || !c.steps[k][0].ok {
			continue
		}
		p := plan{n: k + 1, maintainers: c.steps[k][0].maintainers}
		for i, at := 0, 0; i <= k; i++ {
			s := c.steps[k-i][at]
			p.stages[i] = Stage{s.id, at, s.end}
			at = s.end
		}
		return p, true
	}
	return plan{}, false
}
