package chainplan

import (
	"cmp"
	"maps"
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
	NoNeed   Reason = "no_need"
	// Unsupported is set by the tracker; Assign never returns it.
	Unsupported Reason = "unsupported"
)

// wantedVolunteers is the volunteer depth Assign fills every layer to.
const wantedVolunteers = 2

// typicalMemory is the contribution Needed counts donors in.
const typicalMemory = 3 << 29

// depths counts the runs over each layer of m. Runs out of range are ignored.
func depths(m Model, covered []Coverage, volunteersOnly bool) []int {
	d := make([]int, m.Layers)
	for _, c := range covered {
		if c.Manifest != m.Manifest || c.Start < 0 || c.End > m.Layers || volunteersOnly && !c.Volunteer {
			continue
		}
		for i := c.Start; i < c.End; i++ {
			d[i]++
		}
	}
	return d
}

// candidates are the runs a donor with this memory may be given: from each
// multiple of MinRun the longest affordable run, and the longest affordable
// run ending at the last layer. None is the whole model.
func (m Model) candidates(memory uint64) []Run {
	var out []Run
	step := m.MinRun()
	if step < 1 {
		return nil
	}
	for start := 0; start+step <= m.Layers; start += step {
		for end := m.Layers; end >= start+step; end-- {
			if end-start < m.Layers && m.RunCost(start, end) <= memory {
				out = append(out, Run{m.Manifest, start, end})
				break
			}
		}
	}
	for start := 1; start+step <= m.Layers; start++ {
		if m.RunCost(start, m.Layers) <= memory {
			out = append(out, Run{m.Manifest, start, m.Layers})
			break
		}
	}
	return out
}

// choose picks the run holding the most layers at the lowest depth, then the
// longest, then the lowest start. low is how many such layers it holds.
func choose(runs []Run, depth []int) (best Run, low int) {
	lowest := slices.Min(depth)
	low = -1
	for _, r := range runs {
		n := 0
		for _, d := range depth[r.Start:r.End] {
			if d == lowest {
				n++
			}
		}
		if cmp.Or(cmp.Compare(n, low), cmp.Compare(r.End-r.Start, best.End-best.Start), cmp.Compare(best.Start, r.Start)) > 0 {
			best, low = r, n
		}
	}
	return best, low
}

// keeps reports whether a donor holding held stays on it.
func keeps(models []Model, covered []Coverage, memory uint64, held Run) bool {
	i := slices.IndexFunc(models, func(m Model) bool { return m.Manifest == held.Manifest })
	if i < 0 {
		return false
	}
	m, n := models[i], held.End-held.Start
	// The range is checked first: RunCost panics out of range.
	if held.Start < 0 || held.End > m.Layers || n < m.MinRun() || n >= m.Layers || m.RunCost(held.Start, held.End) > memory {
		return false
	}
	if slices.Min(depths(m, covered, true)[held.Start:held.End]) < wantedVolunteers {
		return true
	}
	// The held layers can spare this donor; it moves if a layer has nobody.
	return !slices.ContainsFunc(models, func(m Model) bool {
		return slices.Contains(depths(m, covered, true), 0)
	})
}

// Assign picks the run a donor with this much memory should hold, or says why
// there is none. models are in fill order. covered never includes the asking
// donor's own run, and held is the run it has now, or nil.
func Assign(models []Model, covered []Coverage, memory uint64, held *Run) (Run, Reason) {
	if held != nil && keeps(models, covered, memory, *held) {
		return *held, ""
	}
	reason := NoNeed
	for _, m := range models {
		depth := depths(m, covered, true)
		if !slices.ContainsFunc(depth, func(d int) bool { return d < wantedVolunteers }) {
			continue
		}
		if runs := m.candidates(memory); len(runs) > 0 {
			best, _ := choose(runs, depth)
			return best, ""
		}
		reason = TooSmall
	}
	return Run{}, reason
}

// Needed is how many more donors of 1.5 GiB each it takes until every layer of
// m is held by someone. Where such a donor cannot reach an unheld layer, it
// counts runs of MinRun layers.
func Needed(m Model, covered []Coverage) int {
	depth := depths(m, covered, false)
	affordable := m.candidates(typicalMemory)
	var smallest []Run
	for start, step := 0, m.MinRun(); start < m.Layers; start += step {
		s := min(start, m.Layers-step)
		smallest = append(smallest, Run{m.Manifest, s, s + step})
	}
	n := 0
	for ; slices.Contains(depth, 0); n++ {
		best, low := choose(affordable, depth)
		if low <= 0 {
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

type plan struct {
	stages      []Stage
	maintainers int
	relay       string
}

// comparePlans orders plans: fewer stages, fewer maintainers, then donor IDs
// in chain order and the relay.
func comparePlans(a, b plan) int {
	return cmp.Or(
		cmp.Compare(len(a.stages), len(b.stages)),
		cmp.Compare(a.maintainers, b.maintainers),
		slices.CompareFunc(a.stages, b.stages, func(x, y Stage) int { return cmp.Compare(x.DonorID, y.DonorID) }),
		cmp.Compare(a.relay, b.relay),
	)
}

// Route plans a chain of 2 to MaxStages distinct donors on one relay that runs
// all the layers, preferring fewer stages and then fewer maintainers. A donor
// listed more than once on a relay counts with its widest range only.
func Route(layers int, donors []Donor) ([]Stage, bool) {
	relays := map[string]map[string]Donor{}
	for _, d := range donors {
		if d.Start < 0 || d.End > layers || d.Start >= d.End {
			continue
		}
		byID := relays[d.RelayURL]
		if byID == nil {
			byID = map[string]Donor{}
			relays[d.RelayURL] = byID
		}
		old, ok := byID[d.ID]
		if !ok || cmp.Or(
			cmp.Compare(d.End-d.Start, old.End-old.Start),
			cmp.Compare(old.Start, d.Start),
			cmp.Compare(old.cost(), d.cost()),
		) > 0 {
			byID[d.ID] = d
		}
	}
	var best plan
	for relay, byID := range relays {
		group := slices.SortedFunc(maps.Values(byID), func(a, b Donor) int {
			return cmp.Or(cmp.Compare(a.cost(), b.cost()), cmp.Compare(a.ID, b.ID))
		})
		p, ok := twoStages(layers, group)
		// A donor holding every layer joins any chain in two stages or in none,
		// so longer chains are only searched without one. Then a shortest chain
		// never uses a donor twice.
		if !ok && !slices.ContainsFunc(group, func(d Donor) bool { return d.Start == 0 && d.End == layers }) {
			p, ok = longerChain(layers, group)
		}
		p.relay = relay
		if ok && (best.stages == nil || comparePlans(p, best) < 0) {
			best = p
		}
	}
	return best.stages, best.stages != nil
}

// twoStages finds the best chain of two distinct donors. group is sorted by
// cost and ID.
func twoStages(layers int, group []Donor) (best plan, ok bool) {
	for split := layers - 1; split > 0; split-- {
		var heads, tails []Donor
		for _, d := range group {
			if len(heads) < 2 && d.Start == 0 && d.End >= split {
				heads = append(heads, d)
			}
			if len(tails) < 2 && d.Start <= split && d.End == layers {
				tails = append(tails, d)
			}
		}
		for _, h := range heads {
			for _, t := range tails {
				if h.ID == t.ID {
					continue
				}
				p := plan{stages: []Stage{{h.ID, 0, split}, {t.ID, split, layers}}, maintainers: h.cost() + t.cost()}
				if !ok || comparePlans(p, best) < 0 {
					best, ok = p, true
				}
			}
		}
	}
	return best, ok
}

// longerChain finds the best chain of 3 to MaxStages stages, given that no
// donor holds every layer and no two-stage chain exists.
func longerChain(layers int, group []Donor) (plan, bool) {
	type step struct {
		maintainers, end int
		id               string
		ok               bool
	}
	// steps[k][at] starts the best k+1 stages that run [at, layers).
	var steps [MaxStages][]step
	for k := range steps {
		steps[k] = make([]step, layers)
		for at := range layers {
			// ends[e] is the best place in (at, e] to hand over to k stages.
			var ends []step
			if k > 0 {
				ends = make([]step, layers+1)
				for e := at + 1; e <= layers; e++ {
					ends[e] = ends[e-1]
					if e == layers {
						continue
					}
					if next := steps[k-1][e]; next.ok && (!ends[e].ok || next.maintainers <= ends[e].maintainers) {
						ends[e] = step{maintainers: next.maintainers, end: e, ok: true}
					}
				}
			}
			var best step
			for _, d := range group {
				if d.Start > at || d.End <= at {
					continue
				}
				s := step{end: layers, ok: d.End == layers}
				if k > 0 {
					s = ends[d.End]
				}
				s.id = d.ID
				s.maintainers += d.cost()
				if s.ok && (!best.ok || s.maintainers < best.maintainers) {
					best = s
				}
			}
			steps[k][at] = best
		}
		if k < 2 || layers < 1 || !steps[k][0].ok {
			continue
		}
		p := plan{maintainers: steps[k][0].maintainers}
		for i, at := k, 0; i >= 0; i-- {
			s := steps[i][at]
			p.stages = append(p.stages, Stage{s.id, at, s.end})
			at = s.end
		}
		return p, true
	}
	return plan{}, false
}
