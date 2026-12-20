package api

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
)

func TestDenylistBundleAPIRawJSONAtomicVoiding(t *testing.T) {
	env := setup(t)
	auditorPub, auditorPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	auditorID := identity.NodeID(auditorPub)
	donorPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	donorID := identity.NodeID(donorPub)
	localPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(env.dir, "reciprocity.json"), identity.NodeID(localPub), reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ds, err := audit.OpenDenyStore(audit.DenyStoreConfig{
		Path: filepath.Join(env.dir, "denylist.json"), TrustedAuditors: []string{auditorID},
		OnRevoke: func(lease string) { _ = ledger.VoidLease(lease) },
	})
	if err != nil {
		t.Fatal(err)
	}
	env.srv.denylist = ds
	env.srv.reciprocity = ledger
	h := env.srv.Handler()
	now := time.Now().UTC()
	makeRecord := func(lease string) []byte {
		t.Helper()
		raw, err := audit.SignDenyRecord(audit.DenyRecord{
			V: audit.RecordVersion, Donor: donorID, Lease: lease,
			Reason: audit.ReasonGarbageOutput, EvidenceHash: "sha256:" + strings.Repeat("cd", 32),
			TimeMs: now.UnixMilli(),
		}, auditorPriv)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	raw1 := makeRecord("lease-bundle-api-01")
	raw2 := makeRecord("lease-bundle-api-02")
	bundle, err := audit.BuildDenyBundle([][]byte{raw1, raw2}, []string{auditorID})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"bundle": base64.StdEncoding.EncodeToString(bundle)})
	w := request(h, http.MethodPost, "/api/denylist/bundle", string(body))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"addedCount":2`) || !strings.Contains(w.Body.String(), `"count":2`) {
		t.Fatalf("bundle import = %d %s", w.Code, w.Body)
	}
	if !ledger.LeaseVoided("lease-bundle-api-01") || !ledger.LeaseVoided("lease-bundle-api-02") || !ds.IsDenied(donorID) {
		t.Fatal("bundle import did not void leases/deny donor")
	}
	// Re-import is idempotent.
	w = request(h, http.MethodPost, "/api/denylist/bundle", string(body))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"addedCount":0`) || !strings.Contains(w.Body.String(), `"count":2`) {
		t.Fatalf("bundle re-import = %d %s", w.Code, w.Body)
	}
	// Raw CBOR bundle with a new record is accepted.
	raw3 := makeRecord("lease-bundle-api-03")
	bundle3, err := audit.BuildDenyBundle([][]byte{raw3}, []string{auditorID})
	if err != nil {
		t.Fatal(err)
	}
	w = rawRequest(h, http.MethodPost, "/api/denylist/bundle", "application/cbor", bundle3)
	if w.Code != http.StatusOK || !ledger.LeaseVoided("lease-bundle-api-03") {
		t.Fatalf("raw bundle import = %d %s", w.Code, w.Body)
	}
	// Unknown fields, tampering and untrusted auditor bundles reject without
	// mutation or echoing content.
	tampered := append([]byte(nil), bundle3...)
	tampered[len(tampered)-1] ^= 0xff
	tamperedBody, _ := json.Marshal(map[string]string{"bundle": base64.StdEncoding.EncodeToString(tampered)})
	if w := request(h, http.MethodPost, "/api/denylist/bundle", string(tamperedBody)); w.Code != http.StatusBadRequest || bytes.Contains(w.Body.Bytes(), []byte("canary")) {
		t.Fatalf("tampered bundle = %d %s", w.Code, w.Body)
	}
	unknownBody, _ := json.Marshal(map[string]string{
		"bundle": base64.StdEncoding.EncodeToString(bundle3), "prompt": "QM-CANARY",
	})
	if w := request(h, http.MethodPost, "/api/denylist/bundle", string(unknownBody)); w.Code != http.StatusBadRequest || bytes.Contains(w.Body.Bytes(), []byte("QM-CANARY")) {
		t.Fatalf("unknown bundle field = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodPost, "/api/denylist/bundle", `{"bundle":"!!!"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("bad base64 bundle = %d %s", w.Code, w.Body)
	}
	if len(ds.Entries()) != 3 {
		t.Fatalf("rejected bundles mutated store: %d", len(ds.Entries()))
	}
}
