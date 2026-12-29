//go:build gate

package transfer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"context"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"lukechampine.com/blake3"
)

// TestFiveSeedersGate is the Phase 0 "peers help" lab gate: five seeders
// at the starting 10% upload limit (of an assumed
// 20 Mbit/s uplink, so 2 Mbit/s each), HTTPS disabled. The download
// must reach at least 80% of the seeders' total allowed supply.
//
// Run with:
//
//	QUILTMESH_SIDECAR=/path/to/qm-transfer go test -tags gate -v ./internal/transfer -run TestFiveSeedersGate
func TestFiveSeedersGate(t *testing.T) {
	sidecarBin := os.Getenv("QUILTMESH_SIDECAR")
	if sidecarBin == "" {
		sidecarBin = findSidecar("")
	}
	if sidecarBin == "" {
		if _, err := os.Stat("../../../sidecar/target/release/qm-transfer"); err == nil {
			sidecarBin = "../../../sidecar/target/release/qm-transfer"
		}
	}
	if sidecarBin == "" {
		t.Skip("qm-transfer sidecar not built (set QUILTMESH_SIDECAR)")
	}
	const (
		seeders    = 5
		uplinkMbit = 20.0
		capPct     = 10
		fileSize   = 16 << 20
		tileSize   = 1 << 20
	)
	if fileSize%tileSize != 0 {
		t.Fatal("test file must divide evenly into tiles")
	}
	base := t.TempDir()
	data := make([]byte, fileSize)
	for i := range data {
		data[i] = byte((i*31 + i/1024*7) & 0xff)
	}
	modelPath := filepath.Join(base, "gate-model.gguf")
	if err := os.WriteFile(modelPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	var tiles []manifest.Tile
	for off := 0; off < fileSize; off += tileSize {
		part := data[off : off+tileSize]
		h := blake3.Sum256(part)
		tiles = append(tiles, manifest.Tile{
			Role:   fmt.Sprintf("part/%d", off/tileSize),
			File:   0,
			Offset: uint64(off),
			Length: tileSize,
			ID:     "tile:" + hex.EncodeToString(h[:]),
		})
	}
	entry := catalog.Entry{
		ID:   "gate-test",
		Name: "Gate test",
		Manifest: manifest.Manifest{
			Schema: 0,
			Tiler:  "qm-tile/0.2.0",
			Model:  manifest.ModelInfo{ID: "gate/test", Family: "gate", Arch: "llama", Params: 1, ContextMax: 4096},
			Variant: manifest.VariantInfo{
				Format: "gguf",
				Name:   "Q4_K_M",
			},
			Files: []manifest.File{{
				Path:    "gate-model.gguf",
				Size:    fileSize,
				SHA256:  hex.EncodeToString(sum[:]),
				Sources: []string{"https://example.invalid/gate-model.gguf"},
			}},
			Tiles:   tiles,
			License: manifest.LicenseInfo{SPDX: "MIT", Redistribute: true},
		},
	}
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}

	var services []*Service
	for i := 0; i < seeders; i++ {
		dir := filepath.Join(base, fmt.Sprintf("seeder-%d", i))
		st, err := store.Open(filepath.Join(dir, "state"))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.MarkDownloaded(store.LocalModel{ID: entry.ID, Path: modelPath, Size: fileSize}); err != nil {
			t.Fatal(err)
		}
		svc := mustNew(t, Config{
			OnMetered:   func() bool { return false },
			OnIdle:      func() bool { return true },
			Entries:     []catalog.Entry{entry},
			Store:       st,
			SidecarPath: sidecarBin,
			UplinkMbps:  func() float64 { return uplinkMbit },
			Logf:        t.Logf,
		})
		services = append(services, svc)
		settings := st.Donation()
		settings.SharedMode = true
		settings.Seeding = true
		settings.UploadCapPct = capPct
		svc.ApplySettings(settings)
	}
	defer func() {
		for _, svc := range services {
			svc.Close()
		}
	}()

	deadline := time.Now().Add(20 * time.Second)
	peers := make([]json.RawMessage, 0, seeders)
	for {
		peers = peers[:0]
		ready := 0
		for _, svc := range services {
			svc.mu.Lock()
			st := svc.seeds[entry.ID]
			var ticket json.RawMessage
			if st != nil && !st.pending && len(st.ticket) > 0 {
				ticket = append(json.RawMessage(nil), st.ticket...)
			}
			svc.mu.Unlock()
			if len(ticket) > 0 {
				ready++
				peers = append(peers, ticket)
			}
		}
		if ready == seeders {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d seeders ready", ready, seeders)
		}
		time.Sleep(100 * time.Millisecond)
	}

	fetchDir := filepath.Join(base, "fetcher")
	fetchStore, err := store.Open(filepath.Join(fetchDir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	fetcher := mustNew(t, Config{
		OnMetered:   func() bool { return false },
		OnIdle:      func() bool { return true },
		Entries:     []catalog.Entry{entry},
		Store:       fetchStore,
		SidecarPath: sidecarBin,
		UplinkMbps:  func() float64 { return uplinkMbit },
		Logf:        t.Logf,
	})
	defer fetcher.Close()
	// Peer fetching is Shared mode only (Local inference never touches P2P).
	// The downloader joins Shared mode but does not seed.
	fetchSettings := fetchStore.Donation()
	fetchSettings.SharedMode = true
	fetcher.ApplySettings(fetchSettings)
	outPath := filepath.Join(fetchDir, "out.gguf")
	out, err := os.OpenFile(outPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Truncate(fileSize); err != nil {
		out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}

	var peerBytes uint64
	var lastProgress uint64
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := fetcher.FetchTiles(ctx, outPath, digest, tiles, peers, func(string) error { return nil }, func(bytes uint64) {
		lastProgress = bytes
	}); err != nil {
		t.Fatalf("peer-only fetch failed after %s: %v (progress=%d)", time.Since(start), err, lastProgress)
	}
	elapsed := time.Since(start)
	peerBytes = uint64(fileSize)

	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sum {
		t.Fatal("downloaded file SHA-256 mismatch")
	}
	allowedBytesPerSec := float64(seeders) * RateMbit(capPct, nil, uplinkMbit) * 1e6 / 8
	achieved := float64(peerBytes) / elapsed.Seconds()
	ratio := achieved / allowedBytesPerSec
	t.Logf("5 seeders, HTTPS off: %d bytes in %s = %.2f Mbit/s (allowed supply %.2f Mbit/s, %.1f%%)",
		peerBytes, elapsed.Round(time.Millisecond), achieved*8/1e6, allowedBytesPerSec*8/1e6, ratio*100)
	if ratio < 0.80 {
		t.Fatalf("gate failed: achieved %.1f%% of seeders' allowed supply, want >=80%%", ratio*100)
	}
}
