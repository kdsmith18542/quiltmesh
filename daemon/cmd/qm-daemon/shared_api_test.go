package main

import (
	"bytes"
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
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

type relayRecorder struct {
	next   http.Handler
	mu     sync.Mutex
	bodies [][]byte
	count  int
}

func (r *relayRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodPost {
		raw, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, append([]byte(nil), raw...))
		r.count++
		r.mu.Unlock()
		req.Body = io.NopCloser(bytes.NewReader(raw))
	} else {
		r.mu.Lock()
		r.count++
		r.mu.Unlock()
	}
	r.next.ServeHTTP(w, req)
}

func (r *relayRecorder) snapshot() ([][]byte, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]byte, len(r.bodies))
	copy(out, r.bodies)
	return out, r.count
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitDaemonConfigSafe(t *testing.T, stateDir string, logs *lockedBuffer) daemonConfigFile {
	t.Helper()
	path := filepath.Join(stateDir, "daemon.json")
	deadline := time.Now().Add(8 * time.Second)
	for {
		raw, err := os.ReadFile(path)
		if err == nil {
			var cfg daemonConfigFile
			if json.Unmarshal(raw, &cfg) == nil && cfg.URL != "" && cfg.Token != "" {
				return cfg
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon did not write config. output:\n%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func encodeTestTokens(text string) []uint64 {
	raw := []byte(text)
	out := make([]uint64, len(raw))
	for i, b := range raw {
		out[i] = uint64(b) + 1
	}
	return out
}

func decodeTestTokens(t *testing.T, tokens []uint64) string {
	t.Helper()
	raw := make([]byte, len(tokens))
	for i, tok := range tokens {
		if tok == 0 || tok > 256 {
			t.Fatalf("unexpected token %d", tok)
		}
		raw[i] = byte(tok - 1)
	}
	return string(raw)
}

func waitNativeEnabled(t *testing.T, client *http.Client, cfg daemonConfigFile, governorStateDir string, enableCPU bool) {
	t.Helper()
	for _, tc := range []struct{ path, body string }{
		{"/api/idle", `{"idleSeconds":600}`},
		{"/api/power", `{"onBattery":false}`},
	} {
		resp := daemonRequest(t, client, cfg, http.MethodPut, tc.path, tc.body, nil)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", tc.path, resp.StatusCode, body)
		}
	}
	rawToken, err := os.ReadFile(filepath.Join(governorStateDir, "native-approval.token"))
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]any
	resp := daemonRequest(t, client, cfg, http.MethodGet, "/api/governor", "", nil)
	decodeJSONToMap(t, resp, &env)
	env["sharedMode"] = true
	if enableCPU {
		// A donor at the classic 10% share (06 #60).
		env["sharePct"] = 10
	}
	resources, _ := env["resources"].(map[string]any)
	if resources != nil {
		if cpu, ok := resources["cpu"].(map[string]any); ok {
			cpu["enabled"] = enableCPU
		}
		if ram, ok := resources["ram"].(map[string]any); ok {
			ram["enabled"] = enableCPU
		}
		if gpu, ok := resources["gpu"].(map[string]any); ok {
			gpu["enabled"] = false
		}
		if network, ok := resources["network"].(map[string]any); ok {
			network["enabled"] = false
		}
	}
	body, _ := json.Marshal(env)
	resp = daemonRequest(t, client, cfg, http.MethodPut, "/api/governor/native", string(body), map[string]string{
		"X-QM-Native-Approval": strings.TrimSpace(string(rawToken)),
	})
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("native Shared enable status=%d body=%s", resp.StatusCode, respBody)
	}
}

func enableNativeDisk(t *testing.T, client *http.Client, cfg daemonConfigFile, governorStateDir string, maxBytes uint64) {
	t.Helper()
	rawToken, err := os.ReadFile(filepath.Join(governorStateDir, "native-approval.token"))
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]any
	resp := daemonRequest(t, client, cfg, http.MethodGet, "/api/governor", "", nil)
	decodeJSONToMap(t, resp, &env)
	env["sharedMode"] = true
	resources, _ := env["resources"].(map[string]any)
	if resources == nil {
		resources = map[string]any{}
		env["resources"] = resources
	}
	disk, _ := resources["disk"].(map[string]any)
	if disk == nil {
		disk = map[string]any{}
		resources["disk"] = disk
	}
	disk["enabled"] = true
	disk["maxBytes"] = maxBytes
	disk["maxFreePct"] = 0
	body, _ := json.Marshal(env)
	resp = daemonRequest(t, client, cfg, http.MethodPut, "/api/governor/native", string(body), map[string]string{
		"X-QM-Native-Approval": strings.TrimSpace(string(rawToken)),
	})
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("native Disk/StorageCache enable status=%d body=%s", resp.StatusCode, respBody)
	}
}

func TestRealDaemonSharedRequesterRelayReceiptLedgerAndDenylist(t *testing.T) {
	dir := t.TempDir()
	donorState := filepath.Join(dir, "donor-state")
	reqState := filepath.Join(dir, "requester-state")
	donorGovState := filepath.Join(dir, "donor-governor")
	reqGovState := filepath.Join(dir, "requester-governor")
	if err := os.MkdirAll(donorState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(reqState, 0o700); err != nil {
		t.Fatal(err)
	}

	// Known donor node key persists in donor state before daemon startup.
	donorSeed := make([]byte, ed25519.SeedSize)
	for i := range donorSeed {
		donorSeed[i] = byte(i + 1)
	}
	donorPriv := ed25519.NewKeyFromSeed(donorSeed)
	donorID := identity.NodeID(donorPriv.Public().(ed25519.PublicKey))
	if err := os.WriteFile(filepath.Join(donorState, "node.key"), []byte(base64.RawURLEncoding.EncodeToString(donorSeed)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	entry := chatCatalogEntry(t, entries)
	digest, err := manifest.Digest(&entry.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(donorState)
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(donorState, "models", entry.ID+".gguf")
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

	// Auditor key for denylist API voiding test.
	auditorPub, auditorPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	auditorID := identity.NodeID(auditorPub)
	auditorKeysPath := filepath.Join(dir, "auditors.json")
	auditorRaw, _ := json.Marshal(map[string]any{
		"schema": audit.KeysSchemaVersion, "auditor_keys": []string{auditorID},
	})
	if err := os.WriteFile(auditorKeysPath, auditorRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	// Real loopback TLS relay server.
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	recorder := &relayRecorder{next: relay.Handler()}
	relayServer := httptest.NewTLSServer(recorder)
	defer relayServer.Close()
	defer relay.Close()
	caPath := filepath.Join(dir, "relay-ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: relayServer.Certificate().Raw})
	if err := os.WriteFile(caPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	trackerServer := httptest.NewServer(tracker.New(time.Hour, 1800).Handler())
	defer trackerServer.Close()
	const (
		relayTicket = "relay-ticket-realdaemon-01"
		sessionID   = "session-realdaemon-0001"
		template    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		promptText  = "QM-REAL-DAEMON-PROMPT-8f3c"
		replyText   = "QM-REAL-DAEMON-REPLY-4a91"
	)

	donorCfgPath := filepath.Join(dir, "donor-session.json")
	donorCfg, _ := json.Marshal(map[string]any{
		"schema": 0, "relay_url": relayServer.URL, "relay_ticket": relayTicket, "session_id": sessionID,
		"model_id": entry.ID, "manifest": digest, "template_hash": template, "resource": "cpu",
		"max_context_tokens": 1024, "max_batch_tokens": 64, "max_output_tokens": 256,
		"max_first_quantum_ms": 50, "first_quantum_ms": 2, "wait_deadline_ms": 0,
		"kv_layers": 2, "kv_heads": 2, "kv_head_dim": 32, "kv_dtype": "f16", "max_batch_output_tokens": 8,
	})
	if err := os.WriteFile(donorCfgPath, donorCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	fakeLlama := buildFakeLlamaBinary(t, dir)
	governorExe := buildGovernorBinary(t, dir)
	// Whole-model routes are maintainer-only: the donor runs as a certified
	// maintainer node and the requester pins the maintainer roots.
	maintainers := newTestMaintainerTrust(t, dir)
	donorMaintainerArgs := maintainers.maintainerDonor(t, donorPriv.Public().(ed25519.PublicKey), donorGovState, "maint-api-1")
	donorGov, _ := startTestGovernor(t, governorExe, donorGovState)
	defer donorGov.stop(true)
	reqGov, _ := startTestGovernor(t, governorExe, reqGovState)
	defer reqGov.stop(true)

	type runningDaemon struct {
		cmd    *exec.Cmd
		stdin  io.WriteCloser
		output *lockedBuffer
		cfg    daemonConfigFile
	}
	startDaemon := func(stateDir, govStateDir string, extraArgs, extraEnv []string) *runningDaemon {
		t.Helper()
		args := []string{
			"-state-dir", stateDir, "-addr", "127.0.0.1:0",
			"-sidecar", filepath.Join(dir, "no-sidecar"),
			"-requests-url", "",
			"-governor-config", filepath.Join(govStateDir, "governor.json"),
			"-watch-stdin",
			"-shared-ca-cert", caPath,
			"-auditor-keys", auditorKeysPath,
			"-tracker", trackerServer.URL,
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
		return &runningDaemon{cmd: cmd, stdin: stdin, output: output, cfg: cfg}
	}
	stopDaemon := func(d *runningDaemon) {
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
	donorDaemon := startDaemon(donorState, donorGovState,
		append([]string{"-llama-server", fakeLlama, "-shared-donor-config", donorCfgPath}, donorMaintainerArgs...),
		[]string{"QM_FAKE_LLAMA=1", "QM_FAKE_LLAMA_REPLY=" + replyText})
	defer stopDaemon(donorDaemon)
	reqDaemon := startDaemon(reqState, reqGovState, maintainers.requesterArgs(), nil)
	defer stopDaemon(reqDaemon)

	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	// Local-mode daemons with a configured donor session open no relay
	// connection and advertise no warm route before native Shared approval.
	time.Sleep(300 * time.Millisecond)
	if _, count := recorder.snapshot(); count != 0 {
		t.Fatalf("relay saw %d requests while both daemons were Local", count)
	}
	waitNativeEnabled(t, client, donorDaemon.cfg, donorGovState, true)
	waitNativeEnabled(t, client, reqDaemon.cfg, reqGovState, false)

	// The donor publishes a signed metadata-only warm route to the tracker;
	// the requester discovers it without out-of-band routes/session setup.
	trackerClient := tracker.NewClient(trackerServer.URL, trackerServer.Client())
	var announced tracker.RouteAnnounceRequest
	discoverDeadline := time.Now().Add(8 * time.Second)
	for {
		lookupCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		listed, err := trackerClient.Routes(lookupCtx, digest, "model")
		cancel()
		if err == nil && len(listed.Routes) > 0 {
			announced = listed.Routes[0]
			break
		}
		if time.Now().After(discoverDeadline) {
			t.Fatalf("donor route hint not announced (err=%v): requester=%s donor=%s", err, reqDaemon.output.String(), donorDaemon.output.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if announced.Hint.DonorID != donorID || announced.Hint.SessionID != sessionID ||
		announced.Hint.CapsClass != "cpu-small" || announced.Hint.MemoryBytes == 0 ||
		announced.Hint.RelayURL != relayServer.URL || announced.Hint.RelayTicket != relayTicket {
		t.Fatalf("announced route hint = %+v", announced.Hint)
	}
	if err := tracker.VerifyRouteAnnounce(announced, time.Now()); err != nil {
		t.Fatalf("announced route signature: %v", err)
	}

	requestBody, _ := json.Marshal(map[string]any{
		"manifest": digest, "templateHash": template,
		"promptTokens": encodeTestTokens(promptText), "maxTokens": 32, "maxContext": 1024,
		"deadlineMs": 10000, "stage": "model", "requiredContextLen": 1024, "requiredBatch": 1,
		"sampling": map[string]any{"temperatureMilli": 300, "topPMilli": 900, "topK": 40, "seed": 7},
	})
	resp := daemonRequest(t, client, reqDaemon.cfg, http.MethodPost, "/api/shared/chat", string(requestBody), nil)
	rawResp, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("shared chat status=%d body=%s requester-output=%s donor-output=%s",
			resp.StatusCode, rawResp, reqDaemon.output.String(), donorDaemon.output.String())
	}
	var result sharedrequester.Response
	if err := json.Unmarshal(rawResp, &result); err != nil {
		t.Fatal(err)
	}
	if got := decodeTestTokens(t, result.OutputTokens); got != replyText {
		t.Fatalf("shared reply tokens = %q, want %q", got, replyText)
	}
	if result.DonorID != donorID || result.SessionID != sessionID || result.LeaseID == "" ||
		result.ReceiptID == "" || result.Receipt == nil ||
		result.Receipt.Direction != "peer_served_us" || result.Receipt.Peer != donorID || result.Receipt.Credited <= 0 {
		t.Fatalf("shared response = %+v", result)
	}
	// The requester records metadata-only activity for the Shared request,
	// never prompt/reply content or token values.
	resp = daemonRequest(t, client, reqDaemon.cfg, http.MethodGet, "/api/activity?limit=50", "", nil)
	rawActivity, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("activity status=%d body=%s", resp.StatusCode, rawActivity)
	}
	if bytes.Contains(rawActivity, []byte(promptText)) || bytes.Contains(rawActivity, []byte(replyText)) {
		t.Fatalf("activity leaked content canary: %s", rawActivity)
	}
	var activityResp struct {
		Events []struct {
			Kind     string `json:"kind"`
			Outcome  string `json:"outcome"`
			Manifest string `json:"manifest"`
			Lease    string `json:"lease"`
			Tokens   uint64 `json:"tokens"`
		} `json:"events"`
	}
	if err := json.Unmarshal(rawActivity, &activityResp); err != nil {
		t.Fatal(err)
	}
	foundActivity := false
	for _, ev := range activityResp.Events {
		if ev.Kind == "shared_request" && ev.Outcome == "completed" && ev.Manifest == digest &&
			ev.Lease == result.LeaseID && ev.Tokens == uint64(len(replyText)) {
			foundActivity = true
			break
		}
	}
	if !foundActivity {
		t.Fatalf("shared_request activity event missing: %s", rawActivity)
	}
	// After a completed session the tracker-discovered donor rotates its
	// session id, withdraws the old hint and advertises a fresh one for the
	// next sequential request.
	secondHintDeadline := time.Now().Add(8 * time.Second)
	var secondHint tracker.RouteAnnounceRequest
	for {
		lookupCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		listed, err := trackerClient.Routes(lookupCtx, digest, "model")
		cancel()
		if err == nil && len(listed.Routes) == 1 &&
			listed.Routes[0].Hint.DonorID == donorID &&
			listed.Routes[0].Hint.SessionID != sessionID {
			secondHint = listed.Routes[0]
			break
		}
		if time.Now().After(secondHintDeadline) {
			t.Fatalf("donor did not rotate warm-route session after completion (err=%v routes=%+v)", err, listed.Routes)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := tracker.VerifyRouteAnnounce(secondHint, time.Now()); err != nil {
		t.Fatalf("second route hint signature: %v", err)
	}
	resp = daemonRequest(t, client, reqDaemon.cfg, http.MethodPost, "/api/shared/chat", string(requestBody), nil)
	rawResp2, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second shared chat status=%d body=%s requester-output=%s donor-output=%s",
			resp.StatusCode, rawResp2, reqDaemon.output.String(), donorDaemon.output.String())
	}
	var result2 sharedrequester.Response
	if err := json.Unmarshal(rawResp2, &result2); err != nil {
		t.Fatal(err)
	}
	if got := decodeTestTokens(t, result2.OutputTokens); got != replyText ||
		result2.SessionID != secondHint.Hint.SessionID || result2.LeaseID == "" || result2.LeaseID == result.LeaseID ||
		result2.ReceiptID == "" || result2.ReceiptID == result.ReceiptID || result2.DonorID != donorID {
		t.Fatalf("second shared response = %+v", result2)
	}

	// Requester local ledger received inbound credit from the one donor;
	// donor ledger recorded outbound visibility for two distinct ephemeral
	// conversation keys (one per request).
	resp = daemonRequest(t, client, reqDaemon.cfg, http.MethodGet, "/api/reciprocity", "", nil)
	var reqMeter struct {
		Peers []struct {
			NodeID  string  `json:"node_id"`
			Balance float64 `json:"balance"`
		} `json:"peers"`
		PeerCount        int `json:"peerCount"`
		VoidedLeaseCount int `json:"voidedLeaseCount"`
	}
	decodeJSON(t, resp, &reqMeter)
	if reqMeter.PeerCount != 1 || len(reqMeter.Peers) != 1 || reqMeter.Peers[0].NodeID != donorID ||
		reqMeter.Peers[0].Balance <= 0 || reqMeter.VoidedLeaseCount != 0 {
		t.Fatalf("requester reciprocity meter = %+v", reqMeter)
	}
	type meterStatus struct {
		PeerCount int `json:"peerCount"`
	}
	var donorMeter meterStatus
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		donorMeter = meterStatus{}
		resp = daemonRequest(t, client, donorDaemon.cfg, http.MethodGet, "/api/reciprocity", "", nil)
		decodeJSON(t, resp, &donorMeter)
		if donorMeter.PeerCount >= 2 || time.Now().After(deadline) {
			break
		}
	}
	if donorMeter.PeerCount != 2 {
		t.Fatalf("donor reciprocity meter = %+v, want 2 ephemeral conversation peers", donorMeter)
	}
	// The donor's earned metadata-only receipts are collected in its portable
	// wallet across both sessions, exposed as counts only, and redemption
	// fails closed when no issuer URL is configured.
	// The donor stores a receipt after it has answered, so allow it a moment.
	type portableStatus struct {
		ReceiptCount     int               `json:"receiptCount"`
		UnitsByKind      map[string]uint64 `json:"unitsByKind"`
		Persistent       bool              `json:"persistent"`
		IssuerConfigured bool              `json:"issuerConfigured"`
	}
	var donorPortable portableStatus
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		donorPortable = portableStatus{}
		resp = daemonRequest(t, client, donorDaemon.cfg, http.MethodGet, "/api/reciprocity/portable", "", nil)
		decodeJSON(t, resp, &donorPortable)
		if donorPortable.ReceiptCount >= 2 || time.Now().After(deadline) {
			break
		}
	}
	if donorPortable.ReceiptCount != 2 || donorPortable.UnitsByKind["gen_steps"] == 0 ||
		!donorPortable.Persistent || donorPortable.IssuerConfigured {
		t.Fatalf("donor portable wallet = %+v", donorPortable)
	}
	resp = daemonRequest(t, client, donorDaemon.cfg, http.MethodPost, "/api/reciprocity/portable/redeem", "", nil)
	rawPortableRedeem, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || bytes.Contains(rawPortableRedeem, []byte(promptText)) || bytes.Contains(rawPortableRedeem, []byte(replyText)) {
		t.Fatalf("unconfigured portable redeem = %d %s", resp.StatusCode, rawPortableRedeem)
	}

	// Denylist API voids the lease in the requester ledger via OnRevoke.
	denyRec := audit.DenyRecord{
		V: audit.RecordVersion, Donor: donorID, Lease: result.LeaseID,
		Reason:       audit.ReasonGarbageOutput,
		EvidenceHash: "sha256:" + strings.Repeat("cd", 32),
		TimeMs:       time.Now().UTC().UnixMilli(),
	}
	signedDeny, err := audit.SignDenyRecord(denyRec, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	denyBody, _ := json.Marshal(map[string]string{"record": base64.StdEncoding.EncodeToString(signedDeny)})
	resp = daemonRequest(t, client, reqDaemon.cfg, http.MethodPost, "/api/denylist", string(denyBody), nil)
	rawDeny, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("denylist add status=%d body=%s", resp.StatusCode, rawDeny)
	}
	resp = daemonRequest(t, client, reqDaemon.cfg, http.MethodGet, "/api/reciprocity", "", nil)
	decodeJSON(t, resp, &reqMeter)
	if reqMeter.VoidedLeaseCount != 1 {
		t.Fatalf("voided lease count after denylist = %+v", reqMeter)
	}

	// Leaving Shared mode on the donor withdraws its advertised route and
	// stops the next relay session without stopping the daemon.
	var donorSettings map[string]any
	resp = daemonRequest(t, client, donorDaemon.cfg, http.MethodGet, "/api/settings", "", nil)
	decodeJSONToMap(t, resp, &donorSettings)
	donorSettings["sharedMode"] = false
	settingsBody, _ := json.Marshal(donorSettings)
	resp = daemonRequest(t, client, donorDaemon.cfg, http.MethodPut, "/api/settings", string(settingsBody), nil)
	rawSettings, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("donor leave Shared status=%d body=%s", resp.StatusCode, rawSettings)
	}
	leaveDeadline := time.Now().Add(5 * time.Second)
	for {
		lookupCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		listed, err := trackerClient.Routes(lookupCtx, digest, "model")
		cancel()
		if err == nil && len(listed.Routes) == 0 {
			break
		}
		if time.Now().After(leaveDeadline) {
			t.Fatalf("donor route hint remained after leaving Shared (err=%v routes=%+v)", err, listed.Routes)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Relay only saw TLS ciphertext/introduces; no plaintext protocol/content
	// and no prompt/reply canary persisted in daemon output or state files.
	bodies, requestCount := recorder.snapshot()
	if requestCount < 6 || len(bodies) < 3 {
		t.Fatalf("relay saw count=%d bodies=%d", requestCount, len(bodies))
	}
	for _, body := range bodies {
		for _, needle := range [][]byte{
			[]byte("gen_offer"), []byte("gen_input"), []byte("gen_output"), []byte("receipt"),
			[]byte(digest), []byte(promptText), []byte(replyText),
		} {
			if bytes.Contains(body, needle) {
				t.Fatalf("relay body leaked plaintext %q", needle)
			}
		}
	}
	for label, out := range map[string]string{"requester": reqDaemon.output.String(), "donor": donorDaemon.output.String()} {
		if strings.Contains(out, promptText) || strings.Contains(out, replyText) || strings.Contains(out, "ed25519:") && strings.Contains(out, "ticket") {
			t.Fatalf("%s daemon logs leaked canary or secret: %s", label, out)
		}
	}
	// Check requester state files and ledger metadata only; no prompt/reply.
	if err := filepath.Walk(reqState, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), promptText) || strings.Contains(string(raw), replyText) {
			t.Fatalf("canary persisted in requester state %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The requester ledger metadata includes the donor peer and receipt id.
	ledgerRaw, err := os.ReadFile(filepath.Join(reqState, "reciprocity.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ledgerRaw), donorID) || strings.Contains(string(ledgerRaw), promptText) {
		t.Fatalf("requester ledger content unexpected: %s", ledgerRaw)
	}
}
