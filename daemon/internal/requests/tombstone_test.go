package requests

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestAdminTombstoneLinkedManifestWorkflow(t *testing.T) {
	env := newTestEnv(t, "admin-secret")
	rec := env.do(http.MethodPost, "/v0/requests", validCreate(bucketFor(71), "Tombstone Model"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	req := decodeRequest(t, rec)
	manifest := "man:" + strings.Repeat("ab", 32)
	// Accept with linked manifest via admin PATCH.
	rec = env.doAdmin(http.MethodPatch, "/v0/requests/"+req.ID, "admin-secret", map[string]any{
		"status": StatusAccepted, "manifests": []ManifestRef{{Manifest: manifest, Variants: []string{"Q4_K_M"}}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("accept = %d %s", rec.Code, rec.Body)
	}
	rec = env.do(http.MethodPost, "/v0/requests/"+req.ID+"/vote", map[string]string{"bucket": bucketFor(72)})
	if rec.Code != http.StatusOK {
		t.Fatalf("vote = %d %s", rec.Code, rec.Body)
	}

	// Admin tombstone endpoint is disabled without token and authorizes with it.
	noAdmin := newTestEnv(t, "")
	rec = noAdmin.doAdmin(http.MethodPost, "/v0/admin/tombstone", "anything", map[string]any{"manifest": manifest})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("tombstone disabled = %d %s", rec.Code, rec.Body)
	}
	rec = env.doAdmin(http.MethodPost, "/v0/admin/tombstone", "wrong", map[string]any{"manifest": manifest})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tombstone wrong token = %d %s", rec.Code, rec.Body)
	}
	rec = env.doAdmin(http.MethodPost, "/v0/admin/tombstone", "admin-secret", map[string]any{"manifest": "not-a-manifest"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("tombstone bad manifest = %d %s", rec.Code, rec.Body)
	}
	rec = env.doAdmin(http.MethodPost, "/v0/admin/tombstone", "admin-secret",
		map[string]any{"manifest": "man:" + strings.Repeat("cd", 32)})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("tombstone unlinked = %d %s", rec.Code, rec.Body)
	}
	rec = env.doAdmin(http.MethodPost, "/v0/admin/tombstone", "admin-secret",
		map[string]any{"manifest": manifest, "note": "  upstream takedown  "})
	if rec.Code != http.StatusOK {
		t.Fatalf("tombstone = %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Requests []Request `json:"requests"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Requests) != 1 || body.Requests[0].ID != req.ID || body.Requests[0].Status != StatusTombstoned ||
		body.Requests[0].StatusNote != "upstream takedown" || body.Requests[0].Votes != 1 {
		t.Fatalf("tombstone response = %+v", body.Requests)
	}
	// Public detail and reload reflect the tombstone; repeat returns 404.
	got := decodeRequest(t, env.do(http.MethodGet, "/v0/requests/"+req.ID, nil))
	if got.Status != StatusTombstoned || got.StatusNote != "upstream takedown" || got.Votes != 1 {
		t.Fatalf("public tombstoned = %+v", got)
	}
	reloaded, err := Open(env.path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloaded.Get(req.ID); !ok || got.StatusNote != "upstream takedown" || got.Status != StatusTombstoned {
		t.Fatalf("reloaded tombstoned = %+v", got)
	}
	rec = env.doAdmin(http.MethodPost, "/v0/admin/tombstone", "admin-secret", map[string]any{"manifest": manifest})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("repeat tombstone = %d %s", rec.Code, rec.Body)
	}
}
