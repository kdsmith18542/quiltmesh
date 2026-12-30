package chainplan

import (
	"cmp"
	"math"
	"slices"
	"strings"
)

// What a pass over a chain is taken to cost, in microseconds. They only have to
// rank routes, so round figures do.
const (
	// stageMicros is the price of one more stage besides its relay round trip:
	// handling a message and sending it from a home connection. It also keeps a
	// route from using up more donors for a gain nobody would notice.
	stageMicros = 25_000
	// Microseconds to run one layer of an 8B model.
	gpuLayerMicros = 700
	cpuLayerMicros = 6_300
	// Each chat that a donor serves already is taken to add chatMicros and a pass
	// over chatLayers layers to wait for.
	chatMicros = 5_000
	chatLayers = 16
	// headLayers is how many layers' time the last stage takes to turn the result
	// into words. In Qwen3 8B that part is as large as 4.4 layers.
	headLayers = 4
	// UnknownRTTMs is what a donor that states no relay round trip is taken to
	// have. It is a slow one, so that leaving it out gains nothing.
	UnknownRTTMs = 160
)

// rttSteps are the only relay round trips donors state, in milliseconds. They
// are far apart on purpose: exact ones would help to recognise a PC, and small
// changes would move chats to other donors, which then load their layers again.
var rttSteps = [...]uint64{20, 40, 80, 160, 320, 640}

// RTTStep rounds a round trip in milliseconds up to a step.
func RTTStep(ms float64) uint64 {
	for _, s := range rttSteps {
		if ms <= float64(s) {
			return s
		}
	}
	return rttSteps[len(rttSteps)-1]
}

// KeepRTTStep returns the step to state for a round trip measured in
// milliseconds: held, the one stated so far, unless the measurement is clearly
// outside it. held is 0 for none.
func KeepRTTStep(held uint64, ms float64) uint64 {
	step := RTTStep(ms)
	if held == 0 || step > held && ms > float64(held)*1.25 || step < held && ms < float64(held)/2*0.8 {
		return step
	}
	return held
}

// layerMicros is what a donor of a capability class is taken to need per layer.
func layerMicros(caps string) int64 {
	if strings.HasPrefix(caps, "gpu-") {
		return gpuLayerMicros
	}
	return cpuLayerMicros
}

// price is what the donor adds to a pass by running n layers. A maintainer
// never counts as faster than a donor of unknown speed: project servers fill
// gaps and must not draw chats away from volunteers.
func (d Donor) price(n int) int64 {
	rtt := RTTStep(float64(min(d.RTTMs, rttSteps[len(rttSteps)-1])))
	if d.RTTMs == 0 || d.Maintainer {
		rtt = max(UnknownRTTMs, rtt)
	}
	return int64(rtt)*1000 + stageMicros + int64(n)*layerMicros(d.Caps) + d.queueMicros()
}

// queueMicros is how long a pass is taken to wait for those of the donor's other
// chats.
func (d Donor) queueMicros() int64 {
	return int64(min(max(d.Chats, 0), 2*Places)) * (chatMicros + chatLayers*layerMicros(d.Caps))
}

// stagePrice is what the donor adds to a pass by running stage s of a chain over
// all layers.
func (d Donor) stagePrice(s Stage, layers int) int64 {
	n := s.End - s.Start
	if s.End == layers {
		n += headLayers
	}
	return d.price(n)
}

// Again reports whether donors can run exactly these stages, those of an
// earlier chain, on one relay.
func Again(layers int, donors []Donor, stages []Stage) bool {
	if len(stages) < 2 || len(stages) > MaxStages || stages[0].Start != 0 || stages[len(stages)-1].End != layers {
		return false
	}
	relays := map[string]int{} // stages that a donor on the relay can run
	seen := map[string]bool{}
	for i, s := range stages {
		if s.Start >= s.End || i > 0 && s.Start != stages[i-1].End || seen[s.DonorID] {
			return false
		}
		seen[s.DonorID] = true
		on := map[string]bool{}
		for _, d := range donors {
			if d.ID == s.DonorID && d.Start <= s.Start && d.End >= s.End && d.End <= layers && !on[d.RelayURL] {
				on[d.RelayURL] = true
				relays[d.RelayURL]++
			}
		}
	}
	for _, n := range relays {
		if n == len(stages) {
			return true
		}
	}
	return false
}

// Fastest plans like Route, but prefers the chain whose pass over all layers
// should take the least time. It finds a route exactly when Route does, never a
// slower one, and gives Route's when no donor states a round trip.
func Fastest(layers int, donors []Donor) ([]Stage, bool) {
	usable := usableDonors(layers, donors)
	best := timedPlan{plan: route(layers, usable)}
	if best.n == 0 {
		return nil, false
	}
	if slices.ContainsFunc(usable, func(d Donor) bool { return d.RTTMs != 0 }) {
		for _, d := range usable {
			for _, s := range best.stages[:best.n] {
				if d.ID == s.DonorID && d.RelayURL == best.relay {
					best.micros += d.stagePrice(s, layers)
				}
			}
		}
		var search timedSearch
		for left := usable; len(left) > 0; {
			n := 1
			for n < len(left) && left[n].RelayURL == left[0].RelayURL {
				n++
			}
			if n >= 2 {
				search.relay(layers, left[:n], &best)
			}
			left = left[n:]
		}
	}
	return slices.Clone(best.stages[:best.n]), true
}

type timedPlan struct {
	plan
	micros int64
}

func (p *timedPlan) before(q *timedPlan) bool {
	return cmp.Or(cmp.Compare(p.micros, q.micros), comparePlans(&p.plan, &q.plan)) < 0
}

type timedStep struct {
	micros      int64
	maintainers int
	donor, end  int // donor is an index into the group
	ok          bool
}

func (s timedStep) before(o timedStep) bool {
	return s.ok && (!o.ok || cmp.Or(cmp.Compare(s.micros, o.micros), cmp.Compare(s.maintainers, o.maintainers)) < 0)
}

// timedSearch holds the working buffers of chains, reused across relays.
type timedSearch struct {
	// steps[k][at] starts the fastest k+1 stages that run [at, layers).
	steps [MaxStages][]timedStep
	// hand[c][e] is the best place in (at, e] to hand over to k stages for a
	// donor of layer speed c. Its time counts the layers from 0.
	hand [2][]timedStep
}

var layerSpeeds = [2]int64{gpuLayerMicros, cpuLayerMicros}

// maxSearches bounds how often a relay's donors are searched. One search nearly
// always does, unless a fast donor sits between two parts of a slow one's range.
const maxSearches = 12

// relay puts the fastest chain over group, which shares a relay, in best if it
// is faster.
func (s *timedSearch) relay(layers int, group []Donor, best *timedPlan) {
	todo := [][]Donor{group}
	for n := 0; n < len(todo); n++ {
		twice, cut := s.chains(layers, todo[n], best)
		if twice < 0 || len(todo)+2 > maxSearches {
			continue
		}
		// The donor may be used on one side of the cut only. Using it across
		// the cut is what read tries.
		before, after := slices.Clone(todo[n]), slices.Clone(todo[n])
		before[twice].End, after[twice].Start = cut, cut
		todo = append(todo, before, after)
	}
}

// chains does one search. If a chain that would be the fastest uses a donor
// twice, it returns the donor and a layer between its two stages, and else -1.
func (s *timedSearch) chains(layers int, group []Donor, best *timedPlan) (twice, cut int) {
	twice = -1
	shortest := fewestStages(layers, group)
	if shortest == 0 {
		return twice, cut
	}
	// No chain is faster than its shortest length in the group's fastest hops.
	hop, layer := int64(math.MaxInt64), int64(cpuLayerMicros)
	for _, d := range group {
		hop, layer = min(hop, d.price(0)), min(layer, layerMicros(d.Caps))
	}
	atLeast := func(stages int) int64 { return int64(stages)*hop + int64(layers+headLayers)*layer }
	if atLeast(max(2, shortest)) >= best.micros {
		return twice, cut
	}
	if s.steps[0] == nil {
		for k := range s.steps {
			s.steps[k] = make([]timedStep, layers)
		}
		for c := range s.hand {
			s.hand[c] = make([]timedStep, layers+1)
		}
	}
	for k := range s.steps {
		if atLeast(k+1) >= best.micros {
			break
		}
		for at := range layers {
			if k > 0 {
				s.handOvers(s.steps[k-1], at, layers)
			}
			var first timedStep
			for i, d := range group {
				if d.Start > at || d.End <= at {
					continue
				}
				next := timedStep{micros: d.stagePrice(Stage{Start: at, End: layers}, layers), end: layers, ok: d.End == layers}
				if k > 0 {
					c := 0
					if layerMicros(d.Caps) == cpuLayerMicros {
						c = 1
					}
					next = s.hand[c][d.End]
					next.micros += d.price(0) - int64(at)*layerSpeeds[c]
				}
				next.maintainers += d.cost()
				next.donor = i
				if next.before(first) {
					first = next
				}
			}
			s.steps[k][at] = first
		}
		if k == 0 || !s.steps[k][0].ok {
			continue
		}
		if s.steps[k][0].micros >= best.micros {
			continue
		}
		p, i, at := s.read(k, layers, group)
		if p.n >= 2 && p.before(best) {
			*best = p
		}
		if i >= 0 && twice < 0 {
			twice, cut = i, at
		}
	}
	return twice, cut
}

func (s *timedSearch) handOvers(next []timedStep, at, layers int) {
	for c, speed := range layerSpeeds {
		hand := s.hand[c]
		hand[at] = timedStep{}
		for e := at + 1; e <= layers; e++ {
			hand[e] = hand[e-1]
			if e == layers || !next[e].ok {
				continue
			}
			to := timedStep{micros: next[e].micros + int64(e)*speed, maintainers: next[e].maintainers, end: e, ok: true}
			if !hand[e].before(to) { // the last of equals, as in Route
				hand[e] = to
			}
		}
	}
}

// read returns the chain of k+1 stages found. The search may use a donor twice,
// with others in between: that donor then runs their layers too, and read also
// returns it and the layer where its first stage ended, or -1.
func (s *timedSearch) read(k, layers int, group []Donor) (p timedPlan, twice, cut int) {
	var used [MaxStages]int
	p.relay, twice = group[0].RelayURL, -1
	for at := 0; k >= 0; k-- {
		step := s.steps[k][at]
		stage := Stage{group[step.donor].ID, at, step.end}
		at = step.end
		if i := slices.Index(used[:p.n], step.donor); i >= 0 {
			if twice < 0 {
				twice, cut = step.donor, p.stages[i].End
			}
			p.n, stage.Start = i, p.stages[i].Start
		}
		used[p.n], p.stages[p.n] = step.donor, stage
		p.n++
	}
	for i := range p.n {
		d := group[used[i]]
		p.micros += d.stagePrice(p.stages[i], layers)
		p.maintainers += d.cost()
	}
	return p, twice, cut
}
