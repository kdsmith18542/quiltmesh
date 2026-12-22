package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/transfer"
)

type fakeSeedReporter struct{ status transfer.SeedStatus }

func (f *fakeSeedReporter) ApplySettings(store.DonationSettings) {}
func (f *fakeSeedReporter) SeedStatus() transfer.SeedStatus      { return f.status }

func TestStatusIncludesRealSeedStatus(t *testing.T) {
	env := setup(t)
	w := request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	var without map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &without); err != nil {
		t.Fatal(err)
	}
	if _, ok := without["seedStatus"]; ok {
		t.Fatal("seedStatus present without a reporter")
	}

	env.srv.seeding = &fakeSeedReporter{status: transfer.SeedStatus{
		State: transfer.SeedStateWaiting, Reason: "idle_not_met", Trackers: 1,
	}}
	w = request(env.srv.Handler(), http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body)
	}
	var resp struct {
		SeedStatus *transfer.SeedStatus `json:"seedStatus"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.SeedStatus == nil || resp.SeedStatus.State != "waiting" || resp.SeedStatus.Reason != "idle_not_met" || resp.SeedStatus.Trackers != 1 {
		t.Fatalf("seedStatus = %+v", resp.SeedStatus)
	}
}
