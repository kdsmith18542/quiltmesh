package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/warmroute"
	"runtime"
)

func testDonor(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return identity.NodeID(pub)
}

func TestQMRouteCLIPlanAndReplan(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Add(time.Minute)
	d1, d2, d3 := testDonor(t), testDonor(t), testDonor(t)
	manifest := "man:" + strings.Repeat("ab", 32)
	req := warmroute.PlanRequest{
		Manifest: manifest, Mode: warmroute.ModePipeline,
		Stages: []warmroute.StageRequirement{
			{ID: "embed", MemoryBytes: 100, ContextLen: 128, Batch: 1},
			{ID: "layers", MemoryBytes: 100, ContextLen: 128, Batch: 1},
		},
	}
	entry := func(donor, stage string, rtt uint64) warmroute.RouteEntry {
		return warmroute.RouteEntry{
			Manifest: manifest, DonorID: donor,
			RelayURL: "https://relay.example:443", RelayTicket: "relay-ticket-0123456789",
			Stage: stage, MemoryBytes: 512, ContextMax: 2048, MaxBatch: 4,
			RTTMs: rtt, BandwidthMbps: 20,
			LeaseExpires: now.Add(time.Minute), ExpiresAt: now.Add(time.Minute),
		}
	}
	routes := []warmroute.RouteEntry{
		entry(d1, "embed", 1), entry(d1, "layers", 1),
		entry(d2, "embed", 5), entry(d2, "layers", 5),
		entry(d3, "embed", 9), entry(d3, "layers", 9),
	}
	writeJSON := func(name string, v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	reqPath := writeJSON("request.json", req)
	routesPath := writeJSON("routes.json", routes)
	planPath := filepath.Join(dir, "plan.json")
	var out, errBuf bytes.Buffer
	if err := run([]string{"plan", "-request", reqPath, "-routes", routesPath, "-out", planPath}, &out, &errBuf); err != nil {
		t.Fatalf("plan: %v stderr=%s", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "wrote "+planPath) {
		t.Fatalf("plan output = %s", out.String())
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(planPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("plan file mode = %v err=%v", info.Mode().Perm(), err)
		}
	}
	raw, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	var plan warmroute.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Manifest != manifest || plan.Mode != warmroute.ModePipeline || len(plan.Routes) != 2 {
		t.Fatalf("plan = %+v", plan)
	}
	first := map[string]string{}
	for _, r := range plan.Routes {
		first[r.Stage] = r.Entry.DonorID
	}
	if first["embed"] != d1 || first["layers"] != d2 {
		t.Fatalf("initial donors = %v", first)
	}
	var planOut bytes.Buffer
	if err := run([]string{"replan", "-request", reqPath, "-routes", routesPath,
		"-previous", planPath, "-failed-stage", "layers"}, &planOut, &errBuf); err != nil {
		t.Fatalf("replan: %v", err)
	}
	var replanned warmroute.Plan
	if err := json.Unmarshal(planOut.Bytes(), &replanned); err != nil {
		t.Fatal(err)
	}
	for _, r := range replanned.Routes {
		if r.Stage == "layers" && r.Entry.DonorID == first["layers"] {
			t.Fatalf("replan reused failed stage donor: %+v", replanned.Routes)
		}
	}
	// Version and invalid invocations fail closed.
	var versionOut bytes.Buffer
	if err := run([]string{"version"}, &versionOut, &errBuf); err != nil || !strings.Contains(versionOut.String(), "qm-route") {
		t.Fatalf("version = %q err=%v", versionOut.String(), err)
	}
	badReq := writeJSON("bad.json", map[string]any{"manifest": manifest})
	for _, args := range [][]string{
		nil,
		{"bogus"},
		{"plan", "-request", reqPath},
		{"plan", "-request", badReq, "-routes", routesPath},
		{"plan", "-request", reqPath, "-routes", routesPath, "extra"},
	} {
		if err := run(args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted invalid args %v", args)
		}
	}
}

func TestQMRouteCLITrackerDiscovery(t *testing.T) {
	now := time.Now().UTC()
	manifest := "man:" + strings.Repeat("cd", 32)
	req := warmroute.PlanRequest{
		Manifest: manifest, Mode: warmroute.ModeWhole,
		Stages: []warmroute.StageRequirement{{ID: "layers-0", MemoryBytes: 128, ContextLen: 512, Batch: 1}},
	}
	dir := t.TempDir()
	reqRaw, _ := json.Marshal(req)
	reqPath := filepath.Join(dir, "request.json")
	if err := os.WriteFile(reqPath, reqRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	tr := tracker.New(time.Hour, 1800)
	srv := httptest.NewServer(tr.Handler())
	defer srv.Close()
	cli := tracker.NewClient(srv.URL, srv.Client())
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	hint := tracker.RouteHint{
		Manifest: manifest, Stage: "layers-0",
		RelayURL: "https://relay.example:443", RelayTicket: "relay-ticket-0123456789",
		SessionID: "session-route-0001", CapsClass: "cpu-small", Loaded: true,
		MemoryBytes: 4096, ContextMax: 4096, MaxBatch: 8, RTTMs: 5, BandwidthMbps: 20,
		LeaseExpiresMs: now.Add(time.Minute).UnixMilli(),
		ExpiresAtMs:    now.Add(2 * time.Minute).UnixMilli(),
	}
	signed, err := tracker.SignRouteAnnounce(hint, key, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.AnnounceRoute(context.Background(), signed); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if err := run([]string{"plan", "-request", reqPath, "-tracker", srv.URL}, &out, &errBuf); err != nil {
		t.Fatalf("discover plan: %v stderr=%s", err, errBuf.String())
	}
	var plan warmroute.Plan
	if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Routes) != 1 || plan.Routes[0].Entry.SessionID != "session-route-0001" ||
		plan.Routes[0].Entry.CapsClass != "cpu-small" {
		t.Fatalf("discovered plan = %+v", plan)
	}
	// Both explicit routes and tracker discovery can be combined; unreachable
	// trackers fail closed.
	if err := run([]string{"plan", "-request", reqPath, "-routes", reqPath, "-tracker", srv.URL}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted invalid routes JSON combined with tracker")
	}
	closed := httptest.NewServer(tr.Handler())
	closedURL := closed.URL
	closed.Close()
	if err := run([]string{"plan", "-request", reqPath, "-tracker", closedURL}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted unreachable tracker")
	}
}
