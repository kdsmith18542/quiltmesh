package main

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/requests"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
	"runtime"
)

func TestRequestsAdminCLIWorkflow(t *testing.T) {
	dir := t.TempDir()
	store, err := requests.Open(filepath.Join(dir, "requests.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	req, _, err := store.Create(requests.CreateInput{
		Bucket: "bucket-value-0123456789", ModelName: "CLI Model",
		Upstream: requests.Upstream{Host: "huggingface.co", Repo: "org/cli-model"},
		License:  requests.License{SPDX: "MIT"}, WantedVariants: []string{"Q4_K_M"},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := requests.New(requests.Config{Store: store, AdminToken: "admin-secret", Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	tokenPath := filepath.Join(dir, "admin.token")
	if err := securefile.Write(tokenPath, []byte("admin-secret\n")); err != nil {
		t.Fatal(err)
	}
	manifest := "man:" + strings.Repeat("ab", 32)
	var out bytes.Buffer
	if err := run([]string{"patch", req.ID, "-url", ts.URL, "-admin-token-file", tokenPath,
		"-status", "accepted", "-status-note", "reviewed", "-manifest", manifest}, &out); err != nil {
		t.Fatalf("patch: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), `"status": "accepted"`) || !strings.Contains(out.String(), manifest) {
		t.Fatalf("patch output = %s", out.String())
	}
	out.Reset()
	if err := run([]string{"reports", "-url", ts.URL, "-admin-token-file", tokenPath}, &out); err != nil {
		t.Fatalf("reports: %v", err)
	}
	if !strings.Contains(out.String(), `"reports": []`) {
		t.Fatalf("reports output = %s", out.String())
	}
	out.Reset()
	if err := run([]string{"tombstone", "-url", ts.URL, "-admin-token-file", tokenPath,
		"-manifest", manifest, "-note", "takedown"}, &out); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	if !strings.Contains(out.String(), `"status": "tombstoned"`) || strings.Contains(out.String(), "admin-secret") {
		t.Fatalf("tombstone output = %s", out.String())
	}
	got, ok := store.Get(req.ID)
	if !ok || got.Status != requests.StatusTombstoned || got.StatusNote != "takedown" {
		t.Fatalf("store state = %+v", got)
	}
	if err := run([]string{"patch", req.ID, "-url", ts.URL, "-admin-token-file", tokenPath}, &bytes.Buffer{}); err == nil {
		t.Fatal("empty patch accepted")
	}
}

func TestRequestsAdminCLISecurityValidation(t *testing.T) {
	dir := t.TempDir()
	if runtime.GOOS != "windows" {
		badToken := filepath.Join(dir, "open.token")
		if err := os.WriteFile(badToken, []byte("secret"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := newAdminCLI("http://127.0.0.1:8788", badToken); err == nil {
			t.Fatal("accepted group/world-readable admin token")
		}
	}
	goodToken := filepath.Join(dir, "good.token")
	if err := securefile.Write(goodToken, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	if _, err := newAdminCLI("http://requests.example:8788", goodToken); err == nil {
		t.Fatal("accepted plain http for non-loopback URL")
	}
	if _, err := newAdminCLI("https://requests.example", goodToken); err != nil {
		t.Fatalf("https URL rejected: %v", err)
	}
	if err := run([]string{"unknown"}, &bytes.Buffer{}); err == nil {
		t.Fatal("unknown subcommand accepted")
	}
	if err := run([]string{"tombstone", "-admin-token-file", goodToken}, &bytes.Buffer{}); err == nil {
		t.Fatal("tombstone without manifest accepted")
	}
}
