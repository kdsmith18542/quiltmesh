package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"runtime"
)

func testPortableReceipt(t *testing.T, donor, requester ed25519.PrivateKey, manifest string, units uint64, nonce string, now time.Time) reciprocity.SignedReceipt {
	t.Helper()
	r := reciprocity.Receipt{
		Version: reciprocity.ReceiptVersion, Kind: reciprocity.KindSeedBytes, Manifest: manifest,
		Donor:     identity.NodeID(donor.Public().(ed25519.PublicKey)),
		Requester: identity.NodeID(requester.Public().(ed25519.PublicKey)),
		Units:     units, Start: now.Add(-time.Second).UnixMilli(), End: now.UnixMilli(),
		InHash: reciprocity.HashSHA256([]byte("in-" + nonce)), OutHash: reciprocity.HashSHA256([]byte("out-" + nonce)),
	}
	sr, err := reciprocity.MakeSignedReceipt(r, donor, requester)
	if err != nil {
		t.Fatalf("make receipt: %v", err)
	}
	return sr
}

func TestPortableReceiptsCollectionRedemptionController(t *testing.T) {
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	manifest := "man:" + strings.Repeat("e", 64)
	donorSeed := make([]byte, ed25519.SeedSize)
	requesterSeed := make([]byte, ed25519.SeedSize)
	for i := range donorSeed {
		donorSeed[i] = byte(i + 1)
		requesterSeed[i] = byte(i + 33)
	}
	donor := ed25519.NewKeyFromSeed(donorSeed)
	requester := ed25519.NewKeyFromSeed(requesterSeed)
	statePath := filepath.Join(t.TempDir(), "wallet", "receipts.json")
	wallet, err := reciprocity.OpenReceiptWallet(reciprocity.ReceiptWalletConfig{
		DeviceID: identity.NodeID(donor.Public().(ed25519.PublicKey)), MaxReceipts: 8,
		StatePath: statePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := reciprocity.NewPortableIssuer(reciprocity.PortableIssuerConfig{
		Now: func() time.Time { return now }, MaxReceiptAge: 24 * time.Hour, MaxClockSkew: time.Minute,
		MaxSpent: 16, MaxDevices: 4, DailyCreditCap: 100, DailyDiminishThreshold: 100,
		DiminishFactor: 1, RequesterDailyCap: 100,
		AllowManifest: func(m string) bool { return m == manifest },
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(issuer.Handler())
	defer srv.Close()
	client, err := reciprocity.NewPortableRedeemClient(reciprocity.PortableRedeemClientConfig{
		URL: srv.URL, HTTP: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := newPortableReceipts(wallet, donor, client)
	svc.Add(testPortableReceipt(t, donor, requester, manifest, 7, "p1", now))
	svc.Add(testPortableReceipt(t, donor, requester, manifest, 3, "p2", now))
	// Metadata-only status includes counts/kinds but never raw receipt bytes
	// or device key material.
	status := svc.PortableStatus()
	if status.ReceiptCount != 2 || status.UnitsByKind[reciprocity.KindSeedBytes] != 10 ||
		!status.IssuerConfigured || !status.Persistent || status.LastRedemption != nil {
		t.Fatalf("portable status = %+v", status)
	}
	raw, _ := json.Marshal(status)
	if strings.Contains(string(raw), "donor_sig") || strings.Contains(string(raw), identity.NodeID(donor.Public().(ed25519.PublicKey))) {
		t.Fatalf("portable status leaked receipt/key material: %s", raw)
	}
	out, err := svc.RedeemPortable(context.Background())
	if err != nil || out.RedeemedCount != 2 || out.Remaining != 0 || out.Result.Credited != 10 || out.Result.ReceiptCount != 2 {
		t.Fatalf("portable redeem = %+v err=%v", out, err)
	}
	status = svc.PortableStatus()
	if status.ReceiptCount != 0 || status.LastRedemption == nil || math.Abs(status.LastRedemption.Credited-10) > 1e-9 {
		t.Fatalf("post-redeem status = %+v", status)
	}
	if _, err := svc.RedeemPortable(context.Background()); !errors.Is(err, reciprocity.ErrWalletEmpty) {
		t.Fatalf("empty redeem error = %v", err)
	}
	// Restart sees the removed receipts are gone and state file is private.
	wallet2, err := reciprocity.OpenReceiptWallet(reciprocity.ReceiptWalletConfig{
		DeviceID: identity.NodeID(donor.Public().(ed25519.PublicKey)), MaxReceipts: 8,
		StatePath: statePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if wallet2.Snapshot().ReceiptCount != 0 {
		t.Fatalf("wallet restart count = %+v", wallet2.Snapshot())
	}
	info, err := os.Stat(statePath)
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("wallet state mode = %v err=%v", info, err)
	}
	// No issuer configured fails closed with a typed error.
	plain := newPortableReceipts(wallet, donor, nil)
	if _, err := plain.RedeemPortable(context.Background()); !errors.Is(err, reciprocity.ErrPortableIssuerNotConfigured) {
		t.Fatalf("unconfigured issuer error = %v", err)
	}
}

func TestRecordServedSkipsThisPCsOwnRequests(t *testing.T) {
	key := func() ed25519.PrivateKey {
		_, k, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	donor, own, other, now := key(), key(), key(), time.Now()
	id := func(k ed25519.PrivateKey) string { return identity.NodeID(k.Public().(ed25519.PublicKey)) }
	wallet, err := reciprocity.OpenReceiptWallet(reciprocity.ReceiptWalletConfig{
		DeviceID: id(donor), StatePath: filepath.Join(t.TempDir(), "receipts.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := reciprocity.OpenLedger(filepath.Join(t.TempDir(), "ledger.json"), id(donor), reciprocity.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	portable := newPortableReceipts(wallet, donor, nil)
	ledger.AddOwnRequester(id(own))
	manifest := "man:" + strings.Repeat("e", 64)
	recordServed(ledger, portable, testPortableReceipt(t, donor, own, manifest, 7, "own", now), now)
	if n, peers := portable.PortableStatus().ReceiptCount, ledger.Peers(now); n != 0 || len(peers) != 0 {
		t.Fatalf("own request recorded: %d receipts, peers %+v", n, peers)
	}
	recordServed(ledger, portable, testPortableReceipt(t, donor, other, manifest, 3, "other", now), now)
	if n, peers := portable.PortableStatus().ReceiptCount, ledger.Peers(now); n != 1 || len(peers) != 1 || peers[0].NodeID != id(other) {
		t.Fatalf("another person's request: %d receipts, peers %+v", n, peers)
	}
}
