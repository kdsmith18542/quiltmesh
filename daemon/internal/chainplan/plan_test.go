package chainplan

import (
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const mib = 1 << 20

// equal36 is a model of 36 equal layers with small ends.
func equal36(manifest string) Model {
	m := Model{Manifest: manifest, Layers: 36, EmbedBytes: 50 * mib, HeadBytes: 60 * mib}
	for range m.Layers {
		m.LayerBytes = append(m.LayerBytes, 100*mib)
	}
	return m
}

func vol(start, end int) Coverage {
	return Coverage{Run: Run{Manifest: "a", Start: start, End: end}, Volunteer: true}
}

func maint(start, end int) Coverage {
	return Coverage{Run: Run{Manifest: "a", Start: start, End: end}}
}

// deep is n volunteers on every layer of the model.
func deep(manifest string, n int) []Coverage {
	return slices.Repeat([]Coverage{{Run: Run{manifest, 0, 36}, Volunteer: true}}, n)
}

// everything is more memory than any run needs.
const everything = 1 << 62

func wantRun(t *testing.T, got Run, reason Reason, want Run) {
	t.Helper()
	if reason != "" || got != want {
		t.Fatalf("got %+v %q, want %+v", got, reason, want)
	}
}

func wantReason(t *testing.T, got Run, reason, want Reason) {
	t.Helper()
	if reason != want || got != (Run{}) {
		t.Fatalf("got %+v %q, want %q", got, reason, want)
	}
}

func TestAssignFillsTheGapFirst(t *testing.T) {
	m := equal36("a")
	got, reason := Assign([]Model{m}, []Coverage{vol(0, 18), vol(0, 18)}, Room{Memory: m.RunCost(18, 36)}, nil)
	wantRun(t, got, reason, Run{"a", 18, 36})
}

// The longest run lies in the middle, where no ends are paid for. Two donors
// that can hold the model between them must not leave a gap for a third.
func TestAssignTwoDonorsLeaveNoGap(t *testing.T) {
	models, err := Models()
	if err != nil {
		t.Fatal(err)
	}
	m := models[slices.IndexFunc(models, func(m Model) bool { return m.Layers == 36 })]
	room := Room{Memory: 4 << 30}
	var covered []Coverage
	for copies := 1; copies <= 2; copies++ {
		for range 2 {
			run, reason := Assign([]Model{m}, covered, room, nil)
			if reason != "" {
				t.Fatal(reason)
			}
			covered = append(covered, Coverage{Run: run, Volunteer: true})
		}
		if got := slices.Min(depths(m, covered, true)); got != copies {
			t.Fatalf("after %d donors some layer has %d, want %d: %+v", len(covered), got, copies, covered)
		}
	}
}

func TestAssignNeverGivesTheWholeModel(t *testing.T) {
	got, reason := Assign([]Model{equal36("a")}, nil, Room{Memory: everything}, nil)
	wantRun(t, got, reason, Run{"a", 0, 35})
}

func TestAssignTooSmall(t *testing.T) {
	m := equal36("a")
	got, reason := Assign([]Model{m}, nil, Room{Memory: m.RunCost(5, 10) - 1}, nil)
	wantReason(t, got, reason, TooSmall)
}

func TestAssignTakesTheFirstAffordableModel(t *testing.T) {
	big := equal36("big")
	for i := range big.LayerBytes {
		big.LayerBytes[i] *= 10
	}
	small := equal36("a")
	got, reason := Assign([]Model{big, small}, nil, Room{Memory: small.RunCost(0, 5)}, nil)
	wantRun(t, got, reason, Run{"a", 0, 5})

	// Extra copies of the affordable model come after every first pass.
	got, reason = Assign([]Model{big, small}, deep("a", 2), Room{Memory: small.RunCost(0, 5)}, nil)
	wantRun(t, got, reason, Run{"a", 0, 5})
	got, reason = Assign([]Model{big, small}, deep("a", maxVolunteers), Room{Memory: small.RunCost(0, 5)}, nil)
	wantReason(t, got, reason, NoNeed)
}

func TestAssignFillsEveryModelTwoDeepBeforeExtraCopies(t *testing.T) {
	a, b := equal36("a"), equal36("b")
	got, reason := Assign([]Model{a, b}, deep("a", 2), Room{Memory: a.RunCost(0, 5)}, nil)
	wantRun(t, got, reason, Run{"b", 0, 5})
	got, reason = Assign([]Model{a, b}, append(deep("a", 2), deep("b", 2)...), Room{Memory: a.RunCost(0, 5)}, nil)
	wantRun(t, got, reason, Run{"a", 0, 5})
}

func TestAssignKeepsTheHeldRun(t *testing.T) {
	m := equal36("a")
	held := Run{"a", 3, 11}
	for _, covered := range [][]Coverage{nil, {vol(0, 36), vol(0, 36)}} {
		got, reason := Assign([]Model{m}, covered, Room{Memory: m.RunCost(3, 11)}, &held)
		wantRun(t, got, reason, held)
	}
}

func TestAssignIgnoresAnInvalidHeldRun(t *testing.T) {
	m := equal36("a")
	covered := deep("a", maxVolunteers)
	for _, held := range []Run{
		{"a", math.MaxInt, math.MinInt + 9}, {"a", math.MinInt, math.MaxInt},
		{"gone", 0, 10}, {"a", -1, 10}, {"a", 30, 37}, {"a", 10, 10},
		{"a", 10, 5}, {"a", 0, 4}, {"a", 0, 36}, {"a", 0, 30},
	} {
		got, reason := Assign([]Model{m}, covered, Room{Memory: m.RunCost(0, 10)}, &held)
		wantReason(t, got, reason, NoNeed)
	}
}

func TestAssignMovesOnlyWhenOthersHaveNone(t *testing.T) {
	m := equal36("a")
	held := Run{"a", 0, 10}
	covered := []Coverage{vol(0, 20), vol(0, 20), vol(25, 36), vol(25, 36)}
	got, reason := Assign([]Model{m}, covered, Room{Memory: m.RunCost(0, 10)}, &held)
	if reason != "" || got.Start > 20 || got.End < 25 {
		t.Fatalf("got %+v %q, want a run over 20-25", got, reason)
	}
	// Layer 9 has one other volunteer.
	covered = []Coverage{vol(0, 20), vol(0, 9), vol(10, 20), vol(25, 36), vol(25, 36)}
	got, reason = Assign([]Model{m}, covered, Room{Memory: m.RunCost(0, 10)}, &held)
	wantRun(t, got, reason, held)
}

func TestAssignStaysWhileEveryLayerHasSomeone(t *testing.T) {
	m := equal36("a")
	held := Run{"a", 0, 10}
	covered := []Coverage{vol(0, 20), vol(0, 20), vol(20, 36)}
	got, reason := Assign([]Model{m}, covered, Room{Memory: m.RunCost(0, 10)}, &held)
	wantRun(t, got, reason, held)
}

func TestAssignIgnoresMaintainersForDepth(t *testing.T) {
	m := equal36("a")
	covered := []Coverage{maint(0, 36), maint(0, 36)}
	got, reason := Assign([]Model{m}, covered, Room{Memory: m.RunCost(0, 5)}, nil)
	wantRun(t, got, reason, Run{"a", 0, 5})
}

func TestAssignIgnoresInvalidCoverage(t *testing.T) {
	m := equal36("a")
	covered := []Coverage{vol(-5, 36), vol(0, 99), vol(20, 10)}
	got, reason := Assign([]Model{m}, covered, Room{Memory: m.RunCost(0, 5)}, nil)
	wantRun(t, got, reason, Run{"a", 0, 5})
}

func TestAssignNoNeed(t *testing.T) {
	got, reason := Assign([]Model{equal36("a")}, deep("a", maxVolunteers), Room{Memory: everything}, nil)
	wantReason(t, got, reason, NoNeed)
}

func TestAssignAddsCopiesPastTwo(t *testing.T) {
	for _, n := range []int{2, 63, 1000} {
		got, reason := Assign([]Model{equal36("a")}, deep("a", n), Room{Memory: everything}, nil)
		wantRun(t, got, reason, Run{"a", 0, 35})
	}
}

// Once every layer has its copies, a donor takes fewer layers for more chats.
func TestAssignExtraCopiesLeaveRoomForChats(t *testing.T) {
	m := equal36("a")
	m.KVHeads, m.KVHeadDim = 8, 128
	memory := m.RunCost(0, 20)
	got, reason := Assign([]Model{m}, nil, Room{Memory: memory}, nil)
	wantRun(t, got, reason, Run{"a", 0, 20})
	got, reason = Assign([]Model{m}, deep("a", 2), Room{Memory: memory}, nil)
	if n := got.End - got.Start; reason != "" || n >= 20 || m.PlacesCost(got.Start, got.End, Places) > memory {
		t.Fatalf("got %+v %q", got, reason)
	}
	// One that has room for a single chat only helps as well.
	small := m.RunCost(10, 10+m.MinRun())
	if got, reason = Assign([]Model{m}, deep("a", 2), Room{Memory: small}, nil); reason != "" {
		t.Fatalf("got %+v %q", got, reason)
	}
}

func TestAssignKeepsTheHeldRunWhenMovingFillsNothing(t *testing.T) {
	// The only empty layer is the last, and its head is out of reach.
	m := equal36("a")
	m.HeadBytes = 5000 * mib
	held := Run{"a", 3, 13}
	got, reason := Assign([]Model{m}, []Coverage{vol(0, 35), vol(0, 35)}, Room{Memory: m.RunCost(0, 10)}, &held)
	wantRun(t, got, reason, held)
}

func TestAssignMovesBetweenModels(t *testing.T) {
	a, b := equal36("a"), equal36("b")
	held := Run{"a", 0, 10}
	memory := a.RunCost(0, 10)

	got, reason := Assign([]Model{a, b}, deep("a", 2), Room{Memory: memory}, &held)
	wantRun(t, got, reason, Run{"b", 0, 10})

	// The replacement would be a second copy in the first model.
	covered := []Coverage{vol(0, 20), vol(0, 20), vol(20, 36)}
	got, reason = Assign([]Model{a, b}, covered, Room{Memory: memory}, &held)
	wantRun(t, got, reason, held)

	// The empty model is out of reach.
	for i := range b.LayerBytes {
		b.LayerBytes[i] *= 100
	}
	got, reason = Assign([]Model{a, b}, deep("a", 2), Room{Memory: memory}, &held)
	wantRun(t, got, reason, held)
}

// Identical donors joining one by one spread over the layers they can reach.
//
// A donor's run always holds a layer at the lowest depth of any reachable
// layer, so no run is given twice while that depth stays the same. When the
// lowest depth is low, a run has been given at most low+1 times, and a layer in
// k runs is at most k*(low+1) deep. Each depth takes at most one donor per run,
// so n donors reach a lowest depth of at least n/runs.
func TestAssignSpreadsIdenticalDonors(t *testing.T) {
	models, err := Models()
	if err != nil {
		t.Fatal(err)
	}
	m := models[0]
	const donors = 20
	for _, memory := range []uint64{6 << 28, 3 << 29} {
		runs := m.candidates(Room{Memory: memory})
		in := depths(m, coverageOf(runs), true)
		var covered []Coverage
		for range donors {
			run, reason := Assign([]Model{m}, covered, Room{Memory: memory}, nil)
			if reason != "" {
				t.Fatal(reason)
			}
			covered = append(covered, Coverage{Run: run, Volunteer: true})
		}
		var reached []int
		for i, d := range depths(m, covered, true) {
			if in[i] > 0 {
				reached = append(reached, d)
			}
		}
		k, low, high := slices.Max(in), slices.Min(reached), slices.Max(reached)
		t.Logf("%d bytes: %d runs, k=%d, depths %d to %d", memory, len(runs), k, low, high)
		if k != 2 || low < donors/len(runs) || high > k*(low+1) {
			t.Errorf("%d bytes: k=%d, depths %d to %d: %v", memory, k, low, high, reached)
		}
	}
}

func coverageOf(runs []Run) []Coverage {
	var out []Coverage
	for _, r := range runs {
		out = append(out, Coverage{Run: r, Volunteer: true})
	}
	return out
}

func checkPlan(t *testing.T, layers int, donors []Donor, plan []Stage) {
	t.Helper()
	if len(plan) < 2 || len(plan) > MaxStages {
		t.Fatalf("%d stages: %+v", len(plan), plan)
	}
	at, seen := 0, map[string]bool{}
	relays := map[string]int{}
	for _, s := range plan {
		if s.Start != at || s.End <= s.Start || seen[s.DonorID] {
			t.Fatalf("bad stage %+v in %+v", s, plan)
		}
		at, seen[s.DonorID] = s.End, true
		on := map[string]bool{}
		for _, d := range donors {
			if d.ID == s.DonorID && d.Start >= 0 && d.End <= layers && d.Start <= s.Start && s.End <= d.End {
				on[d.RelayURL] = true
			}
		}
		for r := range on {
			relays[r]++
		}
	}
	if at != layers {
		t.Fatalf("ends at %d: %+v", at, plan)
	}
	for _, n := range relays {
		if n == len(plan) {
			return
		}
	}
	t.Fatalf("no one relay has every stage: %+v of %+v", plan, donors)
}

func wantPlan(t *testing.T, donors []Donor, want ...Stage) {
	t.Helper()
	got, ok := Route(36, donors)
	if !ok || !slices.Equal(got, want) {
		t.Fatalf("got %+v %v, want %+v", got, ok, want)
	}
	checkPlan(t, 36, donors, got)
}

func wantNoRoute(t *testing.T, donors []Donor) {
	t.Helper()
	if got, ok := Route(36, donors); ok {
		t.Fatalf("got %+v", got)
	}
}

func TestShortRunsJoinWithinEightStages(t *testing.T) {
	m := equal36("a")
	memory := max(m.RunCost(0, 5), m.RunCost(31, 36))
	var covered []Coverage
	var donors []Donor
	for i := range 2 * MaxStages {
		run, reason := Assign([]Model{m}, covered, Room{Memory: memory}, nil)
		if reason != "" || run.End-run.Start != m.MinRun() {
			t.Fatalf("donor %d: %+v %q", i, run, reason)
		}
		covered = append(covered, Coverage{Run: run, Volunteer: true})
		donors = append(donors, Donor{ID: fmt.Sprint(i), Start: run.Start, End: run.End})
		if plan, ok := Route(m.Layers, donors); ok {
			checkPlan(t, m.Layers, donors, plan)
			return
		}
	}
	t.Fatalf("no route: %+v", donors)
}

func TestRoutePrefersFewStagesThenVolunteers(t *testing.T) {
	// Two maintainer stages beat three volunteer stages.
	wantPlan(t, []Donor{
		{ID: "a", Start: 0, End: 12}, {ID: "b", Start: 12, End: 24}, {ID: "c", Start: 24, End: 36},
		{ID: "m", Start: 0, End: 18, Maintainer: true}, {ID: "n", Start: 18, End: 36, Maintainer: true},
	}, Stage{"m", 0, 18}, Stage{"n", 18, 36})

	// At equal stages the volunteers win over lower IDs.
	wantPlan(t, []Donor{
		{ID: "a", Start: 0, End: 18, Maintainer: true}, {ID: "b", Start: 18, End: 36, Maintainer: true},
		{ID: "c", Start: 0, End: 18}, {ID: "d", Start: 18, End: 36},
	}, Stage{"c", 0, 18}, Stage{"d", 18, 36})

	// Across relays: fewer maintainers, then donor ID.
	wantPlan(t, []Donor{
		{ID: "a", RelayURL: "r1", Start: 0, End: 18}, {ID: "b", RelayURL: "r1", Start: 18, End: 36, Maintainer: true},
		{ID: "e", RelayURL: "r3", Start: 0, End: 18}, {ID: "f", RelayURL: "r3", Start: 18, End: 36},
		{ID: "c", RelayURL: "r2", Start: 0, End: 18}, {ID: "d", RelayURL: "r2", Start: 18, End: 36},
	}, Stage{"c", 0, 18}, Stage{"d", 18, 36})
}

func TestRouteJoinsOverlappingRanges(t *testing.T) {
	wantPlan(t, []Donor{{ID: "a", Start: 0, End: 20}, {ID: "b", Start: 15, End: 36}},
		Stage{"a", 0, 20}, Stage{"b", 20, 36})
}

func TestRouteRefusesGapsRepeatsAndMixedRelays(t *testing.T) {
	wantNoRoute(t, []Donor{{ID: "a", Start: 0, End: 17}, {ID: "b", Start: 18, End: 36}})
	wantNoRoute(t, []Donor{{ID: "a", RelayURL: "r1", Start: 0, End: 18}, {ID: "b", RelayURL: "r2", Start: 18, End: 36}})
	// One donor listed twice is one donor.
	wantNoRoute(t, []Donor{{ID: "a", Start: 0, End: 18}, {ID: "a", Start: 18, End: 36}})
	// Nine stages.
	var nine []Donor
	for i := range 9 {
		nine = append(nine, Donor{ID: fmt.Sprint(i), Start: 4 * i, End: 4*i + 4})
	}
	wantNoRoute(t, nine)
	wantNoRoute(t, nil)
}

func TestRouteNeedsTwoDonors(t *testing.T) {
	wantNoRoute(t, []Donor{{ID: "a", Start: 0, End: 36}})
	// A full claim with only a middle donor beside it.
	wantNoRoute(t, []Donor{{ID: "a", Start: 0, End: 36}, {ID: "b", Start: 10, End: 20}})
}

func TestRouteWithAFullRangeDonor(t *testing.T) {
	// The full claim does not hide the other two.
	donors := []Donor{{ID: "0", Start: 0, End: 36}, {ID: "a", Start: 0, End: 18}, {ID: "b", Start: 18, End: 36}}
	got, ok := Route(36, donors)
	if !ok || len(got) != 2 {
		t.Fatalf("%+v %v", got, ok)
	}
	checkPlan(t, 36, donors, got)

	donors = []Donor{{ID: "a", Start: 0, End: 36, Maintainer: true}, {ID: "b", Start: 0, End: 18}, {ID: "c", Start: 18, End: 36}}
	wantPlan(t, donors, Stage{"b", 0, 18}, Stage{"c", 18, 36})
}

func TestRouteIgnoresInvalidRanges(t *testing.T) {
	bad := []Donor{
		{ID: "0", Start: -1, End: 36}, {ID: "1", Start: 0, End: 37},
		{ID: "2", Start: 30, End: 20}, {ID: "3", Start: 18, End: 18},
	}
	wantNoRoute(t, bad)
	wantPlan(t, append(bad, Donor{ID: "a", Start: 0, End: 18}, Donor{ID: "b", Start: 18, End: 36}),
		Stage{"a", 0, 18}, Stage{"b", 18, 36})
}

// spreads puts 1,024 donors on many relays, as groups with a gap at layer 12
// (no route) or as complete chains of 3 or 8 stages.
var spreads = []struct {
	name   string
	relays int
	ranges [][2]int
}{
	{"gap/relays=1", 1, [][2]int{{0, 12}, {13, 24}, {24, 36}}},
	{"gap/relays=341", 341, [][2]int{{0, 12}, {13, 24}, {24, 36}}},
	{"gap/relays=1024", 1024, [][2]int{{0, 12}, {13, 24}, {24, 36}}},
	{"3stages/relays=1", 1, [][2]int{{0, 12}, {12, 24}, {24, 36}}},
	{"3stages/relays=341", 341, [][2]int{{0, 12}, {12, 24}, {24, 36}}},
	{"8stages/relays=128", 128, [][2]int{{0, 5}, {5, 10}, {10, 15}, {15, 20}, {20, 25}, {25, 30}, {30, 35}, {35, 36}}},
}

// Announcers choose relay URLs, so their number must not drive the cost.
func spread(relays int, ranges [][2]int) []Donor {
	donors := make([]Donor, 1024)
	for i := range donors {
		r := ranges[i/relays%len(ranges)]
		donors[i] = Donor{ID: fmt.Sprint(i), RelayURL: fmt.Sprint("relay", i%relays), Start: r[0], End: r[1]}
	}
	return donors
}

func TestRouteAllocationsAreBounded(t *testing.T) {
	for _, c := range spreads {
		donors := spread(c.relays, c.ranges)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, ok := Route(36, donors)
		runtime.ReadMemStats(&after)
		bytes, allocs := after.TotalAlloc-before.TotalAlloc, after.Mallocs-before.Mallocs
		t.Logf("%s: route %v, %d bytes, %d allocations", c.name, ok, bytes, allocs)
		if ok == strings.HasPrefix(c.name, "gap") || bytes > 4*mib || allocs > 100 {
			t.Errorf("%s: route %v, %d bytes, %d allocations", c.name, ok, bytes, allocs)
		}
	}
}

func BenchmarkRoute(b *testing.B) {
	for _, c := range spreads {
		donors := spread(c.relays, c.ranges)
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				Route(36, donors)
			}
		})
	}
}

// cheapest is an exhaustive search for the fewest stages and then the fewest
// maintainers.
func cheapest(layers int, donors []Donor) (stages, maintainers int, ok bool) {
	used := make([]bool, len(donors))
	var walk func(relay string, at, n, m int)
	walk = func(relay string, at, n, m int) {
		if at == layers {
			if n >= 2 && (!ok || n < stages || n == stages && m < maintainers) {
				stages, maintainers, ok = n, m, true
			}
			return
		}
		if n == MaxStages {
			return
		}
		for i, d := range donors {
			if used[i] || d.RelayURL != relay || d.Start < 0 || d.End > layers || d.Start > at || d.End <= at {
				continue
			}
			used[i] = true
			extra := 0
			if d.Maintainer {
				extra = 1
			}
			for end := at + 1; end <= d.End; end++ {
				walk(relay, end, n+1, m+extra)
			}
			used[i] = false
		}
	}
	for _, r := range []string{"r1", "r2"} {
		walk(r, 0, 0, 0)
	}
	return
}

func TestRouteProperty(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	routes, long := 0, 0
	for range 3000 {
		layers := 2 + r.Intn(11) // up to 12, past MaxStages
		donors := make([]Donor, r.Intn(12))
		for i := range donors {
			start := r.Intn(layers+2) - 1
			donors[i] = Donor{
				ID: fmt.Sprint(i), RelayURL: []string{"r1", "r1", "r1", "r2"}[r.Intn(4)],
				Start: start, End: start + r.Intn(layers-start+2), Maintainer: r.Intn(4) == 0,
			}
		}
		stages, maintainers, want := cheapest(layers, donors)
		plan, ok := Route(layers, donors)
		if ok != want {
			t.Fatalf("Route(%d, %+v) = %+v %v, want %v", layers, donors, plan, ok, want)
		}
		if !ok {
			continue
		}
		routes++
		if len(plan) > 2 {
			long++
		}
		checkPlan(t, layers, donors, plan)
		m := 0
		for _, s := range plan {
			for _, d := range donors {
				if d.ID == s.DonorID && d.Maintainer {
					m++
				}
			}
		}
		if len(plan) != stages || m != maintainers {
			t.Fatalf("Route(%d, %+v) = %+v, want %d stages, %d maintainers", layers, donors, plan, stages, maintainers)
		}
		shuffled := slices.Clone(donors)
		r.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if again, _ := Route(layers, shuffled); !slices.Equal(again, plan) {
			t.Fatalf("order changes the plan: %+v, %+v", plan, again)
		}
	}
	if routes < 300 || long < 30 {
		t.Fatalf("only %d routes, %d over two stages", routes, long)
	}
}

// A looped model never offers a run that splits its core, even with unlimited
// memory; the core requires one helper unless the prelude or tail is separate.
func TestLoopCandidatesDoNotSplitTheCore(t *testing.T) {
	m := equal36("a")
	m.Layers = 24
	m.LayerBytes = m.LayerBytes[:24]
	m.Loop = &Loop{Start: 6, End: 18, Count: 3}
	m.KVHeads, m.KVHeadDim = 8, 128
	runs := m.candidates(Room{Memory: everything})
	if len(runs) == 0 {
		t.Fatal("no loop candidates")
	}
	for _, r := range runs {
		if err := m.ValidateRun(uint64(r.Start), uint64(r.End)); err != nil {
			t.Fatalf("candidate %+v splits the core: %v", r, err)
		}
	}
	// The core-only helper is offered, and a donor with its memory gets a
	// range that covers the core.
	got, reason := Assign([]Model{m}, nil, Room{Memory: m.RunCost(6, 18)}, nil)
	if reason != "" || got.Start > 6 || got.End < 18 {
		t.Fatalf("core assignment = %+v %q", got, reason)
	}
	if err := m.ValidateRun(uint64(got.Start), uint64(got.End)); err != nil {
		t.Fatalf("assigned run %+v: %v", got, err)
	}
	// Two donors that hold the core together (invalid) do not count as coverage.
	covered := []Coverage{
		{Run: Run{"a", 0, 12}, Volunteer: true},
		{Run: Run{"a", 12, 24}, Volunteer: true},
	}
	if d := depths(m, covered, true); d[6] != 0 || d[18] != 0 {
		t.Fatalf("invalid core-splitting coverage counted: %v", d)
	}
	if got := Needed(m, nil); got <= 0 {
		t.Fatalf("Needed(loop, nil) = %d", got)
	}
}

func TestNeeded(t *testing.T) {
	m := equal36("a")
	for _, c := range []struct {
		covered []Coverage
		want    int
	}{
		{nil, 5},
		{[]Coverage{vol(0, 18)}, 3}, // a 10-layer last run is over 1.5 GiB
		{[]Coverage{vol(0, 20)}, 2},
		{[]Coverage{maint(0, 18), maint(18, 36)}, 0},
		{[]Coverage{vol(0, 36)}, 0},
		{[]Coverage{{Run: Run{"other", 0, 36}, Volunteer: true}, vol(0, 37)}, 5},
	} {
		if got := Needed(m, c.covered); got != c.want {
			t.Errorf("Needed(%+v) = %d, want %d", c.covered, got, c.want)
		}
	}
}

func TestNeededTerminates(t *testing.T) {
	// 1.5 GiB holds no run at all: MinRun pieces.
	m := equal36("a")
	for i := range m.LayerBytes {
		m.LayerBytes[i] = 1 << 30
	}
	if got := Needed(m, nil); got != MaxStages {
		t.Errorf("huge layers: %d", got)
	}
	// Only one layer is too big for 1.5 GiB.
	m = equal36("a")
	m.LayerBytes[20] = 2 << 30
	if got := Needed(m, nil); got < 2 || got > m.Layers {
		t.Errorf("one huge layer: %d", got)
	}
	one := Model{Manifest: "a", Layers: 1, LayerBytes: []uint64{1}}
	if got := Needed(one, nil); got != 1 {
		t.Errorf("one layer: %d", got)
	}
	if got := Needed(Model{}, nil); got != 0 {
		t.Errorf("no layers: %d", got)
	}
}

// A table makes one run need far more disk than the others.
func TestAssignLeavesOutRunsTheDiskCannotHold(t *testing.T) {
	m := equal36("a")
	m.Table, m.TableBytes = &Table{Layer: 1}, 10000*mib
	memory := m.RunCost(0, 5)
	if got, want := DiskNeeded([]Model{m}, memory), m.RunDisk(0, 5); got != want {
		t.Fatalf("disk needed %d, want %d", got, want)
	}
	got, reason := Assign([]Model{m}, nil, Room{Memory: memory}, nil)
	wantRun(t, got, reason, Run{"a", 0, 5})
	got, reason = Assign([]Model{m}, nil, Room{Memory: memory, Disk: m.RunDisk(0, 5)}, nil)
	wantRun(t, got, reason, Run{"a", 0, 5})
	got, reason = Assign([]Model{m}, nil, Room{Memory: memory, Disk: m.RunDisk(0, 5) - 1}, nil)
	wantRun(t, got, reason, Run{"a", 5, 10})

	got, reason = Assign([]Model{m}, nil, Room{Memory: memory, Disk: mib}, nil)
	wantReason(t, got, reason, NoDisk)
	got, reason = Assign([]Model{m}, nil, Room{Memory: mib, Disk: mib}, nil)
	wantReason(t, got, reason, TooSmall)

	// The run it holds is on the disk already.
	held := Run{"a", 0, 5}
	got, reason = Assign([]Model{m}, nil, Room{Memory: memory, Disk: mib}, &held)
	wantRun(t, got, reason, held)
}
