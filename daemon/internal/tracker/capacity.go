package tracker

import (
	"context"
	"net/http"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
)

// capacityTTL is how long a counted capacity is served.
const capacityTTL = 3 * time.Second

// CapacityModel is how well donors cover one shared model.
type CapacityModel struct {
	Manifest string `json:"manifest"`
	Layers   int    `json:"layers"`
	Covered  int    `json:"covered"` // layers held by a helping or busy donor
	Free     bool   `json:"free"`    // donors nobody holds can answer now
	Waiting  int    `json:"waiting"` // people in line
	Needed   int    `json:"needed"`  // estimate of donors still missing
}

// CapacityDonors counts donor PCs by state.
type CapacityDonors struct {
	Helping  int `json:"helping"`
	Busy     int `json:"busy"`
	Fetching int `json:"fetching"`
	Waiting  int `json:"waiting"`
}

// Capacity is returned by GET /v0/capacity. It identifies no donor.
type Capacity struct {
	Models []CapacityModel `json:"models"`
	Donors CapacityDonors  `json:"donors"`
}

// currentCapacity returns the capacity, counted at most every capacityTTL.
// Callers wait for a count in progress instead of starting another.
func (t *Tracker) currentCapacity() Capacity {
	t.capacityMu.Lock()
	defer t.capacityMu.Unlock()
	now := t.now().UTC()
	if age := now.Sub(t.capacityAt); age >= 0 && age < capacityTTL {
		return t.capacity
	}
	t.capacity, t.capacityAt = countCapacity(t.capacityState(now)), now
	return t.capacity
}

func (t *Tracker) capacityState(now time.Time) (models []chainplan.Model, donors []chainDonor, waiting map[string]int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	waiting = map[string]int{}
	for man := range t.lines {
		waiting[man] = t.waitingLocked(man, t.steadyLocked())
	}
	return t.chainModels, t.chainDonorsLocked(now), waiting
}

func countCapacity(models []chainplan.Model, donors []chainDonor, waiting map[string]int) Capacity {
	out := Capacity{Models: make([]CapacityModel, 0, len(models))}
	helping := map[string]bool{}
	for _, d := range donors {
		switch d.state {
		case donorHelping:
			helping[d.id] = true
		case donorBusy:
			out.Donors.Busy++
		case donorFetching:
			out.Donors.Fetching++
		case donorWaiting:
			out.Donors.Waiting++
		}
	}
	out.Donors.Helping = len(helping)
	for _, m := range models {
		var held []chainplan.Coverage
		var listed []chainplan.Donor
		layers := make([]bool, m.Layers)
		for _, d := range donors {
			if d.run.Manifest != m.Manifest {
				continue
			}
			held = append(held, chainplan.Coverage{Run: d.run, Volunteer: !d.maintainer})
			for i := d.run.Start; i < d.run.End; i++ {
				layers[i] = true
			}
			if d.free() {
				listed = append(listed, d.planned())
			}
		}
		c := CapacityModel{Manifest: m.Manifest, Layers: m.Layers, Waiting: waiting[m.Manifest], Needed: chainplan.Needed(m, held)}
		for _, ok := range layers {
			if ok {
				c.Covered++
			}
		}
		_, c.Free = chainplan.Route(m.Layers, listed)
		out.Models = append(out.Models, c)
	}
	return out
}

func (t *Tracker) handleCapacity(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, t.currentCapacity())
}

// Capacity asks the tracker how well donors cover the shared models.
func (c *Client) Capacity(ctx context.Context) (Capacity, error) {
	var resp Capacity
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v0/capacity", nil)
	if err != nil {
		return resp, err
	}
	return resp, c.doJSON(hreq, &resp)
}
