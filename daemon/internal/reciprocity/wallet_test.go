package reciprocity

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReceiptWalletCollectBundleRedeemAndPersistence(t *testing.T) {
	f := newPortableFixture(t)
	now := f.now
	root := t.TempDir()
	statePath := filepath.Join(root, "wallet", "receipts.json")
	wallet, err := OpenReceiptWallet(ReceiptWalletConfig{
		DeviceID: nodeID(f.donor), MaxReceipts: 3, StatePath: statePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Bad configuration and foreign/invalid receipts fail closed.
	for _, cfg := range []ReceiptWalletConfig{
		{DeviceID: "not-a-node"},
		{DeviceID: nodeID(f.donor), MaxReceipts: MaxWalletReceipts + 1},
	} {
		if _, err := OpenReceiptWallet(cfg); !errors.Is(err, ErrInvalidWalletConfig) {
			t.Fatalf("bad wallet config error = %v", err)
		}
	}
	foreignR := testReceipt(KindSeedBytes, f.manifest, nodeID(f.device1), nodeID(f.requester), 10,
		f.now.Add(-time.Second).UnixMilli(), f.now.UnixMilli(), "wallet-foreign-device")
	foreign, err := MakeSignedReceipt(foreignR, f.device1, f.requester)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wallet.Add(foreign); !errors.Is(err, ErrWalletInvalid) {
		t.Fatalf("foreign donor receipt error = %v", err)
	}
	bad := f.receipt(10, "wallet-bad-sig")
	bad.DonorSignature[0] ^= 0xff
	if _, err := wallet.Add(bad); !errors.Is(err, ErrWalletInvalid) {
		t.Fatalf("bad signature receipt error = %v", err)
	}
	r1 := f.receipt(12, "wallet-1")
	r2 := f.receipt(7, "wallet-2")
	r3 := f.receipt(5, "wallet-3")
	r4 := f.receipt(4, "wallet-4")
	for i, sr := range []SignedReceipt{r1, r2} {
		added, err := wallet.Add(sr)
		if err != nil || !added {
			t.Fatalf("add receipt %d = added=%v err=%v", i, added, err)
		}
	}
	if added, err := wallet.Add(r1); err != nil || added {
		t.Fatalf("duplicate add = added=%v err=%v", added, err)
	}
	snap := wallet.Snapshot()
	if snap.ReceiptCount != 2 || snap.MaxReceipts != 3 || !snap.Persistent ||
		snap.UnitsByKind[KindSeedBytes] != 19 || snap.TotalSignedBytes == 0 {
		t.Fatalf("wallet snapshot = %+v", snap)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(statePath)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("wallet state mode = %v err=%v", info, err)
		}
		dirInfo, err := os.Stat(filepath.Dir(statePath))
		if err != nil || dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("wallet state dir mode = %v err=%v", dirInfo, err)
		}
	}
	// Wrong device key cannot export a redemption request.
	_, wrongKey, _ := ed25519.GenerateKey(nil)
	if _, _, err := wallet.BuildRedemptionRequest(wrongKey, 0, nil); !errors.Is(err, ErrPortableSignature) {
		t.Fatalf("wrong device key error = %v", err)
	}
	if _, _, err := wallet.BuildRedemptionRequest(f.donor, 0, []string{"spot:ok", "spot:ok"}); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("duplicate spot ref error = %v", err)
	}
	// Export the first two receipts in insertion order and redeem them.
	req, ids, err := wallet.BuildRedemptionRequest(f.donor, 2, []string{"spot:ref-1"})
	if err != nil || len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("build redemption ids=%v err=%v", ids, err)
	}
	bundle, err := UnmarshalReceiptBundle(req.Bundle)
	if err != nil || len(bundle.Receipts) != 2 || len(bundle.SpotChecks) != 1 {
		t.Fatalf("request bundle = %+v err=%v", bundle, err)
	}
	issuer, err := NewPortableIssuer(portableUnitConfig(&now, f.manifest))
	if err != nil {
		t.Fatal(err)
	}
	res, err := issuer.Redeem(req)
	if err != nil || !closeFloat(res.Credited, 19) || res.ReceiptCount != 2 {
		t.Fatalf("wallet redemption = %+v err=%v", res, err)
	}
	removed, err := wallet.Remove(ids)
	if err != nil || removed != 2 || wallet.Snapshot().ReceiptCount != 0 {
		t.Fatalf("remove redeemed receipts = %d err=%v", removed, err)
	}
	if _, _, err := wallet.BuildRedemptionRequest(f.donor, 0, nil); !errors.Is(err, ErrWalletEmpty) {
		t.Fatalf("empty wallet export error = %v", err)
	}
	// Restart preserves remaining receipts and removes spent ones.
	if added, err := wallet.Add(r3); err != nil || !added {
		t.Fatalf("add r3: %v", err)
	}
	wallet2, err := OpenReceiptWallet(ReceiptWalletConfig{
		DeviceID: nodeID(f.donor), MaxReceipts: 3, StatePath: statePath,
	})
	if err != nil {
		t.Fatalf("reload wallet: %v", err)
	}
	snap2 := wallet2.Snapshot()
	if snap2.ReceiptCount != 1 || len(snap2.ReceiptIDs) != 1 || snap2.UnitsByKind[KindSeedBytes] != 5 {
		t.Fatalf("reloaded wallet snapshot = %+v", snap2)
	}
	if added, err := wallet2.Add(r4); err != nil || !added {
		t.Fatalf("add r4: %v", err)
	}
	if added, err := wallet2.Add(f.receipt(1, "wallet-5")); err != nil || !added {
		t.Fatalf("add fifth receipt: %v", err)
	}
	if added, err := wallet2.Add(f.receipt(1, "wallet-6")); !errors.Is(err, ErrWalletFull) || added {
		t.Fatalf("wallet full error = %v added=%v", err, added)
	}
	if removed, err := wallet2.Remove(nil); err != nil || removed != 0 {
		t.Fatalf("empty remove = %d err=%v", removed, err)
	}
	// Tampered, unknown-field and insecure state files fail closed.
	backup, _ := os.ReadFile(statePath)
	for name, mutate := range map[string]func() error{
		"bad json": func() error { return os.WriteFile(statePath, []byte("{bad"), 0o600) },
		"unknown":  func() error { return os.WriteFile(statePath, []byte(`{"v":0,"receipts":[],"prompt":"canary"}`), 0o600) },
		"mode": func() error {
			if runtime.GOOS == "windows" {
				return os.WriteFile(statePath, []byte(`{"v":0,"receipts":[{"raw":"!!!"}]}`), 0o600)
			}
			return os.Chmod(statePath, 0o644)
		},
		"nonbinary": func() error { return os.WriteFile(statePath, []byte(`{"v":0,"receipts":[{"raw":"!!!"}]}`), 0o600) },
	} {
		_ = os.WriteFile(statePath, backup, 0o600)
		_ = os.Chmod(statePath, 0o600)
		if err := mutate(); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenReceiptWallet(ReceiptWalletConfig{
			DeviceID: nodeID(f.donor), MaxReceipts: 3, StatePath: statePath,
		}); !errors.Is(err, ErrWalletState) {
			t.Fatalf("%s wallet state error = %v", name, err)
		}
	}
	_ = os.WriteFile(statePath, backup, 0o600)
	_ = os.Chmod(statePath, 0o600)
	// Persistence failure rolls back the in-memory add/remove mutation.
	rollbackPath := filepath.Join(root, "rollback", "wallet.json")
	w3, err := OpenReceiptWallet(ReceiptWalletConfig{DeviceID: nodeID(f.donor), MaxReceipts: 3, StatePath: rollbackPath})
	if err != nil {
		t.Fatal(err)
	}
	if added, err := w3.Add(r1); err != nil || !added {
		t.Fatalf("seed wallet: %v", err)
	}
	if err := os.Remove(rollbackPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(rollbackPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if added, err := w3.Add(r2); !errors.Is(err, ErrWalletState) || added {
		t.Fatalf("add with broken state = %v added=%v", err, added)
	}
	if w3.Snapshot().ReceiptCount != 1 {
		t.Fatalf("add rollback snapshot = %+v", w3.Snapshot())
	}
	if err := os.Remove(rollbackPath); err != nil {
		t.Fatal(err)
	}
	if _, err := w3.Add(r2); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rollbackPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(rollbackPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if removed, err := w3.Remove([]string{idsFromSnapshotForTest(t, w3)[0]}); !errors.Is(err, ErrWalletState) || removed != 0 {
		t.Fatalf("remove with broken state = %d err=%v", removed, err)
	}
	if w3.Snapshot().ReceiptCount != 2 {
		t.Fatalf("remove rollback snapshot = %+v", w3.Snapshot())
	}
}

func idsFromSnapshotForTest(t *testing.T, w *ReceiptWallet) []string {
	t.Helper()
	return w.Snapshot().ReceiptIDs
}

func TestPortableRedeemClientTLSValidationAndErrorMapping(t *testing.T) {
	f := newPortableFixture(t)
	now := f.now
	cfg := portableUnitConfig(&now, f.manifest)
	issuer, err := NewPortableIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(issuer.Handler())
	defer srv.Close()
	// Config rejects plain HTTP, userinfo, query, unknown paths and bad timeout.
	for _, c := range []PortableRedeemClientConfig{
		{URL: strings.Replace(srv.URL, "https://", "http://", 1)},
		{URL: strings.Replace(srv.URL, "https://", "https://user@", 1)},
		{URL: srv.URL + "?x=1"},
		{URL: srv.URL + "/other"},
		{URL: srv.URL, Timeout: time.Millisecond * 50},
	} {
		if _, err := NewPortableRedeemClient(c); !errors.Is(err, ErrInvalidWalletConfig) {
			t.Fatalf("bad client config %+v error = %v", c, err)
		}
	}
	client, err := NewPortableRedeemClient(PortableRedeemClientConfig{URL: srv.URL, HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	wallet, err := OpenReceiptWallet(ReceiptWalletConfig{DeviceID: nodeID(f.donor), MaxReceipts: 8})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := wallet.Add(f.receipt(uint64(10+i), fmt.Sprintf("client-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	req, ids, err := wallet.BuildRedemptionRequest(f.donor, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Redeem(context.Background(), req)
	if err != nil || res.ReceiptCount != 3 || res.ReceiptCount != len(ids) {
		t.Fatalf("client redeem = %+v err=%v", res, err)
	}
	// Replay maps 409 to ErrBundleSpent without echoing response bodies.
	if _, err := client.Redeem(context.Background(), req); !errors.Is(err, ErrBundleSpent) {
		t.Fatalf("replay client error = %v", err)
	}
	if _, err := wallet.Remove(ids); err != nil {
		t.Fatal(err)
	}
	// Full endpoint path is accepted.
	full, err := NewPortableRedeemClient(PortableRedeemClientConfig{URL: srv.URL + PortableReceiptIssuePath, HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wallet.Add(f.receipt(4, "client-next")); err != nil {
		t.Fatal(err)
	}
	req2, _, err := wallet.BuildRedemptionRequest(f.donor, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := full.Redeem(context.Background(), req2); err != nil {
		t.Fatalf("full endpoint redeem: %v", err)
	}
	// Reject malformed or mismatched metadata responses and redirects.
	var responseMode string
	badSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch responseMode {
		case "wrong-id":
			_ = json.NewEncoder(w).Encode(ReceiptRedeemResult{
				ReceiptIDs: []string{"rcpt:" + strings.Repeat("0", 64)}, ReceiptCount: 1,
				UnitsByKind: map[string]uint64{KindSeedBytes: 4}, Weighted: 4, Credited: 4,
			})
		case "unknown-field":
			_, _ = w.Write([]byte(`{"receiptIds":[],"receiptCount":0,"unitsByKind":{},"weighted":0,"credited":0,"capReached":false,"prompt":"canary"}`))
		case "rejected":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"canary-body"}`))
		case "busy":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "missing":
			w.WriteHeader(http.StatusNotFound)
		case "redirect":
			http.Redirect(w, r, "https://example.invalid/elsewhere", http.StatusFound)
		}
	}))
	defer badSrv.Close()
	badClient, err := NewPortableRedeemClient(PortableRedeemClientConfig{URL: badSrv.URL, HTTP: badSrv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	walletBad, err := OpenReceiptWallet(ReceiptWalletConfig{DeviceID: nodeID(f.donor), MaxReceipts: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := walletBad.Add(f.receipt(4, "client-bad")); err != nil {
		t.Fatal(err)
	}
	badReq, _, err := walletBad.BuildRedemptionRequest(f.donor, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[string]error{
		"wrong-id":      ErrPortableRedeemUnavailable,
		"unknown-field": ErrPortableRedeemUnavailable,
		"rejected":      ErrPortableRejected,
		"busy":          ErrPortableIssuerBusy,
		"missing":       ErrPortableRedeemUnavailable,
		"redirect":      ErrPortableRedeemUnavailable,
	} {
		responseMode = mode
		_, err := badClient.Redeem(context.Background(), badReq)
		if !errors.Is(err, want) {
			t.Fatalf("%s client error = %v want %v", mode, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "canary") {
			t.Fatalf("%s leaked response body: %v", mode, err)
		}
	}
	// Request validation fails before network work.
	badReq.Signature = badReq.Signature[:len(badReq.Signature)-1]
	if _, err := client.Redeem(context.Background(), badReq); !errors.Is(err, ErrPortableRequest) {
		t.Fatalf("short signature error = %v", err)
	}
}
