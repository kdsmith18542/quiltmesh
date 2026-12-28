package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

func TestSignCatalogueCommand(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "catalogue.key.json")
	if err := run([]string{"keygen", "-out", keyPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	keyRaw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := provenance.DecodeSigner(keyRaw)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	// Keep the entries exactly as built-in (names, descriptions, sampling,
	// retired marks), plus the envelope metadata.
	payload := catalog.Catalogue{
		V:          catalog.CatalogueSchema,
		Serial:     2,
		Date:       time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
		MinVersion: "0.1.11",
		Entries:    entries,
	}
	inRaw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	inPath := filepath.Join(dir, "catalogue.json")
	outPath := filepath.Join(dir, "catalogue.signed.json")
	if err := os.WriteFile(inPath, inRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"catalogue", "-key", keyPath, "-in", inPath, "-out", outPath}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	signed, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	got, err := catalog.VerifyCatalogueBytes(signed, catalog.VerifyCatalogueOptions{
		Keys:       []provenance.SignerKeys{signer.Keys()},
		AppVersion: "0.1.11",
		Previous:   entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Serial != 2 || got.MinVersion != "0.1.11" || len(got.Entries) != len(entries) {
		t.Fatalf("verified signed catalogue = serial %d min %q entries %d", got.Serial, got.MinVersion, len(got.Entries))
	}
	for i := range entries {
		if got.Entries[i].ID != entries[i].ID || got.Entries[i].Name != entries[i].Name ||
			got.Entries[i].Description != entries[i].Description ||
			got.Entries[i].Retired != entries[i].Retired ||
			(got.Entries[i].Sampling == nil) != (entries[i].Sampling == nil) {
			t.Fatalf("entry %d changed: got %+v want %+v", i, got.Entries[i], entries[i])
		}
	}
	// A modified payload or wrong min version is refused by the signer.
	payload.Serial = 0
	badRaw, _ := json.Marshal(payload)
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, badRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"catalogue", "-key", keyPath, "-in", badPath, "-out", filepath.Join(dir, "bad.signed.json")}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("signer accepted serial 0")
	}
}
