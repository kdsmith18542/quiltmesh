package sharedrequester

import (
	"cmp"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
)

const (
	// maxAvoided leaves room in a tracker's limit of 16 for the donors of a
	// chain that failed, at most 8.
	maxAvoided       = 8
	avoidSlowDonor   = time.Hour
	avoidFailedDonor = 10 * time.Minute
	// slowAnswerGrace is what a donor may need to accept an offer besides its
	// stated round trip, twice over.
	slowAnswerGrace = 50 * time.Millisecond
)

// avoidList holds donors this PC would rather not use again soon: those that
// failed, and those much slower than they state. It is kept in memory only. A
// request leaves them out at first, and uses them if there is no other route.
type avoidList struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (a *avoidList) add(id string, now time.Time, d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.until == nil {
		a.until = map[string]time.Time{}
	}
	if end := now.Add(d); end.After(a.until[id]) {
		a.until[id] = end
	}
	a.pruneLocked(now)
}

func (a *avoidList) pruneLocked(now time.Time) {
	maps.DeleteFunc(a.until, func(_ string, end time.Time) bool {
		return !end.After(now) || end.Sub(now) > avoidSlowDonor // the clock went back
	})
	for len(a.until) > maxAvoided {
		delete(a.until, slices.MinFunc(slices.Collect(maps.Keys(a.until)), func(x, y string) int {
			return cmp.Or(a.until[x].Compare(a.until[y]), cmp.Compare(x, y))
		}))
	}
}

func (a *avoidList) list(now time.Time) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(now)
	return slices.Sorted(maps.Keys(a.until))
}

// checkAnswer avoids a donor whose answer to an offer took far longer than the
// round trip it states allows. An answer crosses this PC's own link to the relay
// at most twice, so what is left was the donor's. Its speed at running layers
// cannot be told apart from its neighbours' and is not checked.
func (s *Service) checkAnswer(route warmroute.RouteEntry, took time.Duration, now time.Time) {
	own := sharednet.RelayRTT(s.HTTP, route.RelayURL)
	if route.RTTMs != 0 && own != 0 && slowAnswer(route.RTTMs, took, own) {
		s.avoid.add(route.DonorID, now, avoidSlowDonor)
	}
}

func slowAnswer(statedMs uint64, took, own time.Duration) bool {
	stated := time.Duration(min(statedMs, 1<<20)) * time.Millisecond
	return took-2*own > 2*stated+slowAnswerGrace
}
