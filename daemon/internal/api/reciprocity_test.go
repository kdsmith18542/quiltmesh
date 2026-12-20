package api

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
)

type fakeReciprocity struct {
	peers []reciprocity.PeerStats
}

func (f fakeReciprocity) Peers(time.Time) []reciprocity.PeerStats { return f.peers }

func TestReciprocityMeterAPIAndStatus(t *testing.T) {
	env := setup(t)
	pub1, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pub2, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	env.srv.reciprocity = fakeReciprocity{peers: []reciprocity.PeerStats{
		{NodeID: identity.NodeID(pub1), VerifiedUnits: 10, ServedUsUnits: 10, Balance: 1 << 30, UpdatedAt: now},
		{NodeID: identity.NodeID(pub2), VerifiedUnits: 20, ServedByUsUnits: 20, Balance: 3 << 30, UpdatedAt: now},
	}}
	h := env.srv.Handler()
	w := request(h, http.MethodGet, "/api/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	var status struct {
		Reciprocity struct {
			PeerCount    int     `json:"peerCount"`
			TotalBalance float64 `json:"totalBalance"`
		} `json:"reciprocity"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Reciprocity.PeerCount != 2 || status.Reciprocity.TotalBalance != float64(4<<30) {
		t.Fatalf("status reciprocity = %+v", status.Reciprocity)
	}
	w = request(h, http.MethodGet, "/api/reciprocity?limit=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("reciprocity = %d %s", w.Code, w.Body)
	}
	var list struct {
		Peers        []reciprocity.PeerStats `json:"peers"`
		PeerCount    int                     `json:"peerCount"`
		TotalBalance float64                 `json:"totalBalance"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.PeerCount != 2 || list.TotalBalance != float64(4<<30) || len(list.Peers) != 1 ||
		list.Peers[0].NodeID != identity.NodeID(pub2) || list.Peers[0].Balance != float64(3<<30) {
		t.Fatalf("reciprocity list = %+v", list)
	}
	for _, bad := range []string{"/api/reciprocity?limit=0", "/api/reciprocity?limit=101", "/api/reciprocity?limit=x"} {
		if w := request(h, http.MethodGet, bad, ""); w.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s", bad, w.Code, w.Body)
		}
	}
	env.srv.reciprocity = nil
	if w := request(h, http.MethodGet, "/api/reciprocity", ""); w.Code != http.StatusNotFound {
		t.Fatalf("disabled reciprocity = %d %s", w.Code, w.Body)
	}
}
