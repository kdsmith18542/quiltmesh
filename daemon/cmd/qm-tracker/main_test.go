package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
)

func TestBuildTrackerOperatorTrustConfig(t *testing.T) {
	if _, err := buildTracker(time.Hour, 1800, "", nil); err != nil {
		t.Fatalf("plain tracker: %v", err)
	}
	if _, err := buildTracker(time.Hour, 1800, "", []string{"revocation.json"}); err == nil {
		t.Fatal("accepted revocations without operator roots")
	}
	if _, err := buildTracker(time.Hour, 1800, filepath.Join(t.TempDir(), "missing.json"), nil); err == nil {
		t.Fatal("accepted missing operator roots")
	}
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	rootsRaw, err := json.Marshal(map[string]any{"schema": 0, "operator_roots": []rolecert.Root{root}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rootsPath := filepath.Join(dir, "operator-roots.json")
	if err := os.WriteFile(rootsPath, rootsRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	revEnv, err := rolecert.SignRevocationList(rootSigner, &rolecert.RevocationList{
		V: rolecert.SchemaVersion, IssuedAt: time.Now().Add(-time.Minute), ExpiresAt: time.Now().Add(time.Hour),
		Revoked: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	revRaw, err := json.Marshal(revEnv)
	if err != nil {
		t.Fatal(err)
	}
	revPath := filepath.Join(dir, "revocation.json")
	if err := os.WriteFile(revPath, revRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildTracker(time.Hour, 1800, rootsPath, []string{revPath}); err != nil {
		t.Fatalf("tracker with operator roots/revocations: %v", err)
	}
}
