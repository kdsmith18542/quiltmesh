package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/api"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/download"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/hardware"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

const testToken = "secret-token"

// fakeDaemon answers with the daemon's own types, so that a renamed field
// shows up here.
type fakeDaemon struct {
	dir     string
	answers map[string]any // by path; missing paths are 404
	other   []string       // requests that were not authorised GETs
}

func startDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	models, err := chainplan.Models()
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDaemon{dir: t.TempDir()}
	d.answers = map[string]any{
		"/api/status": map[string]any{
			"version": "9.9", "mode": "shared",
			"device":          hardware.Profile{RAMTotalBytes: 32e9, RAMAvailableBytes: 16e9, DiskFreeBytes: 200e9, GPU: "Card", VRAMGb: 8},
			"help":            &api.HelpStatus{State: "helping", Model: "qwen3-8b-q4km", LayerStart: 12, LayerEnd: 19},
			"activeDownloads": 1, "downloaded": 2, "uploadMonth": "2026-12", "uploadBytes": 5e9, "uploadCapBytes": 50e9,
		},
		"/api/shared/capacity": tracker.Capacity{
			Models: []tracker.CapacityModel{
				{Manifest: models[0].Manifest, Layers: 36, Covered: 8, Needed: 7},
				{Manifest: "man:other", Layers: 10, Covered: 10, Free: true},
				{Manifest: models[1].Manifest, Layers: 40, Covered: 40, Waiting: 3},
			},
			Donors: tracker.CapacityDonors{Helping: 1, Waiting: 2},
		},
		"/api/catalog": []api.ModelView{
			{ID: "small", Name: "Small\x1b[31m One", Family: "Tiny", SizeBytes: 640e6, Tags: []string{"Fast"}, Downloaded: true},
			{ID: "big", Name: "Big One", Family: "Large", SizeBytes: 5e9, SharedReady: true},
		},
		"/api/models/big": api.ModelView{ID: "big", Name: "Big One", License: "MIT", RAMGb: 8, VRAMGb: 6.5, SharedReady: true},
		"/api/downloads": map[string]any{
			"jobs":    []download.Job{{ModelID: "big", Status: "downloading", Progress: 42, TotalBytes: 5e9, SpeedMbps: 80}, {ModelID: "small", Status: "done"}},
			"library": []store.LocalModel{{ID: "small", Size: 640e6, Path: "/home/someone/small.gguf"}},
		},
		"/api/settings": store.DonationSettings{SharedMode: true, CPU: true, SharePct: 25, UploadCapPct: 10, DownCapPct: 60, UploadCapBytes: 100e9, DiskCapGb: 20, IdleOnly: true},
		"/api/cache": map[string]any{
			"entries": []cache.Entry{{ID: "piece1", Size: 2e9, LastUsed: time.Unix(1.8e9, 0)}},
			"stats":   cache.Stats{CacheBytes: 2e9, MaxBytes: 20e9, Entries: 1},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+testToken {
			d.other = append(d.other, r.Method+" "+r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, ok := d.answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			body = map[string]string{"error": "not found"}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	d.config(t, map[string]string{"url": srv.URL, "token": testToken}, 0o600)
	return d
}

func (d *fakeDaemon) config(t *testing.T, cfg any, mode os.FileMode) {
	t.Helper()
	raw, _ := json.Marshal(cfg)
	path := filepath.Join(d.dir, "daemon.json")
	if mode == 0o600 {
		if err := securefile.Write(path, raw); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path, raw, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// qm runs one command line and checks that the token stays out of its output.
func (d *fakeDaemon) qm(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errs bytes.Buffer
	code = run(context.Background(), append(args, "--state-dir", d.dir), &out, &errs)
	if strings.Contains(out.String()+errs.String(), testToken) {
		t.Errorf("%v printed the token", args)
	}
	return out.String(), errs.String(), code
}

func TestCommands(t *testing.T) {
	d := startDaemon(t)
	for line, wants := range map[string][]string{
		"status":            {"Shared", "with qwen3-8b-q4km, layers 12–19", "1 active, 2 models", "5.0 GB of 50.0 GB in 2026-12", "Card, 8.0 GB"},
		"capacity":          {"8 of 36", "needs 7 more donors", "unknown model", "ready", "busy, 3 waiting", "1 helping"},
		"models":            {"small", "on this computer", "big", "can run in Shared mode", "Small[31m One"},
		"models list":       {"small", "big"},
		"models search BIG": {"Big One"},
		"models show big":   {"MIT", "8 GB, or 6.5 GB on the graphics card"},
		"downloads":         {"downloading, 42% at 80 Mbit/s", "small"},
		"settings show":     {"25%", "20 GB", "10% up, 60% down", "100.0 GB"},
		"cache list":        {"piece1", "1 piece, 2.0 GB of 20.0 GB"},
		"version":           {"9.9"},
		"doctor":            {"a tracker answers", "No problems found."},
	} {
		out, errs, code := d.qm(t, strings.Fields(line)...)
		if code != 0 || errs != "" {
			t.Errorf("%s: exit %d, %q", line, code, errs)
		}
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("%s: %q is missing from\n%s", line, want, out)
			}
		}
		if strings.Contains(out, "\x1b") {
			t.Errorf("%s printed a control character", line)
		}

		out, _, code = d.qm(t, append([]string{"--json"}, strings.Fields(line)...)...)
		var got struct {
			V       int
			Command string
			Data    map[string]any
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 {
			t.Errorf("%s --json: exit %d, %v", line, code, err)
		} else if got.V != 1 || !strings.HasPrefix(line, got.Command) || len(got.Data) == 0 {
			t.Errorf("%s --json = %s", line, out)
		}
		if strings.Contains(out, "/home/") {
			t.Errorf("%s --json printed a path", line)
		}
	}
	if out, _, _ := d.qm(t, "models", "search", "big"); strings.Contains(out, "small") {
		t.Errorf("search found another model:\n%s", out)
	}
	if len(d.other) > 0 {
		t.Errorf("requests other than authorised reads: %v", d.other)
	}
}

func TestDoctorReportsProblems(t *testing.T) {
	d := startDaemon(t)
	delete(d.answers, "/api/shared/capacity")
	st := d.answers["/api/status"].(map[string]any)
	st["help"] = api.HelpStatus{State: "waiting", Reason: "load_failed"}
	st["device"] = hardware.Profile{DiskFreeBytes: 1e9}
	out, _, code := d.qm(t, "doctor")
	if code != exitFailed || strings.Count(out, "PROBLEM") != 3 {
		t.Errorf("exit %d\n%s", code, out)
	}
	// Local mode has nothing to do with trackers or donating.
	st["mode"], st["help"], st["device"] = "local", api.HelpStatus{State: "off"}, hardware.Profile{DiskFreeBytes: 1e12}
	if out, _, code := d.qm(t, "doctor"); code != 0 {
		t.Errorf("exit %d in Local mode\n%s", code, out)
	}
	if err := os.Remove(filepath.Join(d.dir, "daemon.json")); err != nil {
		t.Fatal(err)
	}
	if out, _, code := d.qm(t, "doctor", "--json"); code != exitUnavailable || !strings.Contains(out, "isn't running") {
		t.Errorf("exit %d without a daemon\n%s", code, out)
	}
}

func TestExitCodes(t *testing.T) {
	d := startDaemon(t)
	for _, tc := range []struct {
		line string
		code int
	}{
		{"nonsense", exitUsage}, {"models show", exitUsage}, {"status extra", exitUsage}, {"status --nope", exitUsage},
		{"models show missing", exitFailed}, {"help", 0}, {"--help", 0},
	} {
		if _, errs, code := d.qm(t, strings.Fields(tc.line)...); code != tc.code || (code != 0) != (errs != "") {
			t.Errorf("%s: exit %d, want %d; %q", tc.line, code, tc.code, errs)
		}
	}

	closed := httptest.NewServer(nil)
	closed.Close()
	garbage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) }))
	defer garbage.Close()
	good := map[string]string{"url": garbage.URL, "token": testToken}
	for _, tc := range []struct {
		name string
		cfg  any
		mode os.FileMode
		code int
	}{
		{"daemon gone", map[string]string{"url": closed.URL, "token": testToken}, 0o600, exitUnavailable},
		{"not the daemon", good, 0o600, exitUnavailable},
		{"another computer", map[string]string{"url": "http://192.0.2.1:80", "token": testToken}, 0o600, exitUsage},
		{"a host name", map[string]string{"url": "http://example.com", "token": testToken}, 0o600, exitUsage},
		{"no token", map[string]string{"url": garbage.URL}, 0o600, exitUsage},
		{"damaged", "text", 0o600, exitUsage},
		{"readable by others", good, 0o644, exitUsage},
	} {
		if tc.mode != 0o600 && runtime.GOOS == "windows" {
			continue // Windows has no mode bits.
		}
		d.config(t, tc.cfg, tc.mode)
		if _, errs, code := d.qm(t, "status"); code != tc.code || errs == "" {
			t.Errorf("%s: exit %d, want %d; %q", tc.name, code, tc.code, errs)
		}
	}
}

func TestTokenIsNotSentOnARedirect(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	defer srv.Close()
	d := &fakeDaemon{dir: t.TempDir()}
	d.config(t, map[string]string{"url": srv.URL, "token": testToken}, 0o600)
	if _, _, code := d.qm(t, "status"); code == 0 || reached {
		t.Errorf("exit %d, redirect followed: %v", code, reached)
	}
}
