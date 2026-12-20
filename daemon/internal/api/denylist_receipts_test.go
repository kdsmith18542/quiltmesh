package api

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/audit"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/cbor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
)

func rawRequest(handler http.Handler, method, path, contentType string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(string(body)))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	r.Host = "127.0.0.1:8791"
	r.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestDenylistAPIWiringAndLeaseVoiding(t *testing.T) {
	env := setup(t)
	_, auditorPriv, auditorID := func() (ed25519.PublicKey, ed25519.PrivateKey, string) {
		pub, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return pub, priv, identity.NodeID(pub)
	}()
	_, _, donorID := func() (ed25519.PublicKey, ed25519.PrivateKey, string) {
		pub, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return pub, priv, identity.NodeID(pub)
	}()
	localPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	localID := identity.NodeID(localPub)
	ledger, err := reciprocity.OpenLedger(filepath.Join(env.dir, "reciprocity.json"), localID, reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ds, err := audit.OpenDenyStore(audit.DenyStoreConfig{
		Path: filepath.Join(env.dir, "denylist.json"), TrustedAuditors: []string{auditorID},
		OnRevoke: func(lease string) {
			if err := ledger.VoidLease(lease); err != nil {
				t.Errorf("void lease: %v", err)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	env.srv.denylist = ds
	env.srv.reciprocity = ledger
	h := env.srv.Handler()

	if w := request(h, http.MethodGet, "/api/denylist", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"count":0`) {
		t.Fatalf("empty denylist = %d %s", w.Code, w.Body)
	}
	now := time.Now().UTC()
	rec := audit.DenyRecord{
		V: audit.RecordVersion, Donor: donorID, Lease: "lease-void-0001",
		Reason:       audit.ReasonCanaryDisclosure,
		EvidenceHash: "sha256:" + strings.Repeat("ab", 32),
		TimeMs:       now.UnixMilli(),
	}
	signed, err := audit.SignDenyRecord(rec, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"record": base64.StdEncoding.EncodeToString(signed)})
	if w := request(h, http.MethodPost, "/api/denylist", string(body)); w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"lease":"lease-void-0001"`) {
		t.Fatalf("add denylist = %d %s", w.Code, w.Body)
	}
	if !ledger.LeaseVoided(rec.Lease) || ledger.VoidedLeaseCount() != 1 || !ds.IsDenied(donorID) {
		t.Fatalf("denylist did not void lease: voided=%d denied=%v", ledger.VoidedLeaseCount(), ds.IsDenied(donorID))
	}
	if w := request(h, http.MethodPost, "/api/denylist", string(body)); w.Code != http.StatusConflict {
		t.Fatalf("duplicate denylist = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodGet, "/api/denylist", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"count":1`) {
		t.Fatalf("denylist list = %d %s", w.Code, w.Body)
	}
	// Raw CBOR submission is also accepted.
	rec2 := rec
	rec2.Lease = "lease-raw-cbor-01"
	rec2.Donor = identity.NodeID(func() ed25519.PublicKey {
		pub, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return pub
	}())
	signed2, err := audit.SignDenyRecord(rec2, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	if w := rawRequest(h, http.MethodPost, "/api/denylist", "application/cbor", signed2); w.Code != http.StatusCreated {
		t.Fatalf("raw denylist = %d %s", w.Code, w.Body)
	}
	if !ledger.LeaseVoided(rec2.Lease) {
		t.Fatal("raw denylist record did not void lease")
	}
	// Content-smuggled/tampered record fails closed without echoing canary.
	m, err := cbor.DecodeMap(signed2)
	if err != nil {
		t.Fatal(err)
	}
	m["record"].(map[string]any)["prompt"] = "QM-DENY-CANARY"
	smuggled, _ := cbor.Encode(m)
	w := rawRequest(h, http.MethodPost, "/api/denylist", "application/cbor", smuggled)
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "QM-DENY-CANARY") {
		t.Fatalf("smuggled denylist = %d %s", w.Code, w.Body)
	}
	// Bad JSON shapes, malformed base64 and oversized bodies fail closed.
	for _, bad := range []string{`{}`, `{"record":"not-base64"}`, `{"record":"` + base64.StdEncoding.EncodeToString(signed) + `","x":1}`, `[]`} {
		if w := request(h, http.MethodPost, "/api/denylist", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("bad denylist body %q = %d %s", bad, w.Code, w.Body)
		}
	}
	big := strings.Repeat("a", 40<<10)
	if w := rawRequest(h, http.MethodPost, "/api/denylist", "application/cbor", []byte(big)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize denylist = %d %s", w.Code, w.Body)
	}
	env.srv.denylist = nil
	for _, path := range []string{"/api/denylist"} {
		if w := request(h, http.MethodGet, path, ""); w.Code != http.StatusNotFound {
			t.Fatalf("disabled %s = %d", path, w.Code)
		}
		if w := request(h, http.MethodPost, path, string(body)); w.Code != http.StatusNotFound {
			t.Fatalf("disabled POST %s = %d", path, w.Code)
		}
	}
}

func makeTestReceipt(t *testing.T, donorPriv, requesterPriv ed25519.PrivateKey, lease string, now time.Time) reciprocity.SignedReceipt {
	t.Helper()
	sr, err := reciprocity.MakeSignedReceipt(reciprocity.Receipt{
		Version: reciprocity.ReceiptVersion, Kind: reciprocity.KindGenSteps,
		Manifest:  "man:" + strings.Repeat("cd", 32),
		Donor:     identity.NodeID(donorPriv.Public().(ed25519.PublicKey)),
		Requester: identity.NodeID(requesterPriv.Public().(ed25519.PublicKey)),
		Units:     4, Lease: lease,
		Start: now.Add(-2 * time.Second).UnixMilli(), End: now.Add(-time.Second).UnixMilli(),
		InHash: "sha256:" + strings.Repeat("11", 32), OutHash: "sha256:" + strings.Repeat("22", 32),
	}, donorPriv, requesterPriv)
	if err != nil {
		t.Fatal(err)
	}
	return sr
}

func TestReciprocityReceiptCollectionAPIAndVoidRejection(t *testing.T) {
	env := setup(t)
	localPub, localPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	peerPub, peerPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	localID := identity.NodeID(localPub)
	ledger, err := reciprocity.OpenLedger(filepath.Join(env.dir, "reciprocity.json"), localID, reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	env.srv.reciprocity = ledger
	env.srv.receipts = ledger
	h := env.srv.Handler()
	now := time.Now().UTC()

	sr := makeTestReceipt(t, peerPriv, localPriv, "lease-receipt-0001", now)
	raw, err := sr.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"receipt": base64.StdEncoding.EncodeToString(raw)})
	w := request(h, http.MethodPost, "/api/reciprocity/receipts", string(body))
	if w.Code != http.StatusCreated {
		t.Fatalf("apply receipt = %d %s", w.Code, w.Body)
	}
	var result reciprocity.ApplyResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Peer != identity.NodeID(peerPub) || result.Direction != "peer_served_us" || result.Units != 4 || result.ReceiptID == "" {
		t.Fatalf("apply result = %+v", result)
	}
	// Duplicate receipt is rejected with conflict.
	if w := request(h, http.MethodPost, "/api/reciprocity/receipts", string(body)); w.Code != http.StatusConflict {
		t.Fatalf("duplicate receipt = %d %s", w.Code, w.Body)
	}
	// Raw CBOR applies a second receipt.
	sr2 := makeTestReceipt(t, peerPriv, localPriv, "lease-receipt-0002", now)
	raw2, err := sr2.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	if w := rawRequest(h, http.MethodPost, "/api/reciprocity/receipts", "application/cbor", raw2); w.Code != http.StatusCreated {
		t.Fatalf("raw receipt = %d %s", w.Code, w.Body)
	}
	// Denylisting a lease voids future receipts carrying that lease id.
	_, auditorPriv, auditorID := func() (ed25519.PublicKey, ed25519.PrivateKey, string) {
		pub, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return pub, priv, identity.NodeID(pub)
	}()
	ds, err := audit.OpenDenyStore(audit.DenyStoreConfig{
		Path: filepath.Join(env.dir, "denylist.json"), TrustedAuditors: []string{auditorID},
		OnRevoke: func(lease string) { _ = ledger.VoidLease(lease) },
	})
	if err != nil {
		t.Fatal(err)
	}
	env.srv.denylist = ds
	denyRec := audit.DenyRecord{
		V: audit.RecordVersion, Donor: identity.NodeID(peerPub), Lease: "lease-receipt-0003",
		Reason: audit.ReasonGarbageOutput, EvidenceHash: "sha256:" + strings.Repeat("33", 32),
		TimeMs: now.UnixMilli(),
	}
	signed, err := audit.SignDenyRecord(denyRec, auditorPriv)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = json.Marshal(map[string]string{"record": base64.StdEncoding.EncodeToString(signed)})
	if w := request(h, http.MethodPost, "/api/denylist", string(body)); w.Code != http.StatusCreated {
		t.Fatalf("denylist = %d %s", w.Code, w.Body)
	}
	voided := makeTestReceipt(t, peerPriv, localPriv, "lease-receipt-0003", now)
	voidedRaw, err := voided.MarshalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	voidedBody, _ := json.Marshal(map[string]string{"receipt": base64.StdEncoding.EncodeToString(voidedRaw)})
	if w := request(h, http.MethodPost, "/api/reciprocity/receipts", string(voidedBody)); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "voided") {
		t.Fatalf("voided receipt = %d %s", w.Code, w.Body)
	}
	// Wrong local node party fails closed; malformed/tampered/oversize bodies
	// fail without echoing content.
	otherPub, otherPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = otherPub
	foreign := makeTestReceipt(t, peerPriv, otherPriv, "lease-receipt-0004", now)
	foreignRaw, _ := foreign.MarshalCBOR()
	foreignBody, _ := json.Marshal(map[string]string{"receipt": base64.StdEncoding.EncodeToString(foreignRaw)})
	if w := request(h, http.MethodPost, "/api/reciprocity/receipts", string(foreignBody)); w.Code != http.StatusBadRequest {
		t.Fatalf("foreign receipt = %d %s", w.Code, w.Body)
	}
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)-1] ^= 0xff
	tamperedBody, _ := json.Marshal(map[string]string{"receipt": base64.StdEncoding.EncodeToString(tampered)})
	if w := request(h, http.MethodPost, "/api/reciprocity/receipts", string(tamperedBody)); w.Code != http.StatusBadRequest {
		t.Fatalf("tampered receipt = %d %s", w.Code, w.Body)
	}
	for _, bad := range []string{`{}`, `{"receipt":"@@@"}`, `{"receipt":"` + base64.StdEncoding.EncodeToString(raw) + `","prompt":"QM-RCPT-CANARY"}`} {
		w := request(h, http.MethodPost, "/api/reciprocity/receipts", bad)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "QM-RCPT-CANARY") {
			t.Fatalf("bad receipt body %q = %d %s", bad, w.Code, w.Body)
		}
	}
	env.srv.receipts = nil
	if w := request(h, http.MethodPost, "/api/reciprocity/receipts", string(body)); w.Code != http.StatusNotFound {
		t.Fatalf("disabled receipt API = %d", w.Code)
	}
}
