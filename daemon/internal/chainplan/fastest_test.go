package chainplan

import (
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func planPrice(t *testing.T, layers int, donors []Donor, plan []Stage) int64 {
	t.Helper()
	var sum int64
	for _, s := range plan {
		i := slices.IndexFunc(donors, func(d Donor) bool { return d.ID == s.DonorID && d.Start <= s.Start && d.End >= s.End })
		if i < 0 {
			t.Fatalf("no donor for %+v in %+v", s, donors)
		}
		sum += donors[i].stagePrice(s, layers)
	}
	return sum
}

func wantFastest(t *testing.T, donors []Donor, want ...Stage) {
	t.Helper()
	got, ok := Fastest(36, donors)
	if !ok || !slices.Equal(got, want) {
		t.Fatalf("got %+v %v, want %+v", got, ok, want)
	}
}

func TestFastestPrefersNearDonors(t *testing.T) {
	far := []Donor{{ID: "a", End: 18, RTTMs: 160}, {ID: "b", Start: 18, End: 36, RTTMs: 160}}
	near := []Donor{{ID: "c", End: 18, RTTMs: 20}, {ID: "d", Start: 18, End: 36, RTTMs: 20}}
	wantFastest(t, append(far, near...), Stage{"c", 0, 18}, Stage{"d", 18, 36})
	// Three near donors beat two far ones.
	three := []Donor{{ID: "x", End: 12, RTTMs: 20}, {ID: "y", Start: 12, End: 24, RTTMs: 20}, {ID: "z", Start: 24, End: 36, RTTMs: 20}}
	wantFastest(t, append(far, three...), Stage{"x", 0, 12}, Stage{"y", 12, 24}, Stage{"z", 24, 36})
}

func TestFastestGivesAGPUTheSharedLayers(t *testing.T) {
	wantFastest(t, []Donor{
		{ID: "a", End: 24, RTTMs: 40, Caps: "cpu-small"}, {ID: "b", Start: 12, End: 36, RTTMs: 40, Caps: "gpu-small"},
	}, Stage{"a", 0, 12}, Stage{"b", 12, 36})
}

func TestFastestSpreadsChats(t *testing.T) {
	donors := []Donor{
		{ID: "a", End: 18, RTTMs: 40, Chats: 1}, {ID: "b", Start: 18, End: 36, RTTMs: 40, Chats: 1},
		{ID: "c", End: 18, RTTMs: 40}, {ID: "d", Start: 18, End: 36, RTTMs: 40},
	}
	wantFastest(t, donors, Stage{"c", 0, 18}, Stage{"d", 18, 36})
	// Sharing a near donor is still better than having a very far one alone.
	donors[2].RTTMs, donors[3].RTTMs = 640, 640
	wantFastest(t, donors, Stage{"a", 0, 18}, Stage{"b", 18, 36})
}

// The last stage also turns the result into words, so a GPU takes it.
func TestFastestKeepsASlowDonorOffTheEnd(t *testing.T) {
	// The first pair leaves the slow donor one layer less, but at the end.
	wantFastest(t, []Donor{
		{ID: "a", RelayURL: "r1", End: 19, RTTMs: 40, Caps: "gpu-small"}, {ID: "b", RelayURL: "r1", Start: 19, End: 36, RTTMs: 40, Caps: "cpu-small"},
		{ID: "c", RelayURL: "r2", End: 18, RTTMs: 40, Caps: "cpu-small"}, {ID: "d", RelayURL: "r2", Start: 18, End: 36, RTTMs: 40, Caps: "gpu-small"},
	}, Stage{"c", 0, 18}, Stage{"d", 18, 36})
}

func TestStatingNoRoundTripGainsNothing(t *testing.T) {
	wantFastest(t, []Donor{
		{ID: "a", End: 18}, {ID: "b", Start: 18, End: 36},
		{ID: "c", End: 18, RTTMs: 80}, {ID: "d", Start: 18, End: 36, RTTMs: 80},
	}, Stage{"c", 0, 18}, Stage{"d", 18, 36})
}

func TestFastMaintainersDrawNoChats(t *testing.T) {
	wantFastest(t, []Donor{
		{ID: "a", End: 18, RTTMs: 20, Maintainer: true}, {ID: "b", Start: 18, End: 36, RTTMs: 20, Maintainer: true},
		{ID: "c", End: 18, RTTMs: 160}, {ID: "d", Start: 18, End: 36, RTTMs: 160},
	}, Stage{"c", 0, 18}, Stage{"d", 18, 36})
}

func TestRTTSteps(t *testing.T) {
	for ms, want := range map[float64]uint64{0.1: 20, 20: 20, 20.1: 40, 170: 320, 5000: 640} {
		if got := RTTStep(ms); got != want {
			t.Errorf("RTTStep(%v) = %d, want %d", ms, got, want)
		}
	}
	for _, c := range []struct {
		held uint64
		ms   float64
		want uint64
	}{{0, 45, 80}, {40, 45, 40}, {40, 51, 80}, {80, 35, 80}, {80, 31, 40}, {640, 9000, 640}} {
		if got := KeepRTTStep(c.held, c.ms); got != c.want {
			t.Errorf("KeepRTTStep(%d, %v) = %d, want %d", c.held, c.ms, got, c.want)
		}
	}
}

// quickest is an exhaustive search for the lowest price.
func quickest(layers int, donors []Donor) (best int64) {
	used := make([]bool, len(donors))
	var walk func(relay string, at, n int, sum int64)
	walk = func(relay string, at, n int, sum int64) {
		if at == layers {
			if n >= 2 && (best == 0 || sum < best) {
				best = sum
			}
			return
		}
		if n == MaxStages || best > 0 && sum >= best {
			return
		}
		for i, d := range donors {
			if used[i] || d.RelayURL != relay || d.Start < 0 || d.End > layers || d.Start > at || d.End <= at {
				continue
			}
			used[i] = true
			for end := at + 1; end <= d.End; end++ {
				walk(relay, end, n+1, sum+d.stagePrice(Stage{Start: at, End: end}, layers))
			}
			used[i] = false
		}
	}
	walk("r1", 0, 0, 0)
	walk("r2", 0, 0, 0)
	return best
}

func TestFastestProperty(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	routes, partial, optimal, slowerThanRoute := 0, 0, 0, 0
	worst := 1.0
	for range 3000 {
		layers := 2 + r.Intn(11)
		donors := make([]Donor, r.Intn(12))
		for i := range donors {
			start := r.Intn(layers+2) - 1
			donors[i] = Donor{
				ID: fmt.Sprint(i), RelayURL: []string{"r1", "r1", "r1", "r2"}[r.Intn(4)],
				Start: start, End: start + r.Intn(layers-start+2), Maintainer: r.Intn(4) == 0,
				RTTMs: append([]uint64{0}, rttSteps[:]...)[r.Intn(7)], Caps: []string{"", "cpu-small", "gpu-small"}[r.Intn(3)], Chats: r.Intn(4) / 2,
			}
		}
		few, want := Route(layers, donors)
		plan, ok := Fastest(layers, donors)
		if ok != want {
			t.Fatalf("Fastest(%d, %+v) = %+v %v, want %v", layers, donors, plan, ok, want)
		}
		if !ok {
			continue
		}
		routes++
		checkPlan(t, layers, donors, plan)
		got, best := planPrice(t, layers, donors, plan), quickest(layers, donors)
		if got < best {
			t.Fatalf("price %d is below the lowest, %d", got, best)
		}
		// Donors are never given, and requesters refuse, the whole model.
		if !slices.ContainsFunc(donors, func(d Donor) bool { return d.Start == 0 && d.End == layers }) {
			partial++
			if got == best {
				optimal++
			}
			worst = max(worst, float64(got)/float64(best))
		}
		if got > planPrice(t, layers, donors, few) {
			slowerThanRoute++
		}
		shuffled := slices.Clone(donors)
		r.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if again, _ := Fastest(layers, shuffled); !slices.Equal(again, plan) {
			t.Fatalf("order changes the plan: %+v, %+v", plan, again)
		}
		for i := range donors {
			donors[i].RTTMs = 0
		}
		if same, _ := Fastest(layers, donors); !slices.Equal(same, few) {
			t.Fatalf("without round trips: %+v, want Route's %+v", same, few)
		}
	}
	t.Logf("%d routes; of %d without a whole-model donor %d were optimal, worst %.3f times the lowest price", routes, partial, optimal, worst)
	if routes < 300 || slowerThanRoute > 0 || optimal < partial*99/100 {
		t.Fatalf("%d routes, %d of %d optimal, %d above Route's", routes, optimal, partial, slowerThanRoute)
	}
}

func timedSpread(relays int, ranges [][2]int) []Donor {
	donors := spread(relays, ranges)
	for i := range donors {
		donors[i].RTTMs = rttSteps[i%len(rttSteps)]
		donors[i].Caps = []string{"cpu-small", "gpu-small"}[i/7%2]
	}
	return donors
}

func TestFastestAllocationsAreBounded(t *testing.T) {
	for _, c := range spreads {
		donors := timedSpread(c.relays, c.ranges)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, ok := Fastest(36, donors)
		runtime.ReadMemStats(&after)
		bytes, allocs := after.TotalAlloc-before.TotalAlloc, after.Mallocs-before.Mallocs
		if ok == strings.HasPrefix(c.name, "gap") || bytes > 4*mib || allocs > 100 {
			t.Errorf("%s: route %v, %d bytes, %d allocations", c.name, ok, bytes, allocs)
		}
	}
}

func BenchmarkFastest(b *testing.B) {
	for _, c := range spreads {
		donors := timedSpread(c.relays, c.ranges)
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				Fastest(36, donors)
			}
		})
	}
}

func TestAgainNeedsEveryDonorOnOneRelay(t *testing.T) {
	stages := []Stage{{"a", 0, 4}, {"b", 4, 8}}
	at := func(id, relay string, start, end int) Donor {
		return Donor{ID: id, RelayURL: relay, Start: start, End: end}
	}
	for name, c := range map[string]struct {
		donors []Donor
		stages []Stage
		want   bool
	}{
		"same donors":       {[]Donor{at("a", "r", 0, 4), at("b", "r", 2, 8)}, stages, true},
		"one of two relays": {[]Donor{at("a", "q", 0, 4), at("a", "r", 0, 4), at("b", "r", 4, 8)}, stages, true},
		"no shared relay":   {[]Donor{at("a", "q", 0, 4), at("b", "r", 4, 8)}, stages, false},
		"one listed twice":  {[]Donor{at("a", "r", 0, 4), at("a", "r", 0, 5)}, stages, false},
		"one has left":      {[]Donor{at("a", "r", 0, 4)}, stages, false},
		"other layers now":  {[]Donor{at("a", "r", 0, 4), at("b", "r", 5, 8)}, stages, false},
		"no route":          {[]Donor{at("a", "r", 0, 8)}, nil, false},
		"a gap":             {[]Donor{at("a", "r", 0, 4), at("b", "r", 4, 8)}, []Stage{{"a", 0, 3}, {"b", 4, 8}}, false},
		"one donor twice":   {[]Donor{at("a", "r", 0, 8)}, []Stage{{"a", 0, 4}, {"a", 4, 8}}, false},
		"ends early":        {[]Donor{at("a", "r", 0, 4), at("b", "r", 4, 8)}, []Stage{{"a", 0, 4}, {"b", 4, 7}}, false},
	} {
		if got := Again(8, c.donors, c.stages); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
