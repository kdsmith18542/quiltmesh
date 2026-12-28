package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relayconfig"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/rolecert"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/tracker"
)

func writeOpsConfig(t *testing.T, cfg any) string {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ops.json")
	writePrivateFile(t, path, raw)
	return path
}

func TestOpsConfigValidation(t *testing.T) {
	good := writeOpsConfig(t, map[string]any{"v": 0, "services": []string{"qm-daemon.service"}, "healthUrls": []string{"https://node.example/health"}})
	// ops capacity needs trackerUrl; use a config validate/ops command that only loads config.
	d := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"9.9","mode":"local","sharing":{},"sandbox":{"platform":"linux","mode":"enforced","layers":[{"name":"landlock","status":"enforced"}]}}`))
	})
	out, errs, code := d.qm(t, "ops", "node", "status", "--config", good)
	if code != 0 || errs != "" || !strings.Contains(out, "landlock: enforced") {
		t.Fatalf("node status exit=%d out=%q err=%q", code, out, errs)
	}
	if _, errs, code := d.qm(t, "ops", "node", "status"); code != exitUsage || !strings.Contains(errs, "--config") {
		t.Fatalf("missing config exit=%d err=%q", code, errs)
	}
	badCases := []struct {
		name string
		raw  string
	}{
		{"unknown field", `{"v":0,"services":["a.service"],"extra":1}`},
		{"bad version", `{"v":1,"services":["a.service"]}`},
		{"remote http", `{"v":0,"trackerUrl":"http://tracker.example"}`},
		{"query secret", `{"v":0,"healthUrls":["https://node.example/health?token=secret"]}`},
		{"bad service", `{"v":0,"services":["qm; reboot"]}`},
		{"empty config", `{"v":0}`},
		{"trailing", `{"v":0,"services":["a.service"]} {}`},
	}
	for _, tc := range badCases {
		path := filepath.Join(t.TempDir(), "bad.json")
		writePrivateFile(t, path, []byte(tc.raw))
		_, errs, code := d.qm(t, "ops", "node", "status", "--config", path)
		if code != exitUsage || errs == "" {
			t.Errorf("%s: exit=%d err=%q", tc.name, code, errs)
		}
	}
	if runtime.GOOS != "windows" {
		path := filepath.Join(t.TempDir(), "loud.json")
		if err := os.WriteFile(path, []byte(`{"v":0,"services":["a.service"]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, errs, code := d.qm(t, "ops", "node", "status", "--config", path)
		if code != exitUsage || !strings.Contains(errs, "0600") {
			t.Fatalf("world-readable config exit=%d err=%q", code, errs)
		}
	}
	// QUILTMESH_OPS_CONFIG works as the explicit config source.
	t.Setenv("QUILTMESH_OPS_CONFIG", good)
	if _, errs, code := d.qm(t, "ops", "node", "status"); code != 0 || errs != "" {
		t.Fatalf("env config exit=%d err=%q", code, errs)
	}
}

func TestOpsNodeStatusReadsStatusAndCapacityOnly(t *testing.T) {
	models, err := chainplan.Models()
	if err != nil {
		t.Fatal(err)
	}
	d := startQMTestDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/status":
			_, _ = w.Write([]byte(`{"version":"9.9","mode":"shared","sharing":{"sharedMode":true,"seeding":true,"cpu":true,"sharePct":25},"help":{"state":"helping","model":"qwen3-8b-q4km"},"sandbox":{"platform":"windows","mode":"enforced","layers":[{"name":"appcontainer","status":"enforced"},{"name":"job","status":"degraded","reason":"cpu cap off"}]}}`))
		case "/api/shared/capacity":
			_ = json.NewEncoder(w).Encode(tracker.Capacity{
				Models: []tracker.CapacityModel{{Manifest: models[0].Manifest, Layers: 36, Covered: 36, Free: true}},
				Donors: tracker.CapacityDonors{Helping: 2, Waiting: 1},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	cfg := writeOpsConfig(t, map[string]any{"v": 0, "services": []string{"qm-daemon.service"}})
	out, errs, code := d.qm(t, "ops", "node", "status", "--config", cfg)
	if code != 0 || errs != "" || !strings.Contains(out, "appcontainer: enforced") || !strings.Contains(out, "job: degraded (cpu cap off)") ||
		!strings.Contains(out, "with qwen3-8b-q4km") || !strings.Contains(out, "2 helping") {
		t.Fatalf("node status exit=%d out=%q err=%q", code, out, errs)
	}
	reqs := d.takeRequests()
	if len(reqs) != 2 {
		t.Fatalf("node status requests = %+v", reqs)
	}
	for _, req := range reqs {
		if req.Method != http.MethodGet || (req.Path != "/api/status" && req.Path != "/api/shared/capacity") {
			t.Fatalf("unexpected node status request: %+v", req)
		}
	}
	out, _, code = d.qm(t, "ops", "node", "status", "--config", cfg, "--json")
	var wrapper struct {
		Command string         `json:"command"`
		Data    map[string]any `json:"data"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &wrapper) != nil || wrapper.Command != "ops node status" ||
		wrapper.Data["sharing"].(map[string]any)["sharePct"].(float64) != 25 {
		t.Fatalf("node status json = %s", out)
	}
}

func TestOpsNodeHealth(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("health check sent credentials")
		}
		if r.URL.Path == "/ok" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer health.Close()
	oldService := localServiceActive
	t.Cleanup(func() { localServiceActive = oldService })
	active := map[string]bool{"qm-daemon.service": true}
	localServiceActive = func(_ context.Context, unit string) (bool, string) {
		if active[unit] {
			return true, "active"
		}
		return false, "inactive"
	}
	cfg := writeOpsConfig(t, map[string]any{
		"v": 0, "healthUrls": []string{health.URL + "/ok"}, "services": []string{"qm-daemon.service"},
	})
	d := startQMTestDaemon(t, func(http.ResponseWriter, *http.Request, []byte) {})
	out, errs, code := d.qm(t, "ops", "node", "health", "--config", cfg)
	if code != 0 || errs != "" || !strings.Contains(out, "qm-daemon.service") || !strings.Contains(out, "ok") {
		t.Fatalf("healthy exit=%d out=%q err=%q", code, out, errs)
	}
	cfgBad := writeOpsConfig(t, map[string]any{
		"v": 0, "healthUrls": []string{health.URL + "/down"}, "services": []string{"missing.service"},
	})
	out, errs, code = d.qm(t, "ops", "node", "health", "--config", cfgBad, "--json")
	if code != exitFailed || errs != "" || !strings.Contains(out, `"ok": false`) {
		t.Fatalf("unhealthy exit=%d out=%q err=%q", code, out, errs)
	}
	mu.Lock()
	seen := append([]string(nil), paths...)
	mu.Unlock()
	if len(seen) != 2 || seen[0] != "/ok" || seen[1] != "/down" {
		t.Fatalf("health paths = %v", seen)
	}
}

func TestOpsCapacity(t *testing.T) {
	models, err := chainplan.Models()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []string
	trackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		if r.URL.Path != "/v0/capacity" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tracker.Capacity{
			Models: []tracker.CapacityModel{{Manifest: models[0].Manifest, Layers: 36, Covered: 8, Needed: 7}},
			Donors: tracker.CapacityDonors{Helping: 1, Busy: 2},
		})
	}))
	defer trackerSrv.Close()
	d := startQMTestDaemon(t, func(http.ResponseWriter, *http.Request, []byte) {})
	cfg := writeOpsConfig(t, map[string]any{"v": 0, "trackerUrl": trackerSrv.URL})
	out, errs, code := d.qm(t, "ops", "capacity", "--config", cfg)
	if code != 0 || errs != "" || !strings.Contains(out, "8 of 36") || !strings.Contains(out, "1 helping, 2 busy") {
		t.Fatalf("ops capacity exit=%d out=%q err=%q", code, out, errs)
	}
	mu.Lock()
	seen := append([]string(nil), calls...)
	mu.Unlock()
	if len(seen) != 1 || seen[0] != "GET /v0/capacity?" {
		t.Fatalf("tracker calls = %v", seen)
	}
	if reqs := d.takeRequests(); len(reqs) != 0 {
		t.Fatalf("ops capacity should not touch the daemon: %+v", reqs)
	}
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer badSrv.Close()
	cfgBad := writeOpsConfig(t, map[string]any{"v": 0, "trackerUrl": badSrv.URL})
	_, errs, code = d.qm(t, "ops", "capacity", "--config", cfgBad)
	if code != exitFailed || !strings.Contains(errs, "capacity unavailable") {
		t.Fatalf("bad capacity exit=%d err=%q", code, errs)
	}
	cfgMissing := writeOpsConfig(t, map[string]any{"v": 0, "services": []string{"x.service"}})
	_, errs, code = d.qm(t, "ops", "capacity", "--config", cfgMissing)
	if code != exitUsage || !strings.Contains(errs, "trackerUrl") {
		t.Fatalf("missing trackerUrl exit=%d err=%q", code, errs)
	}
}

type trustFixture struct {
	dir     string
	now     time.Time
	root    rolecert.Root
	rootKey *provenance.Signer
	roots   string
	cert    string
	revs    string
	relay   string
	update  string
	transp  string
}

func makeRoleCert(t *testing.T, signer *provenance.Signer, role rolecert.Role, privacy rolecert.PrivacyClass, serial string, issued, expires time.Time) *provenance.Envelope {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := rolecert.Certificate{
		V: rolecert.SchemaVersion, Role: role, NodeKey: rolecert.FormatNodeKey(pub),
		PrivacyClass: privacy, Capabilities: []string{"setup"},
		IssuedAt: issued, ExpiresAt: expires, Serial: serial,
		RevocationRef: "https://example.invalid/revocations/" + serial,
	}
	env, err := rolecert.SignCertificate(signer, &cert)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func writeEnvelopeFile(t *testing.T, path string, env *provenance.Envelope) {
	t.Helper()
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writePrivateFile(t, path, raw)
}

func newTrustFixture(t *testing.T) *trustFixture {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().UTC()
	rootSigner, err := provenance.GenerateSigner(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := rolecert.Root{Name: "project", Project: true, Keys: rootSigner.Keys()}
	f := &trustFixture{dir: dir, now: now, root: root, rootKey: rootSigner}
	rootsRaw, _ := json.Marshal(map[string]any{"schema": 0, "operator_roots": []rolecert.Root{root}})
	f.roots = filepath.Join(dir, "operator-roots.json")
	writePrivateFile(t, f.roots, rootsRaw)

	certEnv := makeRoleCert(t, rootSigner, rolecert.RoleBoost, rolecert.PrivacySharedDonorReadable, "node-1", now.Add(-time.Hour), now.Add(2*time.Hour))
	f.cert = filepath.Join(dir, "role-cert.json")
	writeEnvelopeFile(t, f.cert, certEnv)

	revList := rolecert.RevocationList{V: rolecert.SchemaVersion, IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(24 * time.Hour), Revoked: []string{"node-old"}}
	revEnv, err := rolecert.SignRevocationList(rootSigner, &revList)
	if err != nil {
		t.Fatal(err)
	}
	f.revs = filepath.Join(dir, "revocations.json")
	writeEnvelopeFile(t, f.revs, revEnv)

	relayEnv := makeRoleCert(t, rootSigner, rolecert.RoleRelay, rolecert.PrivacyRelayOnly, "relay-1", now.Add(-time.Hour), now.Add(2*time.Hour))
	relayCfg := relayconfig.Config{Schema: relayconfig.SchemaVersion, Relays: []relayconfig.RelayEntry{{
		ID: "relay-a", Name: "Relay A", Operator: "op-alpha", URL: "https://relay-a.example:443",
		RoleCert: relayEnv, RetentionDays: 7, PrivacyNoteURL: "https://relay-a.example/privacy", Contact: "ops@relay-a.example",
	}}}
	rawRelay, _ := json.Marshal(relayCfg)
	f.relay = filepath.Join(dir, "relay-config.json")
	writePrivateFile(t, f.relay, rawRelay)

	k1, _ := provenance.GenerateSigner(nil)
	k2, _ := provenance.GenerateSigner(nil)
	upRaw, _ := json.Marshal(map[string]any{"schema": 0, "update_keys": []provenance.SignerKeys{k1.Keys(), k2.Keys()}})
	f.update = filepath.Join(dir, "update-roots.json")
	writePrivateFile(t, f.update, upRaw)

	tpSigner, _ := provenance.GenerateSigner(nil)
	tpRaw, _ := json.Marshal(map[string]any{"schema": 0, "logs": []map[string]any{{
		"name": "project-log", "log_id": "project-log", "origin": "project/quiltmesh/transparency/v0", "keys": tpSigner.Keys(),
	}}})
	f.transp = filepath.Join(dir, "transparency-roots.json")
	writePrivateFile(t, f.transp, tpRaw)
	return f
}

func (f *trustFixture) opsConfig(t *testing.T, mutate func(map[string]any)) string {
	t.Helper()
	trust := map[string]any{
		"operatorRoots": f.roots, "roleCertificate": f.cert, "revocations": []string{f.revs},
		"relayConfig": f.relay, "updateRoots": f.update, "transparencyRoots": f.transp,
	}
	if mutate != nil {
		mutate(trust)
	}
	return writeOpsConfig(t, map[string]any{"v": 0, "trust": trust})
}

func TestOpsTrustVerify(t *testing.T) {
	f := newTrustFixture(t)
	d := startQMTestDaemon(t, func(http.ResponseWriter, *http.Request, []byte) {})
	cfg := f.opsConfig(t, nil)
	out, errs, code := d.qm(t, "ops", "trust", "verify", "--config", cfg)
	if code != 0 || errs != "" || strings.Contains(out, "PROBLEM") || !strings.Contains(out, "boost, serial node-1") ||
		!strings.Contains(out, "1 relay(s)") || !strings.Contains(out, "2 key(s)") {
		t.Fatalf("trust verify exit=%d out=%q err=%q", code, out, errs)
	}
	if _, errs, code := d.qm(t, "ops", "config", "validate", "--config", cfg); code != 0 || errs != "" {
		t.Fatalf("config validate exit=%d err=%q", code, errs)
	}
	if reqs := d.takeRequests(); len(reqs) != 0 {
		t.Fatalf("trust/config commands contacted the daemon: %+v", reqs)
	}

	// A revoked certificate fails closed.
	revokedList := rolecert.RevocationList{V: rolecert.SchemaVersion, IssuedAt: f.now.Add(-time.Minute), ExpiresAt: f.now.Add(24 * time.Hour), Revoked: []string{"node-1"}}
	revokedEnv, err := rolecert.SignRevocationList(f.rootKey, &revokedList)
	if err != nil {
		t.Fatal(err)
	}
	revokedPath := filepath.Join(f.dir, "revoked.json")
	writeEnvelopeFile(t, revokedPath, revokedEnv)
	cfgRevoked := f.opsConfig(t, func(tm map[string]any) { tm["revocations"] = []string{revokedPath} })
	out, _, code = d.qm(t, "ops", "trust", "verify", "--config", cfgRevoked)
	if code != exitFailed || !strings.Contains(out, "PROBLEM") {
		t.Fatalf("revoked exit=%d out=%q", code, out)
	}
	if _, errs, code := d.qm(t, "ops", "config", "validate", "--config", cfgRevoked); code != exitFailed || errs != "" {
		t.Fatalf("revoked config validate exit=%d err=%q", code, errs)
	}

	// Expired certificate fails.
	expiredEnv := makeRoleCert(t, f.rootKey, rolecert.RoleBoost, rolecert.PrivacySharedDonorReadable, "node-old", f.now.Add(-3*time.Hour), f.now.Add(-time.Hour))
	expiredPath := filepath.Join(f.dir, "expired.json")
	writeEnvelopeFile(t, expiredPath, expiredEnv)
	cfgExpired := f.opsConfig(t, func(tm map[string]any) { tm["roleCertificate"] = expiredPath })
	if out, _, code := d.qm(t, "ops", "trust", "verify", "--config", cfgExpired); code != exitFailed || !strings.Contains(out, "expired") {
		t.Fatalf("expired exit=%d out=%q", code, out)
	}

	// Wrong operator root fails.
	otherRoot, _ := provenance.GenerateSigner(nil)
	otherRaw, _ := json.Marshal(map[string]any{"schema": 0, "operator_roots": []rolecert.Root{{Name: "other", Keys: otherRoot.Keys()}}})
	otherPath := filepath.Join(f.dir, "other-roots.json")
	writePrivateFile(t, otherPath, otherRaw)
	cfgMismatch := f.opsConfig(t, func(tm map[string]any) { tm["operatorRoots"] = otherPath })
	if out, _, code := d.qm(t, "ops", "trust", "verify", "--config", cfgMismatch); code != exitFailed || !strings.Contains(out, "PROBLEM") {
		t.Fatalf("mismatch exit=%d out=%q", code, out)
	}

	// Missing and malformed files fail.
	cfgMissing := f.opsConfig(t, func(tm map[string]any) { tm["transparencyRoots"] = filepath.Join(f.dir, "missing.json") })
	if out, _, code := d.qm(t, "ops", "trust", "verify", "--config", cfgMissing); code != exitFailed || !strings.Contains(out, "PROBLEM") {
		t.Fatalf("missing exit=%d out=%q", code, out)
	}
	badUpdate := filepath.Join(f.dir, "bad-update.json")
	writePrivateFile(t, badUpdate, []byte(`{"schema":0,"update_keys":[]}`))
	cfgBadUpdate := f.opsConfig(t, func(tm map[string]any) { tm["updateRoots"] = badUpdate })
	if out, _, code := d.qm(t, "ops", "trust", "verify", "--config", cfgBadUpdate); code != exitFailed || !strings.Contains(out, "PROBLEM") {
		t.Fatalf("bad update roots exit=%d out=%q", code, out)
	}
}
