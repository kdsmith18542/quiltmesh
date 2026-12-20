package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/update"
)

func TestUpdateVerificationAPI(t *testing.T) {
	env := setup(t)
	now := time.Now().UTC()
	var signers []*provenance.Signer
	var pinned []provenance.SignerKeys
	for i := 0; i < 3; i++ {
		s, err := provenance.GenerateSigner(nil)
		if err != nil {
			t.Fatal(err)
		}
		signers = append(signers, s)
		pinned = append(pinned, s.Keys())
	}
	mgr, err := update.OpenManager(update.ManagerConfig{
		Path: filepath.Join(env.dir, "update-state.json"), PinnedKeys: pinned,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.srv.updates = mgr
	h := env.srv.Handler()
	release := func(seq uint64, emergency bool) update.Release {
		return update.Release{
			V: update.SchemaVersion, Sequence: seq, Version: "0.4.0", Channel: "stable",
			CreatedAt: now.Add(-time.Minute), Emergency: emergency,
			Artifacts: []update.Artifact{{
				Target: "Quiltmesh-0.4.0.bin", Size: 1024,
				SHA256: strings.Repeat("ab", 32), URLs: []string{"https://downloads.example/0.4.0.bin"},
			}},
			SBOMHash: "sha256:" + strings.Repeat("cd", 32),
		}
	}
	encode := func(e *provenance.Envelope) string {
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	normal := release(1, false)
	env1, err := update.SignRelease(signers[:2], &normal)
	if err != nil {
		t.Fatal(err)
	}
	if w := request(h, http.MethodPost, "/api/update/observe", encode(env1)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"pending"`) {
		t.Fatalf("observe pending = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodPost, "/api/update/install", encode(env1)); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "delay") {
		t.Fatalf("install before delay = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodGet, "/api/update", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"pending_sequence":1`) {
		t.Fatalf("update status = %d %s", w.Code, w.Body)
	}
	// Emergency release with all three keys is immediately eligible.
	emergency := release(2, true)
	env2, err := update.SignRelease(signers, &emergency)
	if err != nil {
		t.Fatal(err)
	}
	if w := request(h, http.MethodPost, "/api/update/observe", encode(env2)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"eligible"`) {
		t.Fatalf("observe emergency = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodPost, "/api/update/install", encode(env2)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"installed"`) {
		t.Fatalf("install emergency = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodGet, "/api/update?channel=stable", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"installed_sequence":2`) {
		t.Fatalf("update channel status = %d %s", w.Code, w.Body)
	}
	// Rollback to sequence 1 rejected.
	if w := request(h, http.MethodPost, "/api/update/observe", encode(env1)); w.Code != http.StatusConflict {
		t.Fatalf("rollback observe = %d %s", w.Code, w.Body)
	}
	// Bad/unknown/trailing JSON fail closed without echo.
	for _, bad := range []string{`{}`, `{"payloadType":"x","payload":"y","signatures":[],"prompt":"QM-UPDATE-CANARY"}`} {
		w := request(h, http.MethodPost, "/api/update/observe", bad)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "QM-UPDATE-CANARY") {
			t.Fatalf("bad update body = %d %s", w.Code, w.Body)
		}
	}
	env.srv.updates = nil
	if w := request(h, http.MethodGet, "/api/update", ""); w.Code != http.StatusNotFound {
		t.Fatalf("disabled update API = %d %s", w.Code, w.Body)
	}
}
