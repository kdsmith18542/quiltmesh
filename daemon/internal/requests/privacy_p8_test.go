package requests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// TestP8RequestsVotesNoIdentityNoAccountUnlinked exercises the privacy
// acceptance requirements: public metadata-only submissions without accounts,
// aggregate votes only, no voter identity/device key or anonymous bucket
// persisted or returned, and no cookie/session linkage between usage and votes.
func TestP8RequestsVotesNoIdentityNoAccountUnlinked(t *testing.T) {
	env := newTestEnv(t, "")
	b1 := bucketFor(61)
	b2 := bucketFor(62)
	in := validCreate(b1, "P8 Model")
	in.Notes = "public metadata only"
	rec := env.do(http.MethodPost, "/v0/requests", in)
	if rec.Code != http.StatusCreated {
		t.Fatalf("no-account create = %d %s", rec.Code, rec.Body)
	}
	if len(rec.Header().Values("Set-Cookie")) != 0 {
		t.Fatalf("create set cookie/session linkage: %v", rec.Header().Values("Set-Cookie"))
	}
	created := decodeRequest(t, rec)

	checkPublicNoIdentity := func(label string, raw []byte) {
		t.Helper()
		text := string(raw)
		for _, forbidden := range []string{b1, b2, "bucket", "voter", "device", "account", "session"} {
			if strings.Contains(strings.ToLower(text), strings.ToLower(forbidden)) {
				t.Fatalf("%s leaked identity/bucket field %q: %s", label, forbidden, text)
			}
		}
		var generic map[string]any
		if err := json.Unmarshal(raw, &generic); err != nil {
			t.Fatalf("%s invalid JSON: %v", label, err)
		}
	}
	checkPublicNoIdentity("create", rec.Body.Bytes())

	rec = env.do(http.MethodGet, "/v0/requests/"+created.ID, nil)
	if rec.Code != http.StatusOK || len(rec.Header().Values("Set-Cookie")) != 0 {
		t.Fatalf("public get = %d headers=%v", rec.Code, rec.Header())
	}
	checkPublicNoIdentity("get", rec.Body.Bytes())
	rec = env.do(http.MethodGet, "/v0/requests?sort=votes", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("public list = %d %s", rec.Code, rec.Body)
	}
	checkPublicNoIdentity("list", rec.Body.Bytes())

	// Two different anonymous buckets vote; only aggregate counts are
	// returned/persisted and no cookie/account session is established.
	for i, b := range []string{b1, b2} {
		rec = env.do(http.MethodPost, "/v0/requests/"+created.ID+"/vote", map[string]string{"bucket": b})
		if rec.Code != http.StatusOK {
			t.Fatalf("vote %d = %d %s", i, rec.Code, rec.Body)
		}
		if len(rec.Header().Values("Set-Cookie")) != 0 {
			t.Fatalf("vote %d set cookie/session linkage", i)
		}
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp) != 2 || resp["id"] != created.ID || resp["votes"].(float64) != float64(i+1) {
			t.Fatalf("vote %d response = %v (want only id+aggregate votes)", i, resp)
		}
	}
	raw, err := os.ReadFile(env.path)
	if err != nil {
		t.Fatal(err)
	}
	checkPublicNoIdentity("store file", raw)
	for _, forbidden := range []string{`"voter`, `"device`, `"account`, b1, b2} {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(forbidden)) {
			t.Fatalf("store persisted identity/bucket %q: %s", forbidden, raw)
		}
	}

	// Reload preserves aggregate votes only; a fresh process has no stored
	// bucket identity to link usage to voting.
	reloaded, err := Open(env.path)
	if err != nil {
		t.Fatal(err)
	}
	loaded := reloaded.List()
	if len(loaded) != 1 || loaded[0].Votes != 2 || loaded[0].ModelName != "P8 Model" {
		t.Fatalf("reloaded aggregate = %+v", loaded)
	}

	// Identity/account fields in public submissions fail closed as unknown.
	bad := httptest.NewRequest(http.MethodPost, "/v0/requests", strings.NewReader(
		`{"bucket":"`+bucketFor(63)+`","modelName":"X","upstream":{"host":"huggingface.co","repo":"org/x"},"license":{"spdx":"MIT"},"account":"alice"}`))
	bad.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	env.h.ServeHTTP(badRec, bad)
	if badRec.Code != http.StatusBadRequest || strings.Contains(badRec.Body.String(), "alice") {
		t.Fatalf("identity field create = %d %s", badRec.Code, badRec.Body)
	}
}
