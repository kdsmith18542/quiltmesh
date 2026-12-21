package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

	"github.com/kdsmith18542/quiltmesh/daemon/internal/cache"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relayconfig"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/store"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func testByteTokenVocab() map[string]uint64 {
	bs := make([]int, 0, 256)
	for b := int('!'); b <= int('~'); b++ {
		bs = append(bs, b)
	}
	for b := 0xA1; b <= 0xAC; b++ {
		bs = append(bs, b)
	}
	for b := 0xAE; b <= 0xFF; b++ {
		bs = append(bs, b)
	}
	cs := append([]int(nil), bs...)
	orig := map[int]bool{}
	for _, b := range bs {
		orig[b] = true
	}
	n := 0
	for b := 0; b < 256; b++ {
		if !orig[b] {
			bs = append(bs, b)
			cs = append(cs, 256+n)
			n++
		}
	}
	vocab := make(map[string]uint64, 256)
	for i, b := range bs {
		vocab[string(rune(cs[i]))] = uint64(b + 1) // fake llama /tokenize maps byte b -> b+1
	}
	return vocab
}

func TestRealDaemonSharedTextTokenizerPath(t *testing.T) {
	dir := t.TempDir()
	donorState := filepath.Join(dir, "donor-state")
	reqState := filepath.Join(dir, "requester-state")
	donorGovState := filepath.Join(dir, "donor-governor")
	reqGovState := filepath.Join(dir, "requester-governor")
	for _, d := range []string{donorState, reqState} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Seeded donor node key so the operator role certificate can certify it.
	donorSeed := make([]byte, ed25519.SeedSize)
	for i := range donorSeed {
		donorSeed[i] = byte(0x30 + i)
	}
	donorPriv := ed25519.NewKeyFromSeed(donorSeed)
	donorPub := donorPriv.Public().(ed25519.PublicKey)
	if err := os.WriteFile(filepath.Join(donorState, "node.key"), []byte(base64.RawURLEncoding.EncodeToString(donorSeed)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Synthetic signed manifest + tokenizer assets. The synthetic tokenizer maps
	// each byte b to token id b+1, exactly matching the fake llama helper's
	// /tokenize and /detokenize endpoints.
	chatTemplate := `{% for m in messages %}{{ m.content }}{% endfor %}`
	tokRaw, _ := json.Marshal(map[string]any{
		"normalizer":    map[string]any{"type": "NFC"},
		"pre_tokenizer": map[string]any{"type": "ByteLevel", "use_regex": false},
		"decoder":       map[string]any{"type": "ByteLevel", "use_regex": false},
		"model":         map[string]any{"type": "BPE", "vocab": testByteTokenVocab(), "merges": []any{}},
	})
	cfgRaw, _ := json.Marshal(map[string]any{"chat_template": chatTemplate})
	hashHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	tokSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tokenizer.json":
			_, _ = w.Write(tokRaw)
		case "/tokenizer_config.json":
			_, _ = w.Write(cfgRaw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer tokSrv.Close()
	tokHost := strings.Split(strings.TrimPrefix(tokSrv.URL, "https://"), ":")[0]
	templateHash := manifest.TemplateHashForChatTemplate(chatTemplate)
	tokSpec := &manifest.TokenizerSpec{
		Format: manifest.TokenizerFormatHFBPE, TokenizerPath: "tokenizer.json", TemplatePath: "tokenizer_config.json",
		TemplateHash: templateHash,
		Files: []manifest.File{
			{Path: "tokenizer.json", Size: uint64(len(tokRaw)), SHA256: hashHex(tokRaw), Sources: []string{tokSrv.URL + "/tokenizer.json"}},
			{Path: "tokenizer_config.json", Size: uint64(len(cfgRaw)), SHA256: hashHex(cfgRaw), Sources: []string{tokSrv.URL + "/tokenizer_config.json"}},
		},
	}
	modelBytes := minimalValidGGUF()
	modelSHA := hashHex(modelBytes)
	m := manifest.Manifest{
		Schema: 0, Tiler: manifest.TilerVersion,
		Model:   manifest.ModelInfo{ID: "example/text-model", Family: "Test", Arch: "test", Params: 1, ContextMax: 1024},
		Variant: manifest.VariantInfo{Format: "gguf", Name: "Q8_0", Quality: manifest.Quality{Suite: "qm-eval-0"}},
		Files: []manifest.File{{
			Path: "test-model.gguf", Size: uint64(len(modelBytes)), SHA256: modelSHA,
			Sources: []string{"https://huggingface.co/example/test-model.gguf"},
		}},
		Tiles:   []manifest.Tile{{Role: "header", File: 0, Offset: 0, Length: uint64(len(modelBytes)), ID: "tile:" + strings.Repeat("1", 64)}},
		License: manifest.LicenseInfo{SPDX: "Apache-2.0", Redistribute: true}, ContentLabels: []string{"general"},
		Tokenizer: tokSpec,
	}
	if err := manifest.Validate(&m); err != nil {
		t.Fatal(err)
	}
	digest, err := manifest.Digest(&m)
	if err != nil {
		t.Fatal(err)
	}
	entryID := "qm-" + strings.TrimPrefix(digest, "man:")[:16]

	index, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	tilerSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile := func(path string, v any) {
		t.Helper()
		raw, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	signedDir := filepath.Join(dir, "signed-catalog")
	listEnv, err := provenance.SignTilerList(index, &provenance.TilerList{
		Schema: 0, Tilers: []provenance.TrustedTiler{{Name: "test-tiler", Keys: tilerSigner.Keys()}},
		Hosts: []string{tokHost}, Expires: time.Now().Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(filepath.Join(signedDir, "tiler-list.json"), listEnv)
	manEnv, err := provenance.SignManifest(tilerSigner, &m)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(filepath.Join(signedDir, "manifests", "text-model.json"), manEnv)
	rootsPath := filepath.Join(dir, "trust-roots.json")
	writeFile(rootsPath, map[string]any{"index_keys": []provenance.SignerKeys{index.Keys()}})
	if entries, _, _, err := catalog.LoadSignedDir(signedDir, []provenance.SignerKeys{index.Keys()}, time.Now()); err != nil || len(entries) != 1 || entries[0].ID != entryID {
		t.Fatalf("signed catalog fixture: entries=%+v err=%v want id=%s", entries, err, entryID)
	}

	// Pinned project operator root + certified donor node role certificate and
	// a fresh signed revocation snapshot.
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	operatorRoot := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	operatorRootsPath := filepath.Join(dir, "operator-roots.json")
	writeFile(operatorRootsPath, map[string]any{"schema": 0, "operator_roots": []rolecert.Root{operatorRoot}})
	nowCert := time.Now().UTC()
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleBoost, NodeKey: rolecert.FormatNodeKey(donorPub),
		PrivacyClass: rolecert.PrivacyOperatorReadable, Capabilities: []string{"inference"},
		IssuedAt: nowCert.Add(-time.Minute), ExpiresAt: nowCert.Add(time.Hour),
		Serial: "text-boost-1", RevocationRef: "https://example.invalid/revocations",
	}
	certEnv, err := rolecert.SignCertificate(rootSigner, &cert)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "operator-cert.json")
	writeFile(certPath, certEnv)
	revEnv, err := rolecert.SignRevocationList(rootSigner, &rolecert.RevocationList{
		V: rolecert.SchemaVersion, IssuedAt: nowCert.Add(-time.Minute), ExpiresAt: nowCert.Add(24 * time.Hour),
		Revoked: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	revPath := filepath.Join(dir, "operator-revocation.json")
	writeFile(revPath, revEnv)

	// Donor store record + model path for loadSharedDonorConfig.
	donorStore, err := store.Open(donorState)
	if err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(donorState, "models", entryID+".gguf")
	if err := os.MkdirAll(filepath.Dir(modelPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelPath, modelBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := donorStore.MarkDownloaded(store.LocalModel{ID: entryID, Path: modelPath, Size: uint64(len(modelBytes)), SHA256: modelSHA}); err != nil {
		t.Fatal(err)
	}

	// Loopback TLS relay + tracker.
	relay := sharednet.NewRelay(sharednet.RelayConfig{MaxWait: 100 * time.Millisecond})
	relaySrv := httptest.NewTLSServer(relay.Handler())
	defer relaySrv.Close()
	defer relay.Close()
	trackerSrv := httptest.NewServer(tracker.New(time.Hour, 1800).Handler())
	defer trackerSrv.Close()
	const relayTicket = "relay-ticket-textapi-01"
	const sessionID = "session-textapi-0001"
	caPath := filepath.Join(dir, "shared-ca.pem")
	caPEM := append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: relaySrv.Certificate().Raw}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tokSrv.Certificate().Raw})...,
	)
	if err := os.WriteFile(caPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	// Pinned relay operator config: the requester accepts the tracker hint's
	// relay URL only because this config carries a currently valid relay role
	// certificate signed by the pinned operator root.
	_, relayKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	relayCert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: rolecert.RoleRelay,
		NodeKey:      rolecert.FormatNodeKey(relayKey.Public().(ed25519.PublicKey)),
		PrivacyClass: rolecert.PrivacyRelayOnly, Capabilities: []string{"setup", "inference"},
		IssuedAt: nowCert.Add(-time.Minute), ExpiresAt: nowCert.Add(time.Hour),
		Serial: "text-relay-1", RevocationRef: "https://example.invalid/revocations/text-relay-1",
	}
	relayCertEnv, err := rolecert.SignCertificate(rootSigner, &relayCert)
	if err != nil {
		t.Fatal(err)
	}
	relayCfgPath := filepath.Join(dir, "relay-config.json")
	writeFile(relayCfgPath, relayconfig.Config{Schema: relayconfig.SchemaVersion, Relays: []relayconfig.RelayEntry{{
		ID: "relay-text", Name: "Relay Text", Operator: "project-ops", URL: relaySrv.URL,
		RoleCert: relayCertEnv, RetentionDays: 7,
		PrivacyNoteURL: "https://example.invalid/privacy", Contact: "ops@example.invalid",
	}}})
	donorCfgPath := filepath.Join(dir, "donor-session.json")
	donorCfg, _ := json.Marshal(map[string]any{
		"schema": 0, "relay_url": relaySrv.URL, "relay_ticket": relayTicket, "session_id": sessionID,
		"model_id": entryID, "manifest": digest, "template_hash": templateHash, "resource": "cpu",
		"max_context_tokens": 1024, "max_batch_tokens": 64, "max_output_tokens": 256,
		"max_first_quantum_ms": 50, "first_quantum_ms": 2, "wait_deadline_ms": 0,
		"kv_layers": 2, "kv_heads": 2, "kv_head_dim": 32, "kv_dtype": "f16", "max_batch_output_tokens": 16,
	})
	if err := os.WriteFile(donorCfgPath, donorCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	fakeLlama := buildFakeLlamaBinary(t, dir)
	governorExe := buildGovernorBinary(t, dir)
	// Whole-model routes are maintainer-only: the boost-certified donor runs
	// on the maintainer governor profile.
	seedMaintainerGovernor(t, donorGovState)
	donorGov, _ := startTestGovernor(t, governorExe, donorGovState)
	defer donorGov.stop(true)
	reqGov, _ := startTestGovernor(t, governorExe, reqGovState)
	defer reqGov.stop(true)

	const promptText = "QM-TEXT-PROMPT-8b3c"
	const replyText = "QM-TEXT-REPLY-4f2a"
	type daemonProc struct {
		cmd    *exec.Cmd
		stdin  io.WriteCloser
		output *lockedBuffer
		cfg    daemonConfigFile
	}
	startDaemon := func(stateDir, govState string, extraArgs, extraEnv []string) *daemonProc {
		t.Helper()
		args := []string{
			"-state-dir", stateDir, "-addr", "127.0.0.1:0",
			"-sidecar", filepath.Join(dir, "no-sidecar"), "-requests-url", "",
			"-governor-config", filepath.Join(govState, "governor.json"),
			"-watch-stdin", "-shared-ca-cert", caPath,
			"-signed-catalog", signedDir, "-trust-roots", rootsPath,
			"-tracker", trackerSrv.URL,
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
		cmd.Env = append(os.Environ(), "QM_DAEMON_TEST_SUBPROCESS=1", "QUILTMESH_METERED=0", "QUILTMESH_STATE_DIR="+stateDir)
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
		if d == nil || d.cmd == nil {
			return
		}
		_ = d.stdin.Close()
		done := make(chan struct{})
		go func() { _ = d.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			_ = d.cmd.Process.Kill()
			<-done
		}
	}
	donorDaemon := startDaemon(donorState, donorGovState,
		[]string{
			"-llama-server", fakeLlama, "-shared-donor-config", donorCfgPath,
			"-operator-roots", operatorRootsPath, "-operator-cert", certPath, "-operator-revocation", revPath,
		},
		[]string{"QM_FAKE_LLAMA=1", "QM_FAKE_LLAMA_REPLY=" + replyText})
	defer stopDaemon(donorDaemon)
	reqDaemon := startDaemon(reqState, reqGovState,
		[]string{"-operator-roots", operatorRootsPath, "-operator-revocation", revPath, "-relay-config", relayCfgPath}, nil)
	defer stopDaemon(reqDaemon)

	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	waitNativeEnabled(t, client, donorDaemon.cfg, donorGovState, true)
	enableNativeDisk(t, client, donorDaemon.cfg, donorGovState, 1<<30)
	waitNativeEnabled(t, client, reqDaemon.cfg, reqGovState, false)

	trackerClient := tracker.NewClient(trackerSrv.URL, trackerSrv.Client())
	deadline := time.Now().Add(8 * time.Second)
	var announcedHint tracker.RouteHint
	for {
		lookupCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		listed, err := trackerClient.Routes(lookupCtx, digest, "model")
		cancel()
		if err == nil && len(listed.Routes) == 1 && listed.Routes[0].Hint.DonorID != "" {
			announcedHint = listed.Routes[0].Hint
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("signed catalog donor route not announced (err=%v)", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if announcedHint.OperatorCert == "" || announcedHint.OperatorPossession == "" {
		t.Fatalf("donor route hint missing operator certificate/possession: %+v", announcedHint)
	}

	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]string{{"role": "user", "content": promptText}},
	})
	resp := daemonRequest(t, client, reqDaemon.cfg, http.MethodPost, "/api/models/"+entryID+"/shared-chat", string(body), nil)
	rawResp, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("shared-chat status=%d body=%s requester=%s donor=%s",
			resp.StatusCode, rawResp, reqDaemon.output.String(), donorDaemon.output.String())
	}
	var result struct {
		Reply     string           `json:"reply"`
		Manifest  string           `json:"manifest"`
		RequestID string           `json:"requestId"`
		LeaseID   string           `json:"leaseId"`
		DonorID   string           `json:"donorId"`
		ReceiptID string           `json:"receiptId"`
		Labels    *rolecert.Labels `json:"labels"`
	}
	if err := json.Unmarshal(rawResp, &result); err != nil {
		t.Fatal(err)
	}
	if result.Reply != replyText || result.Manifest != digest || result.RequestID == "" ||
		result.LeaseID == "" || result.DonorID == "" || result.ReceiptID == "" {
		t.Fatalf("shared-chat response = %+v", result)
	}
	if result.Labels == nil || result.Labels.OperatorProvenance != rolecert.OperatorProjectBoost ||
		result.Labels.ContentReadability != rolecert.ReadabilityOperatorReadable ||
		!result.Labels.Verification.OperatorRole || result.Labels.Verification.Manifest != rolecert.ManifestSigned {
		t.Fatalf("shared-chat operator labels = %+v", result.Labels)
	}
	// Successful donor execution with StorageCache/Disk opt-in populates the
	// donor slice cache with the verified signed manifest file.
	var donorCacheEntry struct {
		Entries []cache.Entry `json:"entries"`
	}
	deadline = time.Now().Add(8 * time.Second)
	for {
		resp = daemonRequest(t, client, donorDaemon.cfg, http.MethodGet, "/api/cache", "", nil)
		rawCache, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && json.Unmarshal(rawCache, &donorCacheEntry) == nil &&
			len(donorCacheEntry.Entries) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("donor cache slice not populated: status=%d body=%s", resp.StatusCode, rawCache)
		}
		time.Sleep(50 * time.Millisecond)
	}
	sliceEntry := donorCacheEntry.Entries[0]
	if sliceEntry.Manifest != digest || len(sliceEntry.Files) != 1 ||
		sliceEntry.Files[0].Name != "test-model.gguf" || sliceEntry.Files[0].SHA256 != modelSHA ||
		sliceEntry.Files[0].Size != uint64(len(modelBytes)) ||
		sliceEntry.ID != cache.SliceEntryID(digest, "") {
		t.Fatalf("donor cache slice entry = %+v", sliceEntry)
	}
	cachedModelPath := filepath.Join(donorState, "cache", sliceEntry.ID, "test-model.gguf")
	info, err := os.Stat(cachedModelPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("donor cached model mode=%v err=%v", info, err)
	}
	cachedBytes, err := os.ReadFile(cachedModelPath)
	if err != nil || !bytes.Equal(cachedBytes, modelBytes) {
		t.Fatalf("donor cached model bytes mismatch: %v", err)
	}
	resp = daemonRequest(t, client, donorDaemon.cfg, http.MethodGet, "/api/activity?limit=50", "", nil)
	rawDonorActivity, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK ||
		!bytes.Contains(rawDonorActivity, []byte(`"kind":"cache"`)) ||
		!bytes.Contains(rawDonorActivity, []byte(digest)) {
		t.Fatalf("donor cache activity missing: %d %s", resp.StatusCode, rawDonorActivity)
	}
	if bytes.Contains(rawDonorActivity, []byte(promptText)) || bytes.Contains(rawDonorActivity, []byte(replyText)) {
		t.Fatalf("donor activity leaked shared text canary: %s", rawDonorActivity)
	}
	// Verifier/cache state contains only public tokenizer assets at 0600 and
	// never prompt/reply canaries.
	cachePath := filepath.Join(reqState, "tokenizer-cache", hashHex(tokRaw))
	if info, err := os.Stat(cachePath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("tokenizer cache mode=%v err=%v", info.Mode().Perm(), err)
	}
	if err := filepath.Walk(reqState, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(raw, []byte(promptText)) || bytes.Contains(raw, []byte(replyText)) {
			t.Fatalf("canary persisted in requester state %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for label, out := range map[string]string{"requester": reqDaemon.output.String(), "donor": donorDaemon.output.String()} {
		if strings.Contains(out, promptText) || strings.Contains(out, replyText) {
			t.Fatalf("%s logs leaked shared text canary", label)
		}
	}
}
