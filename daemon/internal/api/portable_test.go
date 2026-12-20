package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
)

type fakePortableController struct {
	status  PortableCollectionStatus
	outcome PortableRedeemOutcome
	err     error
	calls   int
}

func (f *fakePortableController) PortableStatus() PortableCollectionStatus { return f.status }
func (f *fakePortableController) RedeemPortable(context.Context) (PortableRedeemOutcome, error) {
	f.calls++
	return f.outcome, f.err
}

func TestPortableReceiptsAPIStatusAndRedeemErrors(t *testing.T) {
	env := setup(t)
	fake := &fakePortableController{
		status: PortableCollectionStatus{
			ReceiptCount: 2, MaxReceipts: 128, ReceiptIDs: []string{"rcpt:a", "rcpt:b"},
			UnitsByKind:      map[string]uint64{reciprocity.KindSeedBytes: 12},
			TotalSignedBytes: 1024, Persistent: true, IssuerConfigured: true,
			LastRedemption: &PortableRedemptionSummary{ReceiptCount: 1, UnitsByKind: map[string]uint64{reciprocity.KindSeedBytes: 4}, Weighted: 4, Credited: 4},
		},
	}
	env.srv.portable = fake
	h := env.srv.Handler()
	w := request(h, http.MethodGet, "/api/reciprocity/portable", "")
	if w.Code != http.StatusOK {
		t.Fatalf("portable status = %d %s", w.Code, w.Body)
	}
	var got PortableCollectionStatus
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ReceiptCount != 2 || !got.IssuerConfigured || got.LastRedemption == nil || got.LastRedemption.Credited != 4 {
		t.Fatalf("portable status response = %+v", got)
	}
	w = request(h, http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	var status struct {
		Portable PortableCollectionStatus `json:"portable"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Portable.ReceiptCount != 2 || !status.Portable.Persistent {
		t.Fatalf("status portable = %+v", status.Portable)
	}
	fake.outcome = PortableRedeemOutcome{
		RedeemedCount: 2, Remaining: 0,
		Result: reciprocity.ReceiptRedeemResult{
			ReceiptIDs: []string{"rcpt:a", "rcpt:b"}, ReceiptCount: 2,
			UnitsByKind: map[string]uint64{reciprocity.KindSeedBytes: 12},
			Weighted:    12, Credited: 12,
		},
	}
	w = request(h, http.MethodPost, "/api/reciprocity/portable/redeem", "")
	if w.Code != http.StatusOK || fake.calls != 1 {
		t.Fatalf("portable redeem = %d calls=%d %s", w.Code, fake.calls, w.Body)
	}
	var outcome PortableRedeemOutcome
	if err := json.Unmarshal(w.Body.Bytes(), &outcome); err != nil || outcome.RedeemedCount != 2 || outcome.Result.Credited != 12 {
		t.Fatalf("portable redeem response = %+v err=%v", outcome, err)
	}
	cases := []struct {
		err  error
		code int
	}{
		{reciprocity.ErrWalletEmpty, http.StatusConflict},
		{reciprocity.ErrBundleSpent, http.StatusConflict},
		{reciprocity.ErrPortableIssuerNotConfigured, http.StatusServiceUnavailable},
		{reciprocity.ErrPortableRedeemUnavailable, http.StatusServiceUnavailable},
		{reciprocity.ErrPortableIssuerBusy, http.StatusServiceUnavailable},
		{reciprocity.ErrPortableRejected, http.StatusForbidden},
		{reciprocity.ErrReceiptVoided, http.StatusForbidden},
		{reciprocity.ErrPortableRequest, http.StatusBadRequest},
		{context.DeadlineExceeded, http.StatusGatewayTimeout},
	}
	for _, tc := range cases {
		fake.err = tc.err
		w = request(h, http.MethodPost, "/api/reciprocity/portable/redeem", "")
		if w.Code != tc.code {
			t.Fatalf("error %v => %d want %d body=%s", tc.err, w.Code, tc.code, w.Body)
		}
		if w.Body.Len() > 200 {
			t.Fatalf("unexpected error response body: %s", w.Body)
		}
	}
	env.srv.portable = nil
	if w := request(h, http.MethodGet, "/api/reciprocity/portable", ""); w.Code != http.StatusNotFound {
		t.Fatalf("disabled portable status = %d %s", w.Code, w.Body)
	}
	if w := request(h, http.MethodPost, "/api/reciprocity/portable/redeem", ""); w.Code != http.StatusNotFound {
		t.Fatalf("disabled portable redeem = %d %s", w.Code, w.Body)
	}
}
