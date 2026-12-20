package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func TestRealDaemonSeedingTrackerAnnounceCarriesVerifiedOperatorCredential(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake sidecar shell script is Unix-only")
	}
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	govStateDir := filepath.Join(dir, "governor-state")
	for _, d := range []string{stateDir, govStateDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Known daemon node key so the role certificate can certify it.
	nodeSeed := make([]byte, ed25519.SeedSize)
	for i := range nodeSeed {
		nodeSeed[i] = byte(0x51 + i)
	}
	nodePriv := ed25519.NewKeyFromSeed(nodeSeed)
	nodePub := nodePriv.Public().(ed25519.PublicKey)
	nodeID := identity.NodeID(nodePub)
	if err := os.WriteFile(filepath.Join(stateDir, "node.key"), []byte(base64.RawURLEncoding.EncodeToString(nodeSeed)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(stateDir, "models", entry.ID+".gguf")
	if err := os.MkdirAll(filepath.Dir(modelPath), 0o700); err != nil {
		t.Fatal(err)
	}
	modelBytes := minimalValidGGUF()
	if err := os.WriteFile(modelPath, modelBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDownloaded(store.LocalModel{
		ID: entry.ID, Path: modelPath, Size: uint64(len(modelBytes)), SHA256: strings.Repeat("a", 64),
	}); err != nil {
		t.Fatal(err)
	}

	// Pinned project operator root, certified daemon node certificate and a
	// signed revocation snapshot used by the tracker to verify seeding
	// announces.
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	writeJSONFile := func(path string, v any) {
		t.Helper()
		raw, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rootsPath := filepath.Join(dir, "operator-roots.json")
	writeJSONFile(rootsPath, map[string]any{"schema": 0, "operator_roots": []rolecert.Root{root}})
	now := time.Now().UTC()
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleBoost, NodeKey: rolecert.FormatNodeKey(nodePub),
		PrivacyClass: rolecert.PrivacyOperatorReadable, Capabilities: []string{"seeding"},
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		Serial: "seed-real-1", RevocationRef: "https://example.invalid/revocations",
	}
	certEnv, err := rolecert.SignCertificate(rootSigner, &cert)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "operator-cert.json")
	writeJSONFile(certPath, certEnv)
	revEnv, err := rolecert.SignRevocationList(rootSigner, &rolecert.RevocationList{
		V: rolecert.SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(24 * time.Hour),
		Revoked: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	revPath := filepath.Join(dir, "operator-revocation.json")
	writeJSONFile(revPath, revEnv)

	trackerVerifier, err := rolecert.LoadRouteVerifier(rootsPath, "", []string{revPath})
	if err != nil {
		t.Fatal(err)
	}
	tr := tracker.New(time.Hour, 1800)
	tr.SetOperatorVerifier(trackerVerifier)
	trackerSrv := httptest.NewServer(tr.Handler())
	defer trackerSrv.Close()

	// Fake sidecar returns a seeding ticket when the daemon starts donating.
	scriptPath := filepath.Join(dir, "fake-sidecar.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  cmd=$(printf '%s\n' "$line" | sed -n 's/.*"cmd":"\([a-z_]*\)".*/\1/p')
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  if [ "$cmd" = "seed" ]; then
    printf '{"ev":"seeding","id":%s,"seed_id":1,"ticket":{"id":"ticket-real-seed","addrs":[]}}\n' "$id"
  else
    printf '{"ev":"ack","id":%s}\n' "$id"
  fi
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	governorExe := buildGovernorBinary(t, dir)
	gov, _ := startTestGovernor(t, governorExe, govStateDir)
	defer gov.stop(true)

	cmd := exec.Command(os.Args[0],
		"-state-dir", stateDir,
		"-addr", "127.0.0.1:0",
		"-sidecar", scriptPath,
		"-requests-url", "",
		"-governor-config", filepath.Join(govStateDir, "governor.json"),
		"-watch-stdin",
		"-tracker", trackerSrv.URL,
		"-operator-roots", rootsPath,
		"-operator-cert", certPath,
		"-operator-revocation", revPath,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output := &lockedBuffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Env = append(os.Environ(),
		"QM_DAEMON_TEST_SUBPROCESS=1",
		"QUILTMESH_METERED=0",
		"QUILTMESH_STATE_DIR="+stateDir,
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()
	cfg := waitDaemonConfigSafe(t, stateDir, output)
	client := &http.Client{Timeout: 8 * time.Second}
	defer client.CloseIdleConnections()
	waitForDaemonHealth(t, client, cfg)

	for _, tc := range []struct{ path, body string }{
		{"/api/idle", `{"idleSeconds":600}`},
		{"/api/power", `{"onBattery":false}`},
	} {
		resp := daemonRequest(t, client, cfg, http.MethodPut, tc.path, tc.body, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT %s status=%d", tc.path, resp.StatusCode)
		}
	}
	nativeRaw, err := os.ReadFile(filepath.Join(govStateDir, "native-approval.token"))
	if err != nil {
		t.Fatal(err)
	}
	nativeToken := strings.TrimSpace(string(nativeRaw))
	var env map[string]any
	resp := daemonRequest(t, client, cfg, http.MethodGet, "/api/governor", "", nil)
	decodeJSONToMap(t, resp, &env)
	env["sharedMode"] = true
	if resources, ok := env["resources"].(map[string]any); ok {
		if network, ok := resources["network"].(map[string]any); ok {
			network["enabled"] = true
		}
	}
	nativeBody, _ := json.Marshal(env)
	resp = daemonRequest(t, client, cfg, http.MethodPut, "/api/governor/native", string(nativeBody), map[string]string{
		"X-QM-Native-Approval": nativeToken,
	})
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("native enable Shared status=%d body=%s output=%s", resp.StatusCode, respBody, output.String())
	}

	// The real daemon announces its seed through the tracker, which verifies
	// the pinned role certificate/possession proof before storing the peer.
	trackerClient := tracker.NewClient(trackerSrv.URL, trackerSrv.Client())
	deadline := time.Now().Add(10 * time.Second)
	var peer tracker.Peer
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		listed, err := trackerClient.Peers(ctx, digest)
		cancel()
		if err == nil && len(listed.Peers) == 1 && listed.Peers[0].NodeID == nodeID {
			peer = listed.Peers[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("seeding tracker announce missing (err=%v peers=%+v): %s", err, listed.Peers, output.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if peer.OperatorCert == "" || peer.OperatorPossession == "" {
		t.Fatalf("seeding announce missing operator credential: %+v", peer)
	}
	if peer.Have != "all" || string(peer.Ticket) != `{"id":"ticket-real-seed","addrs":[]}` {
		t.Fatalf("seeding peer = %+v", peer)
	}
	ann := peer.Announcement(digest)
	verifiedAt := time.Now()
	if err := tracker.VerifyAnnounce(ann, verifiedAt); err != nil {
		t.Fatalf("verify echoed seeding announce: %v", err)
	}
	rawPossession, err := base64.StdEncoding.DecodeString(ann.OperatorPossession)
	if err != nil {
		t.Fatal(err)
	}
	ctxBytes, err := tracker.AnnouncePossessionContext(ann)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rolecert.VerifyRouteOperator(certEnv, []rolecert.Root{root}, nil, ctxBytes, rawPossession, verifiedAt); err != nil {
		t.Fatalf("verify seeding operator credential: %v", err)
	}

	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		stopped = true
		if err != nil {
			t.Fatalf("daemon exit: %v output=%s", err, output.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("daemon did not exit on stdin close; output=%s", output.String())
	}
}
