package main

import (
	"context"
	"crypto/ed25519"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/api"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
)

// portableReceipts binds the daemon's bounded earned-receipt wallet to the
// optional configured HTTPS portable issuer. Only metadata-only receipts are
// collected; prompts, replies, tokens and activations never enter this path.
type portableReceipts struct {
	wallet    *reciprocity.ReceiptWallet
	deviceKey ed25519.PrivateKey
	client    *reciprocity.PortableRedeemClient

	mu       sync.Mutex
	last     *api.PortableRedemptionSummary
	redeemMu sync.Mutex
}

func newPortableReceipts(wallet *reciprocity.ReceiptWallet, deviceKey ed25519.PrivateKey, client *reciprocity.PortableRedeemClient) *portableReceipts {
	if wallet == nil || len(deviceKey) != ed25519.PrivateKeySize {
		return nil
	}
	return &portableReceipts{wallet: wallet, deviceKey: deviceKey, client: client}
}

// Add collects one donor-side double-signed metadata-only receipt. Duplicate
// receipts are idempotent; full/state failures never block donor serving.
func (p *portableReceipts) Add(sr reciprocity.SignedReceipt) {
	if p == nil {
		return
	}
	_, _ = p.wallet.Add(sr)
}

// recordServed records work this PC's donor did, unless it did it for a request
// of this PC: that is not work for others and earns nothing.
func recordServed(ledger *reciprocity.Ledger, portable *portableReceipts, sr reciprocity.SignedReceipt, now time.Time) {
	if ledger != nil {
		if ledger.IsOwnRequester(sr.Receipt.Requester) {
			return
		}
		_, _ = ledger.Apply(sr, now)
	}
	portable.Add(sr)
}

func (p *portableReceipts) PortableStatus() api.PortableCollectionStatus {
	if p == nil {
		return api.PortableCollectionStatus{ReceiptIDs: []string{}, UnitsByKind: map[string]uint64{}}
	}
	snap := p.wallet.Snapshot()
	status := api.PortableCollectionStatus{
		ReceiptCount: snap.ReceiptCount, MaxReceipts: snap.MaxReceipts,
		ReceiptIDs:       append([]string(nil), snap.ReceiptIDs...),
		UnitsByKind:      make(map[string]uint64, len(snap.UnitsByKind)),
		TotalSignedBytes: snap.TotalSignedBytes, Persistent: snap.Persistent,
		IssuerConfigured: p.client != nil,
	}
	if status.ReceiptIDs == nil {
		status.ReceiptIDs = []string{}
	}
	for kind, units := range snap.UnitsByKind {
		status.UnitsByKind[kind] = units
	}
	p.mu.Lock()
	if p.last != nil {
		last := *p.last
		last.UnitsByKind = make(map[string]uint64, len(p.last.UnitsByKind))
		for kind, units := range p.last.UnitsByKind {
			last.UnitsByKind[kind] = units
		}
		status.LastRedemption = &last
	}
	p.mu.Unlock()
	return status
}

func (p *portableReceipts) RedeemPortable(ctx context.Context) (api.PortableRedeemOutcome, error) {
	if p == nil {
		return api.PortableRedeemOutcome{}, reciprocity.ErrPortableIssuerNotConfigured
	}
	if p.client == nil {
		return api.PortableRedeemOutcome{}, reciprocity.ErrPortableIssuerNotConfigured
	}
	p.redeemMu.Lock()
	defer p.redeemMu.Unlock()
	req, ids, err := p.wallet.BuildRedemptionRequest(p.deviceKey, 0, nil)
	if err != nil {
		return api.PortableRedeemOutcome{}, err
	}
	res, err := p.client.Redeem(ctx, req)
	if err != nil {
		return api.PortableRedeemOutcome{}, err
	}
	if res.ReceiptCount != len(ids) {
		return api.PortableRedeemOutcome{}, reciprocity.ErrPortableRedeemUnavailable
	}
	removed, err := p.wallet.Remove(ids)
	if err != nil {
		return api.PortableRedeemOutcome{}, err
	}
	summary := &api.PortableRedemptionSummary{
		ReceiptCount: res.ReceiptCount, UnitsByKind: map[string]uint64{},
		Weighted: res.Weighted, Credited: res.Credited,
		CapReached: res.CapReached, RequesterLimited: res.RequesterLimited,
	}
	for kind, units := range res.UnitsByKind {
		summary.UnitsByKind[kind] = units
	}
	p.mu.Lock()
	p.last = summary
	p.mu.Unlock()
	return api.PortableRedeemOutcome{
		RedeemedCount: removed, Remaining: p.wallet.Snapshot().ReceiptCount, Result: res,
	}, nil
}
