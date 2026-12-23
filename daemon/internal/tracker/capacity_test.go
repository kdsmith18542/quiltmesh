package tracker

import (
	"context"
	"crypto/ed25519"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/chainplan"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/identity"
)

// capacity asks for a freshly counted capacity.
func (c *chainTest) capacity() Capacity {
	c.t.Helper()
	c.tr.capacityMu.Lock()
	c.tr.capacityAt = time.Time{}
	c.tr.capacityMu.Unlock()
	got, err := c.cli.Capacity(context.Background())
	if err != nil {
		c.t.Fatal(err)
	}
	if len(got.Models) != 1 || got.Models[0].Manifest != testMan() || got.Models[0].Layers != 36 || got.Models[0].Waiting != 0 {
		c.t.Fatalf("models = %+v", got.Models)
	}
	return got
}

func TestCapacityListsModelsWithoutDonors(t *testing.T) {
	c := newChainTest(t)
	got := c.capacity()
	want := chainplan.Needed(testChainModel(), nil)
	if m := got.Models[0]; m.Covered != 0 || m.Free || m.Needed != want || want == 0 {
		t.Fatalf("model = %+v, want needed %d", m, want)
	}
	if got.Donors != (CapacityDonors{}) {
		t.Fatalf("donors = %+v", got.Donors)
	}
}

func TestPCThatCannotHelpIsCounted(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	if got := c.assign(key, AssignRequest{Resource: "cpu"}); got.Reason != "unsupported" {
		t.Fatalf("assign = %+v", got)
	}
	if got := c.capacity().Donors; got != (CapacityDonors{Waiting: 1}) {
		t.Fatalf("donors = %+v", got)
	}
	c.now = c.now.Add(35 * time.Minute)
	if got := c.capacity().Donors; got.Waiting != 1 {
		t.Fatalf("at 35 minutes: %+v", got)
	}
	c.now = c.now.Add(time.Second)
	if got := c.capacity().Donors; got.Waiting != 0 || len(c.tr.donors) != 0 {
		t.Fatalf("after 35 minutes: %+v, %d records", got, len(c.tr.donors))
	}
}

func TestDonorThatStopsRenewingLeavesCapacity(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	c.list(key, 0, 18)
	c.now = c.now.Add(45 * time.Second)
	if got := c.capacity(); got.Models[0].Covered != 18 || got.Donors.Helping != 1 {
		t.Fatalf("at 45 s: %+v", got)
	}
	c.now = c.now.Add(time.Second)
	if got := c.capacity(); got.Models[0].Covered != 0 || got.Donors != (CapacityDonors{}) {
		t.Fatalf("at 46 s: %+v", got)
	}
	// An expired listing cannot become busy.
	c.withdraw(key, true)
	if got := c.capacity(); got.Donors != (CapacityDonors{}) {
		t.Fatalf("withdrawn late: %+v", got.Donors)
	}
}

func TestDonorBusyWhileServing(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	c.list(key, 0, 18)
	c.withdraw(key, true)
	c.now = c.now.Add(15*time.Minute - time.Second)
	c.withdraw(key, true) // a repeat does not extend it
	if got := c.capacity(); got.Donors != (CapacityDonors{Busy: 1}) || got.Models[0].Covered != 18 {
		t.Fatalf("serving: %+v", got)
	}
	c.now = c.now.Add(time.Second)
	if got := c.capacity(); got.Donors != (CapacityDonors{}) || got.Models[0].Covered != 0 {
		t.Fatalf("after 15 minutes: %+v", got)
	}

	c.list(key, 0, 18)
	c.withdraw(key, true)
	c.list(key, 0, 18)
	if got := c.capacity(); got.Donors != (CapacityDonors{Helping: 1}) {
		t.Fatalf("listed again: %+v", got)
	}
	// Listing it ended Busy, so nothing is left when the listing expires.
	c.now = c.now.Add(chainTTL + time.Second)
	if got := c.capacity(); got.Donors != (CapacityDonors{}) {
		t.Fatalf("expired: %+v", got)
	}
}

func TestPlainWithdrawalIsNotBusy(t *testing.T) {
	c := newChainTest(t)
	key := testKey(t)
	c.list(key, 0, 18)
	c.withdraw(key, false)
	if got := c.capacity(); got.Donors != (CapacityDonors{}) || got.Models[0].Covered != 0 {
		t.Fatalf("capacity = %+v", got)
	}
	// Shared mode turned off while serving.
	c.list(key, 0, 18)
	c.withdraw(key, true)
	c.withdraw(key, false)
	if got := c.capacity(); got.Donors != (CapacityDonors{}) {
		t.Fatalf("donors = %+v", got.Donors)
	}
}

func TestCapacityFreeNeedsAListedRoute(t *testing.T) {
	c := newChainTest(t)
	a, b := testKey(t), testKey(t)
	c.list(a, 0, 18)
	if m := c.capacity().Models[0]; m.Free || m.Needed == 0 {
		t.Fatalf("one half: %+v", m)
	}
	c.list(b, 18, 36)
	if m := c.capacity().Models[0]; !m.Free || m.Covered != 36 || m.Needed != 0 {
		t.Fatalf("both halves: %+v", m)
	}
	c.withdraw(b, true)
	if m := c.capacity().Models[0]; m.Free || m.Covered != 36 || m.Needed != 0 {
		t.Fatalf("one half serving: %+v", m)
	}
}

func TestCapacityIsCached(t *testing.T) {
	c := newChainTest(t)
	c.capacity()
	c.list(testKey(t), 0, 18)
	for _, step := range []struct {
		wait time.Duration
		want int
	}{{capacityTTL - time.Millisecond, 0}, {time.Millisecond, 18}} {
		c.now = c.now.Add(step.wait)
		got, err := c.cli.Capacity(context.Background())
		if err != nil || got.Models[0].Covered != step.want {
			t.Fatalf("capacity = %+v err=%v, want covered %d", got, err, step.want)
		}
	}
}

func TestCapacityNamesNoDonor(t *testing.T) {
	c := newChainTest(t)
	helping, busy, fetching := testKey(t), testKey(t), testKey(t)
	c.list(helping, 0, 18)
	c.list(busy, 18, 36)
	c.withdraw(busy, true)
	c.assignRun(fetching, testAssignRequest())
	if got := c.capacity().Donors; got != (CapacityDonors{Helping: 1, Busy: 1, Fetching: 1}) {
		t.Fatalf("donors = %+v", got)
	}
	resp, err := c.srv.Client().Get(c.srv.URL + "/v0/capacity")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, secret := range []string{
		identity.NodeID(helping.Public().(ed25519.PublicKey)), identity.NodeID(busy.Public().(ed25519.PublicKey)),
		identity.NodeID(fetching.Public().(ed25519.PublicKey)), "relay", "session",
	} {
		if strings.Contains(body, secret) {
			t.Fatalf("capacity names %q: %s", secret, body)
		}
	}
	for _, name := range []string{`"helping":1`, `"busy":1`, `"fetching":1`, `"waiting":0`, `"needed":0`} {
		if !strings.Contains(body, name) {
			t.Fatalf("capacity lacks %s: %s", name, body)
		}
	}
}
