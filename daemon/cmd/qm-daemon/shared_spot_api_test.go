package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func TestRealDaemonSharedSpotChecksAcrossTwoDonors(t *testing.T) {
	dir := t.TempDir()
	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := chatCatalogEntry(t, entries)
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	const (
		template    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		relayTicket = "relay-ticket-spot-daemon-01"
		promptText  = "QM-DAEMON-SPOT-PROMPT-1f7a"
		replyText   = "QM-DAEMON-SPOT-REPLY-9b2c"
	)
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	relayServer := httptest.NewTLSServer(relay.Handler())
	defer relayServer.Close()
	defer relay.Close()
	caPath := filepath.Join(dir, "relay-ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: relayServer.Certificate().Raw})
	if err := os.WriteFile(caPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	trackerServer := httptest.NewServer(tracker.New(time.Hour, 1800).Handler())
	defer trackerServer.Close()

	fakeLlama := buildFakeLlamaBinary(t, dir)
	governorExe := buildGovernorBinary(t, dir)

	type daemonProc struct {
		cmd    *exec.Cmd
		stdin  io.WriteCloser
		output *lockedBuffer
		cfg    daemonConfigFile
	}
	startDaemon := func(name, stateDir, govStateDir string, extraArgs, extraEnv []string) *daemonProc {
		t.Helper()
		args := []string{
			"-state-dir", stateDir, "-addr", "127.0.0.1:0",
			"-sidecar", filepath.Join(dir, "no-sidecar"),
			"-requests-url", "",
			"-governor-config", filepath.Join(govStateDir, "governor.json"),
			"-watch-stdin", "-shared-ca-cert", caPath, "-tracker", trackerServer.URL,
		}
		args = append(args, extraArgs...)
		cmd := exec.Command(os.Args[0], args...)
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
		cmd.Env = append(cmd.Env, extraEnv...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cfg := waitDaemonConfigSafe(t, stateDir, output)
		client := &http.Client{Timeout: 8 * time.Second}
		waitForDaemonHealth(t, client, cfg)
		client.CloseIdleConnections()
		return &daemonProc{cmd: cmd, stdin: stdin, output: output, cfg: cfg}
	}
	stopDaemon := func(d *daemonProc) {
		t.Helper()
		if d == nil || d.cmd == nil {
			return
		}
		_ = d.stdin.Close()
		done := make(chan struct{})
		go func() {
			_ = d.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			_ = d.cmd.Process.Kill()
			<-done
		}
	}

	// Prepare two donors with distinct persistent node keys and identical model
	// files; each advertises a signed warm route through the tracker.
	donorStates := make([]string, 2)
	donorGovStates := make([]string, 2)
	donorCfgPaths := make([]string, 2)
	donorIDs := make([]string, 2)
	// Whole-model routes are maintainer-only: both donors run as certified
	// maintainer nodes and the requester pins the maintainer roots.
	maintainers := newTestMaintainerTrust(t, dir)
	donorMaintainerArgs := make([][]string, 2)
	for i := 0; i < 2; i++ {
		stateDir := filepath.Join(dir, "donor"+string(rune('a'+i))+"-state")
		govStateDir := filepath.Join(dir, "donor"+string(rune('a'+i))+"-gov")
		donorStates[i], donorGovStates[i] = stateDir, govStateDir
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		seed := make([]byte, ed25519.SeedSize)
		for j := range seed {
			seed[j] = byte(j + 1 + i*37)
		}
		key := ed25519.NewKeyFromSeed(seed)
		donorIDs[i] = identity.NodeID(key.Public().(ed25519.PublicKey))
		donorMaintainerArgs[i] = maintainers.maintainerDonor(t, key.Public().(ed25519.PublicKey), govStateDir, "maint-spot-"+string(rune('a'+i)))
		if err := os.WriteFile(filepath.Join(stateDir, "node.key"), []byte(base64.RawURLEncoding.EncodeToString(seed)+"\n"), 0o600); err != nil {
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
		sessionID := "session-spot-donor-" + string(rune('1'+i)) + "-0001"
		rawCfg, _ := json.Marshal(map[string]any{
			"schema": 0, "relay_url": relayServer.URL, "relay_ticket": relayTicket, "session_id": sessionID,
			"model_id": entry.ID, "manifest": digest, "template_hash": template, "resource": "cpu",
			"max_context_tokens": 1024, "max_batch_tokens": 64, "max_output_tokens": 256,
			"max_first_quantum_ms": 50, "first_quantum_ms": 2, "wait_deadline_ms": 0,
			"kv_layers": 2, "kv_heads": 2, "kv_head_dim": 32, "kv_dtype": "f16", "max_batch_output_tokens": 8,
		})
		cfgPath := filepath.Join(dir, "donor"+string(rune('a'+i))+"-session.json")
		if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
			t.Fatal(err)
		}
		donorCfgPaths[i] = cfgPath
	}
	reqState := filepath.Join(dir, "req-state")
	reqGovState := filepath.Join(dir, "req-gov")
	if err := os.MkdirAll(reqState, 0o700); err != nil {
		t.Fatal(err)
	}

	donors := make([]*daemonProc, 2)
	for i := 0; i < 2; i++ {
		donorGov, _ := startTestGovernor(t, governorExe, donorGovStates[i])
		defer donorGov.stop(true)
		donors[i] = startDaemon("donor", donorStates[i], donorGovStates[i],
			append([]string{"-llama-server", fakeLlama, "-shared-donor-config", donorCfgPaths[i]}, donorMaintainerArgs[i]...),
			[]string{"QM_FAKE_LLAMA=1", "QM_FAKE_LLAMA_REPLY=" + replyText})
		defer stopDaemon(donors[i])
	}
	reqGov, _ := startTestGovernor(t, governorExe, reqGovState)
	defer reqGov.stop(true)
	reqDaemon := startDaemon("requester", reqState, reqGovState, maintainers.requesterArgs(), nil)
	defer stopDaemon(reqDaemon)

	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	for i := 0; i < 2; i++ {
		waitNativeEnabled(t, client, donors[i].cfg, donorGovStates[i], true)
	}
	waitNativeEnabled(t, client, reqDaemon.cfg, reqGovState, false)

	// Both donors publish signed metadata-only warm routes.
	trackerClient := tracker.NewClient(trackerServer.URL, trackerServer.Client())
	deadline := time.Now().Add(10 * time.Second)
	seenDonors := map[string]bool{}
	for {
		lookupCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		listed, err := trackerClient.Routes(lookupCtx, digest, "model")
		cancel()
		seenDonors = map[string]bool{}
		if err == nil {
			for _, ann := range listed.Routes {
				if tracker.VerifyRouteAnnounce(ann, time.Now()) == nil {
					seenDonors[ann.Hint.DonorID] = true
				}
			}
		}
		if len(seenDonors) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("both donor routes not announced (err=%v seen=%v)", err, seenDonors)
		}
		time.Sleep(50 * time.Millisecond)
	}

	body, _ := json.Marshal(map[string]any{
		"manifest": digest, "templateHash": template,
		"promptTokens": encodeTestTokens(promptText), "maxTokens": 32, "maxContext": 1024,
		"deadlineMs": 10000, "stage": "model", "requiredContextLen": 1024, "requiredBatch": 1,
		"sampling": map[string]any{"temperatureMilli": 300, "topPMilli": 900, "topK": 40, "seed": 7},
	})
	resp := daemonRequest(t, client, reqDaemon.cfg, http.MethodPost, "/api/shared/chat", string(body), nil)
	rawResp, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("shared chat status=%d body=%s requester=%s donor1=%s donor2=%s",
			resp.StatusCode, rawResp, reqDaemon.output.String(), donors[0].output.String(), donors[1].output.String())
	}
	var result struct {
		OutputTokens []uint64 `json:"outputTokens"`
		LeaseID      string   `json:"leaseId"`
		DonorID      string   `json:"donorId"`
		ReceiptID    string   `json:"receiptId"`
	}
	if err := json.Unmarshal(rawResp, &result); err != nil {
		t.Fatal(err)
	}
	if got := decodeTestTokens(t, result.OutputTokens); got != replyText || result.DonorID == "" || result.LeaseID == "" || result.ReceiptID == "" {
		t.Fatalf("shared response = %+v reply=%q", result, got)
	}
	if !seenDonors[result.DonorID] {
		t.Fatalf("request donor %s was not one of the announced donors", result.DonorID)
	}

	// The requester spot-check worker replays on the other donor and records a
	// metadata-only passed result.
	var spotResp struct {
		Stats   audit.SpotStats    `json:"stats"`
		Results []audit.SpotResult `json:"results"`
	}
	spotDeadline := time.Now().Add(10 * time.Second)
	for {
		r := daemonRequest(t, client, reqDaemon.cfg, http.MethodGet, "/api/spot-checks?limit=10", "", nil)
		raw, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode == http.StatusOK {
			if err := json.Unmarshal(raw, &spotResp); err != nil {
				t.Fatalf("decode spot-checks: %v body=%s", err, raw)
			}
			if len(spotResp.Results) > 0 && spotResp.Stats.Passed >= 1 {
				break
			}
			if spotResp.Stats.Errors+spotResp.Stats.Failed > 0 {
				t.Fatalf("spot check failed: stats=%+v results=%+v requester=%s", spotResp.Stats, spotResp.Results, reqDaemon.output.String())
			}
		}
		if time.Now().After(spotDeadline) {
			t.Fatalf("spot check did not pass: stats=%+v results=%+v requester=%s",
				spotResp.Stats, spotResp.Results, reqDaemon.output.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	spot := spotResp.Results[0]
	if spot.Outcome != "passed" || spot.Reason != "" || spot.Lease != result.LeaseID ||
		spot.Donor != result.DonorID || spot.ReplayDonor == "" || spot.ReplayDonor == spot.Donor ||
		!seenDonors[spot.ReplayDonor] || !spot.FullLease || spot.CheckedSteps != uint64(len(replyText)) {
		t.Fatalf("spot result = %+v", spot)
	}
	if spotResp.Stats.Scheduled < 1 || spotResp.Stats.Passed < 1 {
		t.Fatalf("spot stats = %+v", spotResp.Stats)
	}
	// Spot-check replay receipts are not double-counted into the local ledger:
	// only the original donor is credited.
	resp = daemonRequest(t, client, reqDaemon.cfg, http.MethodGet, "/api/reciprocity", "", nil)
	var meter struct {
		PeerCount int `json:"peerCount"`
	}
	decodeJSON(t, resp, &meter)
	if meter.PeerCount != 1 {
		t.Fatalf("requester ledger peerCount=%d, want 1 (replay not double-counted)", meter.PeerCount)
	}
	// Status exposes metadata-only spot-check counts, and activity records the
	// passed audit without prompt/token content.
	resp = daemonRequest(t, client, reqDaemon.cfg, http.MethodGet, "/api/status", "", nil)
	statusRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(statusRaw), `"spotChecks"`) {
		t.Fatalf("status missing spotChecks: %s", statusRaw)
	}
	resp = daemonRequest(t, client, reqDaemon.cfg, http.MethodGet, "/api/activity?limit=50", "", nil)
	activityRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(activityRaw), `"kind":"spot_check"`) || !strings.Contains(string(activityRaw), `"outcome":"passed"`) {
		t.Fatalf("activity missing passed spot_check: %s", activityRaw)
	}
	for label, raw := range map[string][]byte{
		"spot api": stringBytes(spotResp), "status": statusRaw, "activity": activityRaw,
		"requester log": []byte(reqDaemon.output.String()),
	} {
		for _, needle := range []string{promptText, replyText, "logprobs", "promptTokens"} {
			if strings.Contains(string(raw), needle) {
				t.Fatalf("%s leaked sensitive field/content %q: %s", label, needle, raw)
			}
		}
	}
}

func stringBytes(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}
