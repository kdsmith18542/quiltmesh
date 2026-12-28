package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/manifest"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"
)

func testCatalogue(t *testing.T, serial uint64, entries []Entry) *Catalogue {
	t.Helper()
	if entries == nil {
		var err error
		entries, err = Load()
		if err != nil {
			t.Fatal(err)
		}
	}
	return &Catalogue{
		V:          CatalogueSchema,
		Serial:     serial,
		Date:       time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
		MinVersion: "0.1.0",
		Entries:    entries,
	}
}

func signedCatalogueRaw(t *testing.T, signer *provenance.Signer, c *Catalogue) []byte {
	t.Helper()
	env, err := SignCatalogue(signer, c)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVerifyCatalogueAcceptsPinnedKeys(t *testing.T) {
	signer := genSigner(t)
	spare := genSigner(t)
	entries, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	c := testCatalogue(t, 2, entries)
	raw := signedCatalogueRaw(t, signer, c)
	got, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{
		Keys:       []provenance.SignerKeys{signer.Keys(), spare.Keys()},
		AppVersion: "0.1.11",
		Previous:   entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Serial != 2 || len(got.Entries) != len(entries) || got.MinVersion != "0.1.0" {
		t.Fatalf("verified catalogue = %+v", got)
	}
	// Either pinned key (in use or spare) can sign.
	if _, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{
		Keys: []provenance.SignerKeys{spare.Keys(), signer.Keys()}, AppVersion: "0.1.11",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyCatalogueRejectsBadInputs(t *testing.T) {
	signer := genSigner(t)
	other := genSigner(t)
	entries, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	good := testCatalogue(t, 2, entries)
	raw := signedCatalogueRaw(t, signer, good)
	keys := []provenance.SignerKeys{signer.Keys()}

	t.Run("wrong key", func(t *testing.T) {
		wrong := signedCatalogueRaw(t, other, good)
		if _, err := VerifyCatalogueBytes(wrong, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11"}); err == nil ||
			(!errors.Is(err, ErrCatalogueUnknownKey) && !errors.Is(err, ErrCatalogueUntrustedKey)) {
			t.Fatalf("wrong key error = %v", err)
		}
	})
	t.Run("changed byte", func(t *testing.T) {
		var env provenance.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		payload := []byte(env.Payload)
		if payload[10] == 'A' {
			payload[10] = 'B'
		} else {
			payload[10] = 'A'
		}
		env.Payload = string(payload)
		changed, _ := json.Marshal(env)
		if _, err := VerifyCatalogueBytes(changed, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11"}); err == nil {
			t.Fatal("changed payload accepted")
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		original := env.Signatures[0].Sig
		if original[0] == 'A' {
			env.Signatures[0].Sig = "B" + original[1:]
		} else {
			env.Signatures[0].Sig = "A" + original[1:]
		}
		changed, _ = json.Marshal(env)
		if _, err := VerifyCatalogueBytes(changed, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11"}); err == nil {
			t.Fatal("changed signature accepted")
		}
	})
	t.Run("older serial", func(t *testing.T) {
		if _, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11", MinSerial: 5}); !errors.Is(err, ErrCatalogueSerialOlder) {
			t.Fatalf("older serial error = %v", err)
		}
	})
	t.Run("newer app needed", func(t *testing.T) {
		c := testCatalogue(t, 3, entries)
		c.MinVersion = "9.0.0"
		raw := signedCatalogueRaw(t, signer, c)
		if _, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11"}); !errors.Is(err, ErrCatalogueNeedsNewerApp) {
			t.Fatalf("newer app error = %v", err)
		}
	})
	t.Run("bad entry", func(t *testing.T) {
		bad := cloneEntries(entries)
		bad[0].ID = ""
		c := testCatalogue(t, 3, bad)
		payload, err := manifest.CanonicalJSON(c)
		if err != nil {
			t.Fatal(err)
		}
		env, err := signer.Sign(CataloguePayloadType, payload)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(env)
		if _, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11"}); !errors.Is(err, ErrCatalogueInvalid) {
			t.Fatalf("bad entry error = %v", err)
		}
		bad = cloneEntries(entries)
		bad = append(bad, bad[0])
		c = testCatalogue(t, 3, bad)
		payload, _ = manifest.CanonicalJSON(c)
		env, err = signer.Sign(CataloguePayloadType, payload)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ = json.Marshal(env)
		if _, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11"}); !errors.Is(err, ErrCatalogueInvalid) {
			t.Fatalf("duplicate id error = %v", err)
		}
	})
	t.Run("too large", func(t *testing.T) {
		huge := append(append([]byte(nil), raw...), bytes.Repeat([]byte(" "), MaxCatalogueBytes-len(raw)+1)...)
		if _, err := VerifyCatalogueBytes(huge, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11"}); !errors.Is(err, ErrCatalogueTooLarge) {
			t.Fatalf("too large error = %v", err)
		}
	})
	t.Run("other purpose", func(t *testing.T) {
		payload, err := manifest.CanonicalJSON(good)
		if err != nil {
			t.Fatal(err)
		}
		env, err := signer.Sign(provenance.TombstonePayloadType, payload)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(env)
		if _, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11"}); err == nil {
			t.Fatal("other-purpose envelope accepted as catalogue")
		}
	})
	t.Run("same id other files", func(t *testing.T) {
		changed := deepCopyEntries(t, entries)
		changed[0].Manifest.Files[0].SHA256 = strings.Repeat("0", 64)
		c := testCatalogue(t, 3, changed)
		raw := signedCatalogueRaw(t, signer, c)
		if _, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11", Previous: entries}); !errors.Is(err, ErrCatalogueIDConflict) {
			t.Fatalf("same id other files error = %v", err)
		}
		// Same files with updated metadata/retired mark is fine.
		meta := deepCopyEntries(t, entries)
		desc := "updated description"
		meta[0].Description = desc
		meta[0].Retired = true
		c = testCatalogue(t, 3, meta)
		raw = signedCatalogueRaw(t, signer, c)
		if _, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{Keys: keys, AppVersion: "0.1.11", Previous: entries}); err != nil {
			t.Fatalf("same id same files rejected: %v", err)
		}
	})
	t.Run("no keys", func(t *testing.T) {
		if _, err := VerifyCatalogueBytes(raw, VerifyCatalogueOptions{AppVersion: "0.1.11"}); !errors.Is(err, ErrCatalogueDisabled) {
			t.Fatalf("no keys error = %v", err)
		}
	})
}

func deepCopyEntries(t *testing.T, in []Entry) []Entry {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out []Entry
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestChooseCatalogueAndStartupFallback(t *testing.T) {
	signer := genSigner(t)
	keys := []provenance.SignerKeys{signer.Keys()}
	builtin, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	path := CataloguePath(stateDir)

	newer := cloneEntries(builtin[:2])
	extra := builtin[0]
	extra.ID = "catalogue-new-model"
	newer = append(newer, extra)
	c := testCatalogue(t, 5, newer)
	raw := signedCatalogueRaw(t, signer, c)
	if err := SaveCatalogue(path, raw); err != nil {
		t.Fatal(err)
	}
	// The signed list wins; entries missing from it are retired.
	got, serial := LoadStartupCatalogue(builtin, 4, stateDir, keys, "0.1.11")
	if serial != 5 || len(got) != len(builtin)+1 {
		t.Fatalf("startup serial=%d entries=%d, want serial 5 and %d entries", serial, len(got), len(builtin)+1)
	}
	active := map[string]bool{}
	retired := map[string]bool{}
	for _, e := range got {
		if e.Retired {
			retired[e.ID] = true
		} else {
			active[e.ID] = true
		}
	}
	if !active["catalogue-new-model"] || !active[builtin[0].ID] || active[builtin[2].ID] || !retired[builtin[2].ID] {
		t.Fatalf("chosen entries active=%v retired=%v", active, retired)
	}

	// Built-in newer than the saved file wins; saved-only entries become retired.
	got, serial = LoadStartupCatalogue(builtin, 9, stateDir, keys, "0.1.11")
	if serial != 9 || len(got) != len(builtin)+1 {
		t.Fatalf("builtin-newer serial=%d entries=%d", serial, len(got))
	}
	foundRetiredExtra := false
	for _, e := range got {
		if e.ID == "catalogue-new-model" {
			foundRetiredExtra = e.Retired
		}
		if e.ID == builtin[0].ID && e.Retired {
			t.Fatalf("built-in entry %s retired by older saved list", e.ID)
		}
	}
	if !foundRetiredExtra {
		t.Fatal("saved-only entry not appended as retired when built-in is newer")
	}

	// Cut-off or damaged saved file falls back to the built-in list.
	for _, cut := range []int{0, len(raw) / 2, len(raw) - 1} {
		if err := os.WriteFile(path, raw[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		got, serial = LoadStartupCatalogue(builtin, 4, stateDir, keys, "0.1.11")
		if serial != 4 || len(got) != len(builtin) {
			t.Fatalf("cut at %d: serial=%d entries=%d, want builtin", cut, serial, len(got))
		}
		for i := range builtin {
			if got[i].ID != builtin[i].ID || got[i].Retired != builtin[i].Retired {
				t.Fatalf("cut at %d: builtin entry %d changed: %+v", cut, i, got[i])
			}
		}
	}
	// Wrong signer also falls back.
	if err := SaveCatalogue(path, signedCatalogueRaw(t, genSigner(t), testCatalogue(t, 20, builtin))); err != nil {
		t.Fatal(err)
	}
	if got, serial := LoadStartupCatalogue(builtin, 4, stateDir, keys, "0.1.11"); serial != 4 || len(got) != len(builtin) {
		t.Fatalf("wrong signer saved file: serial=%d entries=%d", serial, len(got))
	}
	// The daemon's first Load uses the same configured startup path.
	if err := SaveCatalogue(path, raw); err != nil {
		t.Fatal(err)
	}
	configured, err := loadConfigured(startupCatalogueConfig{stateDir: stateDir, keys: keys, appVersion: "0.1.11"})
	if err != nil {
		t.Fatal(err)
	}
	foundNew := false
	for _, e := range configured {
		if e.ID == "catalogue-new-model" && !e.Retired {
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatal("configured startup load did not choose saved signed catalogue")
	}
	// No pinned keys never reads a saved file.
	if err := SaveCatalogue(path, raw); err != nil {
		t.Fatal(err)
	}
	if got, serial := LoadStartupCatalogue(builtin, 4, stateDir, nil, "0.1.11"); serial != 4 || len(got) != len(builtin) {
		t.Fatalf("no keys: serial=%d entries=%d", serial, len(got))
	}
}

func TestRefreshCatalogueFetch(t *testing.T) {
	signer := genSigner(t)
	keys := []provenance.SignerKeys{signer.Keys()}
	builtin, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	makeRaw := func(serial uint64, entries []Entry) []byte {
		return signedCatalogueRaw(t, signer, testCatalogue(t, serial, entries))
	}
	var serve []byte
	var requests int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.ContentLength > 0 ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected request: %s %s query=%q auth=%q cookie=%q", r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Cookie"))
		}
		_, _ = w.Write(serve)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "state", CatalogueFile)
	cfg := RefreshConfig{URL: srv.URL + "/catalog.json", Path: path, Keys: keys, AppVersion: "0.1.11", Client: srv.Client()}
	res, err := RefreshCatalogue(context.Background(), RefreshConfig{URL: srv.URL, Path: path})
	if !errors.Is(err, ErrCatalogueDisabled) || res.Updated {
		t.Fatalf("no keys refresh = %+v err=%v", res, err)
	}

	serve = makeRaw(2, builtin)
	res, err = RefreshCatalogue(context.Background(), cfg)
	if err != nil || !res.Updated || res.Serial != 2 || res.Entries != len(builtin) {
		t.Fatalf("refresh = %+v err=%v", res, err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(saved, serve) {
		t.Fatalf("saved file differs or missing: err=%v", err)
	}
	if got, serial := LoadStartupCatalogue(builtin, BuiltinSerial, filepath.Dir(path), keys, "0.1.11"); serial != 2 || len(got) != len(builtin) {
		t.Fatalf("startup after refresh = serial %d entries %d", serial, len(got))
	}
	// Same serial and same content is an idempotent no-op.
	if res, err := RefreshCatalogue(context.Background(), cfg); err != nil || res.Updated || res.Serial != 2 {
		t.Fatalf("repeat refresh = %+v err=%v", res, err)
	}
	// Same serial with different content is refused and leaves the file alone.
	serve = makeRaw(2, builtin[:1])
	if _, err := RefreshCatalogue(context.Background(), cfg); !errors.Is(err, ErrCatalogueSerialConflict) {
		t.Fatalf("same serial conflict error = %v", err)
	}
	// Older serial is refused.
	serve = makeRaw(1, builtin)
	if _, err := RefreshCatalogue(context.Background(), cfg); !errors.Is(err, ErrCatalogueSerialOlder) {
		t.Fatalf("older serial error = %v", err)
	}
	// Wrong key is refused.
	serve = signedCatalogueRaw(t, genSigner(t), testCatalogue(t, 3, builtin))
	if _, err := RefreshCatalogue(context.Background(), cfg); err == nil {
		t.Fatal("wrong key accepted on refresh")
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, saved) {
		t.Fatal("failed refresh changed saved file")
	}
	// A newer serial replaces the saved file.
	serve = makeRaw(7, builtin[:2])
	if res, err := RefreshCatalogue(context.Background(), cfg); err != nil || !res.Updated || res.Serial != 7 || res.Entries != 2 {
		t.Fatalf("newer refresh = %+v err=%v", res, err)
	}
	if requests == 0 {
		t.Fatal("test server got no request")
	}

	// Offline.
	closed := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closedClient := closed.Client()
	closed.Close()
	cfgOffline := RefreshConfig{URL: closedURL, Path: path, Keys: keys, AppVersion: "0.1.11", Client: closedClient}
	if _, err := RefreshCatalogue(context.Background(), cfgOffline); err == nil {
		t.Fatal("offline refresh succeeded")
	}

	// Slow: the request timeout/cancellation fails closed.
	slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer slow.Close()
	cfgSlow := RefreshConfig{URL: slow.URL, Path: path, Keys: keys, AppVersion: "0.1.11", Client: slow.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := RefreshCatalogue(ctx, cfgSlow); err == nil {
		t.Fatal("slow refresh succeeded")
	}

	// Too large: rejected without replacing the saved file.
	huge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("x"), MaxCatalogueBytes+1))
	}))
	defer huge.Close()
	cfgHuge := RefreshConfig{URL: huge.URL, Path: path, Keys: keys, AppVersion: "0.1.11", Client: huge.Client()}
	if _, err := RefreshCatalogue(context.Background(), cfgHuge); !errors.Is(err, ErrCatalogueTooLarge) {
		t.Fatalf("too large fetch error = %v", err)
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, serve) {
		t.Fatal("too-large fetch changed saved file")
	}
}

func TestRetiredCatalogueCarryover(t *testing.T) {
	signer := genSigner(t)
	keys := []provenance.SignerKeys{signer.Keys()}
	builtin, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	path := CataloguePath(stateDir)
	extra := deepCopyEntries(t, builtin)[0]
	extra.ID = "signed-extra"
	withExtra := append(deepCopyEntries(t, builtin[:2]), extra)
	var serve []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(serve)
	}))
	defer srv.Close()
	cfg := RefreshConfig{URL: srv.URL, Path: path, Keys: keys, AppVersion: "0.1.11", Client: srv.Client()}
	serve = signedCatalogueRaw(t, signer, testCatalogue(t, 2, withExtra))
	if _, err := RefreshCatalogue(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	got, serial := LoadStartupCatalogue(builtin, BuiltinSerial, stateDir, keys, "0.1.11")
	if serial != 2 {
		t.Fatalf("serial = %d", serial)
	}
	found := false
	for _, e := range got {
		if e.ID == "signed-extra" && !e.Retired {
			found = true
		}
	}
	if !found {
		t.Fatal("signed-extra missing from chosen saved catalogue")
	}
	// A newer list that omits signed-extra leaves it retired, not gone.
	serve = signedCatalogueRaw(t, signer, testCatalogue(t, 3, deepCopyEntries(t, builtin[:2])))
	if _, err := RefreshCatalogue(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	got, serial = LoadStartupCatalogue(builtin, BuiltinSerial, stateDir, keys, "0.1.11")
	if serial != 3 {
		t.Fatalf("serial after refresh = %d", serial)
	}
	foundRetired := false
	for _, e := range got {
		if e.ID == "signed-extra" {
			foundRetired = e.Retired
		}
		if e.ID == "signed-extra" && !e.Retired {
			t.Fatalf("signed-extra still active after omission: %+v", e)
		}
	}
	if !foundRetired {
		t.Fatal("signed-extra was dropped instead of retired")
	}
	// A damaged carry-over file is ignored rather than corrupting the list.
	raw, _ := os.ReadFile(RetiredCataloguePath(stateDir))
	if err := os.WriteFile(RetiredCataloguePath(stateDir), raw[:len(raw)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadStartupCatalogue(builtin, BuiltinSerial, stateDir, keys, "0.1.11"); len(got) == 0 {
		t.Fatal("damaged retired file broke startup")
	}
}
