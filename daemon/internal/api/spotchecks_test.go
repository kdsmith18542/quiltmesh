package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
)

type fakeSpotReporter struct {
	stats   audit.SpotStats
	results []audit.SpotResult
	limits  []int
}

func (f *fakeSpotReporter) Stats() audit.SpotStats { return f.stats }
func (f *fakeSpotReporter) Results(limit int) []audit.SpotResult {
	f.limits = append(f.limits, limit)
	if len(f.results) > limit {
		return f.results[:limit]
	}
	return f.results
}

type fakeStageSpotReporter struct {
	stats   audit.StageSpotStats
	results []audit.StageSpotResult
	limits  []int
}

func (f *fakeStageSpotReporter) Stats() audit.StageSpotStats { return f.stats }
func (f *fakeStageSpotReporter) Results(limit int) []audit.StageSpotResult {
	f.limits = append(f.limits, limit)
	if len(f.results) > limit {
		return f.results[:limit]
	}
	return f.results
}

func TestSpotCheckEndpointAndStatusMetadataOnly(t *testing.T) {
	env := setup(t)
	h := env.srv.Handler()
	if w := request(h, http.MethodGet, "/api/spot-checks", ""); w.Code != http.StatusNotFound {
		t.Fatalf("disabled spot-check endpoint = %d", w.Code)
	}
	fake := &fakeSpotReporter{
		stats: audit.SpotStats{Scheduled: 3, Passed: 2, Failed: 1, Errors: 0, Dropped: 0, NoData: 0},
		results: []audit.SpotResult{{
			Manifest: "man:" + strings.Repeat("a", 64),
			Stage:    "model", Donor: "ed25519:test", Lease: "lease-" + strings.Repeat("b", 32),
			Steps: 30, CheckedSteps: 1, ReplayDonor: "ed25519:replay",
			Outcome: "failed", Reason: "top_token_mismatch", Attempts: 1,
		}},
	}
	env.srv.spotChecks = fake
	stageFake := &fakeStageSpotReporter{
		stats: audit.StageSpotStats{Scheduled: 2, Passed: 1, Failed: 1},
		results: []audit.StageSpotResult{{
			Manifest: "man:" + strings.Repeat("a", 64), Stage: "layer-0",
			Donor: "ed25519:test", Lease: "lease-" + strings.Repeat("c", 32),
			ReplayDonor: "ed25519:replay", Outcome: "failed", Reason: "hidden_state_divergence",
			CheckedTensors: 1, MinCosine: 0.5, Attempts: 1,
		}},
	}
	env.srv.stageSpotChecks = stageFake
	w := request(h, http.MethodGet, "/api/spot-checks?limit=10", "")
	if w.Code != http.StatusOK {
		t.Fatalf("spot-check endpoint = %d %s", w.Code, w.Body)
	}
	if len(fake.limits) != 1 || fake.limits[0] != 10 {
		t.Fatalf("spot-check limits = %v", fake.limits)
	}
	var resp struct {
		Stats        audit.SpotStats         `json:"stats"`
		Results      []audit.SpotResult      `json:"results"`
		StageStats   audit.StageSpotStats    `json:"stageStats"`
		StageResults []audit.StageSpotResult `json:"stageResults"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Stats.Scheduled != 3 || len(resp.Results) != 1 || resp.Results[0].Outcome != "failed" ||
		resp.Results[0].Reason != "top_token_mismatch" || resp.StageStats.Scheduled != 2 ||
		len(resp.StageResults) != 1 || resp.StageResults[0].Outcome != "failed" ||
		resp.StageResults[0].Reason != "hidden_state_divergence" || len(stageFake.limits) != 1 {
		t.Fatalf("spot-check response = %+v", resp)
	}
	for _, bad := range []string{"limit=0", "limit=101", "limit=x"} {
		if w := request(h, http.MethodGet, "/api/spot-checks?"+bad, ""); w.Code != http.StatusBadRequest {
			t.Fatalf("bad spot-check query %q = %d", bad, w.Code)
		}
	}
	status := request(h, http.MethodGet, "/api/status", "")
	if status.Code != http.StatusOK {
		t.Fatalf("status = %d", status.Code)
	}
	var statusBody struct {
		SpotChecks      audit.SpotStats      `json:"spotChecks"`
		StageSpotChecks audit.StageSpotStats `json:"stageSpotChecks"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &statusBody); err != nil {
		t.Fatal(err)
	}
	if statusBody.SpotChecks.Scheduled != 3 || statusBody.SpotChecks.Failed != 1 ||
		statusBody.StageSpotChecks.Scheduled != 2 || statusBody.StageSpotChecks.Failed != 1 {
		t.Fatalf("status spotChecks = %+v stage=%+v", statusBody.SpotChecks, statusBody.StageSpotChecks)
	}
	if strings.Contains(w.Body.String(), "promptTokens") || strings.Contains(w.Body.String(), "logprobs") {
		t.Fatalf("spot-check API leaked replay material: %s", w.Body)
	}
}
